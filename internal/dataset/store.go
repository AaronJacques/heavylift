package dataset

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"takt.now/takt/internal/filelock"
)

// Store keeps data sets on a worker, each file once however many sets name
// it:
//
//	blobs/ab/<sha256>  the files by their hash, read-only, with one fixed time
//	incoming/          files still coming in
//	arrived            its time is when a transfer last asked or brought something
//	sets/<id>          the manifest of a set that is here whole, written last
//	sets/<id>.lock     held shared while a job uses the set, exclusively to remove it
//	sets/<id>.recheck  the set's tree may hold a damaged file: its next use reads
//	                   all of it. Holds the manifest of a set that is gone for it.
//	trees/<id>/        the set as a folder, for containers, made at its first use
//	used/<id>          what a listing says of the set; its time is the set's last use
//	pins.json          the sets of waiting jobs, as coordinators said
//	pins.lock          held to change it: several coordinators may at once
//	*.unread           the list beside it can't be read, since this file's time
//	lock               held shared to enter a set, exclusively to remove files
//
// A file gets its place only once its content was checked and is on the
// disk, so what is in blobs/ is right unless something else changed it: a
// use looks at every file's size and time, which such a change moves.
type Store struct {
	dir string
	now func() time.Time
	// clone and link put the file at src at dst as well; tests replace them.
	clone, link func(src, dst string) error
	cloneOpen   func(src *os.File, dst string) error
	// How files get safe from a power cut: write hands a small one to the
	// drive, flush then has the drive keep all of them, sync does both for a
	// large one. Tests look at when.
	write, sync func(*os.File) error
	flush       func(name string) error
}

// Open is the store in dir, which is made when something is put there.
func Open(dir string) *Store {
	return &Store{dir: dir, now: time.Now, clone: clone, link: os.Link, cloneOpen: cloneOpen, write: writeThrough, sync: (*os.File).Sync, flush: flushDisk}
}

var (
	// ErrInUse: a job uses the set, or did a moment ago.
	ErrInUse = errors.New("the data set is in use")
	// ErrNoSet: the store doesn't have the set, or not whole.
	ErrNoSet = errors.New("the data set isn't here")

	// errEntry: a set's entry isn't the manifest its ID names.
	errEntry = errors.New("the data set's list of files is damaged")
)

// DamagedError says that files of a set changed outside Takt, or that the
// disk doesn't give them back. They are gone from the store, and so is the
// set: sent again, it is whole again.
type DamagedError struct{ Files int }

func (e *DamagedError) Error() string {
	return fmt.Sprintf("%d files of the data set were changed outside Takt or can't be read", e.Files)
}

// fileTime is the time every stored file has: file times are no part of a
// set, and one that differs shows a change.
var fileTime = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

const (
	// largeFile: a file over this size that comes in only partly is kept,
	// so the rest is enough next time. Smaller ones are sent again.
	largeFile = 4 << 20
	// syncWorkers write small files through to the disk at once, which is
	// most of the time they take.
	syncWorkers = 8
	// doubtLasts is how long a list that can't be read, or is damaged, keeps
	// files it may name. A disk may fail to read for a moment, and sending a
	// large set again takes hours, but a list still so after a day stays so,
	// and the disk would only ever fill up.
	doubtLasts = 24 * time.Hour
)

func (s *Store) blob(sha string) string     { return filepath.Join(s.dir, "blobs", sha[:2], sha) }
func (s *Store) incoming(sha string) string { return filepath.Join(s.dir, "incoming", sha) }
func (s *Store) set(id string) string       { return filepath.Join(s.dir, "sets", id) }
func (s *Store) recheck(id string) string   { return s.set(id) + ".recheck" }
func (s *Store) tree(id string) string      { return filepath.Join(s.dir, "trees", id) }
func (s *Store) used(id string) string      { return filepath.Join(s.dir, "used", id) }
func (s *Store) pinned() string             { return filepath.Join(s.dir, "pins.json") }
func (s *Store) arrived() string            { return filepath.Join(s.dir, "arrived") }
func (s *Store) lock() string               { return filepath.Join(s.dir, "lock") }

// doubted notes that the list at path can't be read or is damaged, and says
// until when that is in doubt: from then on, what it named is forgotten. On a
// disk that can't even take the note, the doubt stays.
func (s *Store) doubted(path string) (until time.Time) {
	note, now := path+unread, s.now()
	info, err := os.Lstat(note)
	if err == nil {
		return info.ModTime().Add(doubtLasts)
	}
	if f, err := os.OpenFile(note, os.O_WRONLY|os.O_CREATE, 0o600); err == nil {
		_ = f.Close()
		_ = os.Chtimes(note, now, now)
	}
	return now.Add(doubtLasts)
}

// inDoubt is doubted, asked whether that is still so.
func (s *Store) inDoubt(path string) bool { return s.now().Before(s.doubted(path)) }

// certain ends the doubt about the list at path, which was read or written.
func (s *Store) certain(path string) { _ = removeFile(path + unread) }

// unread ends the name of the note that a list can't be read.
const unread = ".unread"

// --- Taking files in --------------------------------------------------------

// Wanted is a file the store lacks, and how much of it came already.
type Wanted struct {
	SHA256     string
	Size, Have int64
}

// Missing is Lacks for whoever is about to send these files, and counts on
// the others: no leftovers go for a while.
func (s *Store) Missing(m Manifest) ([]Wanted, error) {
	s.noteArrival()
	return s.Lacks(m)
}

// Lacks lists the files of m the store doesn't have, each once. Empty ones
// are never missing.
func (s *Store) Lacks(m Manifest) ([]Wanted, error) {
	var out []Wanted
	seen := map[string]bool{}
	for _, f := range m.Files {
		if f.Size == 0 || seen[f.SHA256] {
			continue
		}
		seen[f.SHA256] = true
		ok, err := sound(s.blob(f.SHA256), f)
		if err != nil {
			return nil, err
		}
		if ok {
			continue
		}
		w := Wanted{SHA256: f.SHA256, Size: f.Size}
		if part, err := os.Stat(s.incoming(f.SHA256) + ".part"); err == nil && part.Size() <= f.Size {
			// One that came whole but wasn't stored is, with its last byte.
			w.Have = min(part.Size(), f.Size-1)
		}
		out = append(out, w)
	}
	return out, nil
}

// noteArrival keeps the leftovers, before the caller looks what is here. A
// store nothing was ever put in has none.
func (s *Store) noteArrival() {
	now := s.now()
	if errors.Is(os.Chtimes(s.arrived(), now, now), fs.ErrNotExist) {
		_ = os.WriteFile(s.arrived(), nil, 0o644)
		_ = os.Chtimes(s.arrived(), now, now)
	}
}

// LastArrival is when a transfer last asked what is missing or brought
// something, the zero time for never.
func (s *Store) LastArrival() time.Time {
	info, err := os.Stat(s.arrived())
	switch {
	case err == nil:
		s.certain(s.arrived())
		return info.ModTime()
	case errors.Is(err, fs.ErrNotExist):
		return time.Time{}
	case s.inDoubt(s.arrived()):
		return s.now()
	}
	if removeFile(s.arrived()) == nil { // the next transfer makes it anew
		s.certain(s.arrived())
	}
	return time.Time{}
}

// arriving notes now and then that a pack still comes in, which may take
// longer than leftovers are kept.
type arriving struct {
	io.Reader
	s     *Store
	noted time.Time
}

func (a *arriving) Read(p []byte) (int, error) {
	n, err := a.Reader.Read(p)
	if now := a.s.now(); n > 0 && now.Sub(a.noted) >= time.Minute {
		a.s.noteArrival()
		a.noted = now
	}
	return n, err
}

// PutResult is what a pack brought.
type PutResult struct {
	Files int   `json:"files"` // files that are whole now
	Bytes int64 `json:"bytes"` // what of the pack wasn't here yet
	// Busy are the hashes of files another pack was bringing at the same time:
	// nothing of this one's pieces of them was taken.
	Busy []string `json:"busy,omitempty"`
	// Full: the worker reads as many packs as it can, and took nothing of
	// this one. It is to be sent again in a moment.
	Full bool `json:"full,omitempty"`
}

// Put stores the files of a pack. What it stored before an error stays. It
// never waits for a lock: its caller may be a connection that carries other
// things too, which a pack nobody reads would hold up.
func (s *Store) Put(r io.Reader) (PutResult, error) {
	var res PutResult
	if err := os.MkdirAll(filepath.Join(s.dir, "incoming"), 0o755); err != nil {
		return res, err
	}
	s.noteArrival()
	r = &arriving{Reader: r, s: s, noted: s.now()}
	var wg sync.WaitGroup
	var failed atomic.Pointer[error]
	var written []piece // small files, checked: they get their places together
	var names []string
	slots := make(chan bool, syncWorkers)
	err := readPack(r, func(p piece, content io.Reader) error {
		if failed.Load() != nil {
			return *failed.Load()
		}
		if ok, err := sound(s.blob(p.sha), File{Size: p.size, SHA256: p.sha}); err != nil {
			return err
		} else if ok {
			_, err := io.Copy(io.Discard, content)
			return err
		}
		if !p.whole() || p.size > largeFile {
			got, whole, err := s.putPiece(p, content)
			res.Bytes += got
			if whole {
				res.Files++
			}
			if errors.Is(err, ErrInUse) {
				res.Busy = append(res.Busy, p.sha)
				_, err = io.Copy(io.Discard, content)
			}
			return err
		}
		f, err := os.CreateTemp(filepath.Join(s.dir, "incoming"), "new-*")
		if err != nil {
			return err
		}
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(f, h), content)
		if err == nil {
			err = checkContent(hex.EncodeToString(h.Sum(nil)), n, p)
		}
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
			return err
		}
		res.Bytes += n
		written, names = append(written, p), append(names, f.Name())
		slots <- true
		wg.Go(func() {
			defer func() { <-slots }()
			if err := writeOut(f, s.write); err != nil {
				failed.CompareAndSwap(nil, &err)
			}
		})
		return nil
	})
	wg.Wait()
	if failed.Load() == nil && len(names) > 0 {
		if err := s.flush(names[0]); err != nil {
			failed.Store(&err)
		}
	}
	if failed.Load() != nil {
		for _, name := range names {
			_ = removeFile(name)
		}
		return res, *failed.Load()
	}
	for i, p := range written {
		if placed := s.give(names[i], p); placed != nil {
			err = placed
			continue
		}
		res.Files++
	}
	return res, err
}

// OtherContent is what Put says of a file that isn't what its hash names. Its
// sender may know why (Contents.Check).
const OtherContent = "a data file came with another content than announced"

func checkContent(sum string, n int64, p piece) error {
	if n != p.size || sum != p.sha {
		return errors.New(OtherContent)
	}
	return nil
}

// writeOut makes a checked file as every stored one is, with its content on
// the disk, and closes it.
func writeOut(f *os.File, sync func(*os.File) error) error {
	err := sync(f)
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = finish(f.Name(), 0o444)
	}
	return err
}

// give puts the file name, checked and on the disk, in its place.
func (s *Store) give(name string, p piece) error {
	dst := s.blob(p.sha)
	err := os.MkdirAll(filepath.Dir(dst), 0o755)
	if err == nil {
		if err = os.Rename(name, dst); err == nil {
			return nil
		}
		// Windows won't replace a read-only file: another pack brought it,
		// or it is a damaged one.
		if ok, _ := sound(dst, File{Size: p.size, SHA256: p.sha}); ok {
			err = nil
		} else if removeFile(dst) == nil {
			err = os.Rename(name, dst)
		}
	}
	_ = removeFile(name)
	return err
}

// finish gives a file the time every stored one has, and its mode.
func finish(path string, mode fs.FileMode) error {
	// In this order: Windows sets no time on a read-only file.
	if err := os.Chtimes(path, fileTime, fileTime); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// putPiece adds a piece to a large file's part, and stores the file once it
// is whole. It skips what the part has already.
func (s *Store) putPiece(p piece, content io.Reader) (got int64, whole bool, err error) {
	lock := s.incoming(p.sha) + ".lock"
	unlock, ok := filelock.TryLock(lock)
	if !ok {
		return 0, false, ErrInUse
	}
	defer func() {
		if whole {
			filelock.Remove(lock, unlock)
		} else {
			unlock()
		}
	}()
	f, err := os.OpenFile(s.incoming(p.sha)+".part", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 0, false, err
	}
	kept := false
	defer func() {
		if !kept {
			_ = f.Close()
		}
	}()
	have, err := f.Seek(0, io.SeekEnd)
	if err == nil && have > p.size {
		have = 0
		if err = f.Truncate(0); err == nil {
			_, err = f.Seek(0, io.SeekStart)
		}
	}
	if err != nil {
		return 0, false, err
	}
	if p.offset > have {
		return 0, false, fmt.Errorf("a piece of a data file from byte %d on, of which only %d came", p.offset, have)
	}
	if _, err := io.CopyN(io.Discard, content, min(have-p.offset, p.length)); err != nil {
		return 0, false, err
	}
	h, fresh := sha256.New(), have == 0
	got, err = io.Copy(io.MultiWriter(f, h), content)
	if err != nil {
		return got, false, err
	}
	if have += got; have < p.size {
		return got, false, nil
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if !fresh {
		// It came in several goes, perhaps with a power cut between them.
		if sum, err = hashStored(f.Name()); tooMany(err) {
			return got, false, err
		}
	}
	kept = true
	if err == nil {
		err = checkContent(sum, have, p)
	}
	if err != nil { // also when it can't be read: it comes anew then
		_ = f.Close()
		_ = os.Remove(f.Name())
		return got, false, err
	}
	if err := writeOut(f, s.sync); err != nil {
		return got, false, err
	}
	if err := s.give(f.Name(), p); err != nil {
		return got, false, err
	}
	return got, true, nil
}

// sound says whether the file at path is f, which its size and time tell. A
// file whose time moved is read, and gets it back when it is f after all.
func sound(path string, f File) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() != f.Size {
		return false, nil
	}
	if info.ModTime().Equal(fileTime) {
		return true, nil
	}
	return holds(path, f)
}

// openStored opens a file of the store, or of a tree, to read it; tests
// replace it.
var openStored = func(path string) (io.ReadCloser, error) { return os.OpenFile(path, openFlags, 0) }

// readAgainAfter: what couldn't be read once may be free again by then.
const readAgainAfter = 50 * time.Millisecond

// holds reads the file at path: whether it is f. One that can't be read,
// twice, is as good as damaged: were that an error, no job could ever use
// the set again, and nothing would send the file anew.
func holds(path string, f File) (bool, error) {
	if info, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return false, nil
	} else if err != nil {
		return false, err
	}
	sum, err := hashStored(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		_ = os.Chmod(path, 0o444) // the right to read it may have been taken away
		time.Sleep(readAgainAfter)
		sum, err = hashStored(path)
	}
	switch {
	case tooMany(err):
		return false, err
	case err != nil || sum != f.SHA256:
		return false, nil
	}
	_ = os.Chmod(path, 0o644) // Windows sets no time on a read-only file
	if err := finish(path, 0o444); errors.Is(err, fs.ErrNotExist) {
		return false, nil // it went meanwhile
	} else if err != nil {
		return false, err
	}
	return true, nil
}

// tooMany: this computer can open no more files, which says nothing of the
// one it tried.
func tooMany(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOMEM)
}

func hashStored(path string) (string, error) {
	r, err := openStored(path)
	if err != nil {
		return "", err
	}
	defer r.Close()
	h := sha256.New()
	_, err = io.Copy(h, r)
	return hex.EncodeToString(h.Sum(nil)), err
}

// ErrNoClone: this disk can't give a file a second place without a copy.
var ErrNoClone = errors.New("the disk can't clone files")

// Seed takes in what the store lacks of m from the folder it was read from,
// on this machine: as clones, which take no room of their own until a file
// is changed or removed there. It never copies one. Commit then enters the
// set, which counts for no room (Set.Seeded).
func (s *Store) Seed(ctx context.Context, m Manifest, label string, from *Contents) error {
	if err := os.MkdirAll(filepath.Join(s.dir, "incoming"), 0o755); err != nil {
		return err
	}
	want, err := s.Missing(m)
	if err != nil || len(want) == 0 {
		return err
	}
	files := make([]File, len(want))
	for i, w := range want {
		files[i] = File{Size: w.Size, SHA256: w.SHA256}
	}
	batch := "new-" + rand.Text() + "-"
	name := func(f File) string { return filepath.Join(s.dir, "incoming", batch+f.SHA256) }
	err = each(ctx, files, func(f File) error {
		if err := from.cloneTo(f.SHA256, name(f), s.cloneOpen); err != nil {
			if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EINVAL) {
				err = ErrNoClone // as each system says it, also of another disk
			}
			return err
		}
		// Windows flushes only a file that is open for writing, and a clone
		// may be read-only, as its source is.
		if err := os.Chmod(name(f), 0o600); err != nil {
			return err
		}
		c, err := os.OpenFile(name(f), os.O_RDWR, 0)
		if err != nil {
			return err
		}
		return writeOut(c, s.write)
	})
	if err == nil {
		err = s.flush(name(files[0]))
	}
	for _, f := range files {
		if err != nil {
			_ = removeFile(name(f))
			continue
		}
		err = s.give(name(f), piece{sha: f.SHA256, size: f.Size, length: f.Size})
	}
	if err != nil {
		return err
	}
	return s.describe(m.ID(), m, label, true)
}

// Commit enters m as a set the store has whole, or says what of it is still
// missing. label names it for people.
func (s *Store) Commit(m Manifest, label string) ([]Wanted, error) {
	unlock, err := filelock.LockShared(s.lock())
	if err != nil {
		return nil, err
	}
	defer unlock()
	if want, err := s.Lacks(m); err != nil {
		return nil, err
	} else if len(want) > 0 {
		s.noteArrival() // they are about to come; nothing goes before unlock
		return want, nil
	}
	id := m.ID()
	// Its use first: a set just entered must not look long unused.
	if err := s.describe(id, m, label, false); err != nil {
		return nil, err
	}
	if _, err := s.load(id); err == nil {
		s.certain(s.set(id))
		return nil, nil // as it is: a use that began sees by it that the set stayed (settle)
	}
	return nil, s.enter(id, m)
}

// enter writes the entry of the set id, in place of whatever is there.
func (s *Store) enter(id string, m Manifest) error {
	err := replaceFile(s.set(id), m.Encode())
	if err == nil {
		s.certain(s.set(id))
	}
	return err
}

// --- Sets -------------------------------------------------------------------

// Set is what the store tells of a set without reading its manifest.
type Set struct {
	ID       string
	Label    string
	Files    int // 0 when its entry is damaged or can't be read: nobody can use it, but it is there to remove
	Bytes    int64
	Seeded   bool // it shares its room with the folder it came from (Seed)
	LastUsed time.Time
}

type description struct {
	Label  string `json:"label,omitempty"`
	Files  int    `json:"files"`
	Bytes  int64  `json:"bytes"`
	Seeded bool   `json:"seeded,omitempty"`
}

// describe notes what m is, and its use now. What was seeded stays so.
func (s *Store) describe(id string, m Manifest, label string, seeded bool) error {
	if !seeded {
		var old description
		raw, err := os.ReadFile(s.used(id))
		seeded = err == nil && json.Unmarshal(raw, &old) == nil && old.Seeded
	}
	raw, _ := json.Marshal(description{Label: label, Files: len(m.Files), Bytes: m.Bytes(), Seeded: seeded})
	if err := replaceFile(s.used(id), raw); err != nil {
		return err
	}
	s.certain(s.used(id))
	now := s.now()
	return os.Chtimes(s.used(id), now, now)
}

// ids are the sets that have an entry, and those that went for a damaged
// file (retire).
func (s *Store) ids() (here, gone []string, err error) {
	entries, err := os.ReadDir(filepath.Join(s.dir, "sets"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	for _, e := range entries {
		if id, note := strings.CutSuffix(e.Name(), ".recheck"); !ValidID(id) {
			continue
		} else if !note {
			here = append(here, id)
		} else if len(here) == 0 || here[len(here)-1] != id { // sorted: its entry comes first
			gone = append(gone, id)
		}
	}
	return here, gone, nil
}

// Sets lists the sets the store has whole. One whose last use can't be read
// is left out while that is in doubt: whoever removes sets must not take it
// for one long unused. After that it counts as used just now.
func (s *Store) Sets() []Set {
	ids, _, _ := s.ids()
	var out []Set
	for _, id := range ids {
		var d description
		raw, err := os.ReadFile(s.used(id))
		if err != nil && !errors.Is(err, fs.ErrNotExist) && s.inDoubt(s.used(id)) {
			continue
		}
		known := err == nil && json.Unmarshal(raw, &d) == nil && d.Files > 0
		if _, err := os.Lstat(s.set(id) + unread); !known || !errors.Is(err, fs.ErrNotExist) {
			m, err := s.load(id)
			switch {
			case errors.Is(err, ErrNoSet):
				continue
			case err != nil:
				s.doubted(s.set(id))
				d = description{Label: d.Label}
			case known:
				s.certain(s.set(id))
			case s.describe(id, m, "", false) != nil:
				continue
			default:
				d = description{Files: len(m.Files), Bytes: m.Bytes()}
			}
		}
		info, err := os.Stat(s.used(id))
		if err != nil {
			info, err = os.Stat(s.set(id))
		}
		if err != nil {
			continue
		}
		out = append(out, Set{ID: id, Label: d.Label, Files: d.Files, Bytes: d.Bytes, Seeded: d.Seeded, LastUsed: info.ModTime()})
	}
	return out
}

// load reads a set's manifest, which its ID proves right: ErrNoSet when
// there is none, errEntry when it is another, and any other error when it
// can't be told.
func (s *Store) load(id string) (Manifest, error) {
	if !ValidID(id) {
		return Manifest{}, ErrNoSet
	}
	return readEntry(s.set(id), id)
}

func readEntry(file, id string) (Manifest, error) {
	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return Manifest{}, ErrNoSet
	}
	if err != nil {
		return Manifest{}, err
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != id {
		return Manifest{}, errEntry
	}
	return ParseManifest(bytes.NewReader(raw))
}

// Busy says whether a job holds the set id right now.
func (s *Store) Busy(id string) bool {
	release, ok := filelock.TryLock(s.set(id) + ".lock")
	if ok {
		release()
	}
	return !ok
}

// InUse is a set held for a job: nothing removes it until Release.
type InUse struct {
	Manifest Manifest
	Release  func()
	id       string
	store    *Store
}

// Use holds the set id for a job, and marks it used now.
func (s *Store) Use(id string) (*InUse, error) {
	m, err := s.load(id) // before a lock file is made for it
	if err == nil {
		var unlock func()
		if unlock, err = filelock.LockShared(s.set(id) + ".lock"); err != nil {
			return nil, err
		}
		if m, err = s.load(id); err == nil {
			now := s.now()
			_ = os.Chtimes(s.used(id), now, now)
			return &InUse{Manifest: m, Release: sync.OnceFunc(unlock), id: id, store: s}, nil
		}
		unlock()
	}
	switch {
	case errors.Is(err, errEntry):
		err = s.discard(id)
	case !errors.Is(err, ErrNoSet):
		// Nor does this machine say any more that it has the set (Sets), so
		// it is asked for again, and entered anew.
		s.doubted(s.set(id))
		err = fmt.Errorf("%w: %w", ErrNoSet, err)
	}
	return nil, err
}

// discard takes the set id out of the store when its entry is damaged, and
// says that it isn't here: then it is asked for again, and entered again as
// soon as its files are found to be here.
func (s *Store) discard(id string) error {
	unlock, err := filelock.Lock(s.lock())
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := s.load(id); errors.Is(err, errEntry) {
		if err := s.retire(id); err != nil {
			return err
		}
	}
	return ErrNoSet
}

// VerifyResult is what reading a whole set found.
type VerifyResult struct {
	Files   int   `json:"files"`
	Bytes   int64 `json:"bytes"`
	Damaged int   `json:"damaged"` // files that are missing or hold something else
}

// Verify reads every file of m. Damaged ones go, with the sets that name
// them, so Missing asks for them again. A damaged entry of m it puts right.
func (s *Store) Verify(ctx context.Context, m Manifest) (VerifyResult, error) {
	res := VerifyResult{Files: len(m.Files), Bytes: m.Bytes()}
	unique := map[string]File{}
	for _, f := range m.Files {
		if f.Size > 0 {
			unique[f.SHA256] = f
		}
	}
	bad := map[string]bool{}
	var mu sync.Mutex
	err := each(ctx, slices.Collect(maps.Values(unique)), func(f File) error {
		ok, err := holds(s.blob(f.SHA256), f)
		if err == nil && !ok {
			mu.Lock()
			bad[f.SHA256] = true
			mu.Unlock()
		}
		return err
	})
	if err != nil {
		return res, err
	}
	if len(bad) > 0 {
		var damaged *DamagedError
		if err := s.drop(m, bad); !errors.As(err, &damaged) {
			return res, err
		}
		res.Damaged = damaged.Files
	}
	if _, err := s.load(m.ID()); err != nil && !errors.Is(err, ErrNoSet) {
		if err := s.reenter(m); err != nil {
			return res, err
		}
	}
	// The folder containers see may be made of files of its own.
	if _, err := os.Lstat(s.tree(m.ID())); err != nil {
		return res, nil
	}
	unlock, err := filelock.Lock(s.tree(m.ID()) + ".lock")
	if err != nil {
		return res, err
	}
	defer unlock()
	return res, each(ctx, m.Files, func(f File) error {
		path := filepath.Join(s.tree(m.ID()), filepath.FromSlash(f.Path))
		tree, err := os.Lstat(path)
		if err != nil {
			return nil // the tree's next use mends it
		}
		if blob, err := os.Lstat(s.blob(f.SHA256)); err == nil && os.SameFile(tree, blob) {
			return nil
		}
		if ok, err := holds(path, f); err != nil || ok {
			return err
		}
		return removeFile(path)
	})
}

// reenter writes the entry of m anew, whose files were found right.
func (s *Store) reenter(m Manifest) error {
	unlock, err := filelock.LockShared(s.lock())
	if err != nil {
		return err
	}
	defer unlock()
	if want, err := s.Lacks(m); err != nil || len(want) > 0 {
		return err
	}
	return s.enter(m.ID(), m)
}

// drop removes damaged files and the sets that name them, and returns the
// DamagedError that says how many of m's files they were. They go from the
// trees too, which may hold them as links or clones that look right: a job
// that runs there finds a file missing, not a wrong one.
func (s *Store) drop(m Manifest, bad map[string]bool) error {
	unlock, err := filelock.Lock(s.lock())
	if err != nil {
		return err
	}
	defer unlock()
	damaged := &DamagedError{}
	for _, f := range m.Files {
		if bad[f.SHA256] {
			damaged.Files++
		}
	}
	here, gone, err := s.ids()
	if err != nil {
		return err
	}
	own := m.ID()
	inTrees := map[string]File{} // where trees have them
	look := func(id string, set Manifest) (hit bool) {
		for _, f := range set.Files {
			if bad[f.SHA256] {
				hit = true
				inTrees[filepath.Join(s.tree(id), filepath.FromSlash(f.Path))] = f
			}
		}
		return hit
	}
	for _, id := range here {
		set, err := m, error(nil)
		if id != own {
			set, err = s.load(id)
		}
		if err != nil {
			// Whether it names one can't be told: it stays, and its next use
			// finds out.
			err = s.distrust(id)
		} else if look(id, set) {
			err = s.retire(id)
		}
		if err != nil {
			return err
		}
	}
	for _, id := range gone {
		// A job may still run in its tree. An entry that can't be read holds
		// up nothing: the tree's next use reads all of it.
		set, _ := readEntry(s.recheck(id), id)
		look(id, set)
	}
	var stuck error
	for sha := range bad {
		stuck = errors.Join(stuck, removeFile(s.blob(sha)))
	}
	for path, f := range inTrees {
		// A copy or an older clone may be right still. One that can't go is
		// found by the tree's next use.
		if ok, _ := holds(path, f); !ok {
			_ = removeFile(path)
		}
	}
	if stuck != nil {
		return stuck // only a person can help: it names the file
	}
	return damaged
}

// retire takes the set id out of the store because of a damaged file. Only
// its entry goes, as a job may be using the set right now. It stays as the
// note to read its tree, and keeps the set's other files for a while: sent
// again, only the damaged one is missing. The caller holds the store's lock.
func (s *Store) retire(id string) error {
	now := s.now()
	_ = os.Chtimes(s.set(id), now, now) // when it went
	return os.Rename(s.set(id), s.recheck(id))
}

// distrust has the next use of the set id read all of its tree.
func (s *Store) distrust(id string) error {
	f, err := os.OpenFile(s.recheck(id), os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// entered is the entry of the set id, nil when it has none. The entry of a
// set that went and came back is another file.
func (s *Store) entered(id string) fs.FileInfo {
	info, err := os.Lstat(s.set(id))
	if err != nil {
		return nil
	}
	// On Windows Go looks a file's ID up when it is first compared: by then
	// the name may be the other file's. Comparing it with itself does it now.
	os.SameFile(info, info)
	return info
}

// settle ends a use that put stored files somewhere without reading them,
// and began when the set's entry was entry. If the set went meanwhile, one
// of them may be the damaged one. If not, done runs before it can go.
func (s *Store) settle(id string, entry fs.FileInfo, done func()) error {
	unlock, err := filelock.LockShared(s.lock())
	if err != nil {
		return err
	}
	defer unlock()
	if now := s.entered(id); entry == nil || now == nil || !os.SameFile(entry, now) {
		return ErrNoSet
	}
	done()
	return nil
}

// --- Removing ---------------------------------------------------------------

// Remove deletes the set id and the files no other set names, but for those
// in keep, unless a job uses it or used it since before. It says how many
// bytes went.
func (s *Store) Remove(id string, before time.Time, keep map[string]bool) (int64, error) {
	if !ValidID(id) {
		return 0, ErrNoSet
	}
	release, ok := filelock.TryLock(s.set(id) + ".lock")
	if !ok {
		return 0, ErrInUse
	}
	defer release()
	unlock, err := filelock.Lock(s.lock())
	if err != nil {
		return 0, err
	}
	defer unlock()
	if info, err := os.Stat(s.used(id)); err == nil && info.ModTime().After(before) {
		return 0, ErrInUse
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) && s.inDoubt(s.used(id)) {
		return 0, err
	}
	m, err := s.load(id)
	if err != nil {
		if !errors.Is(err, ErrNoSet) && !errors.Is(err, errEntry) && s.inDoubt(s.set(id)) {
			return 0, err
		}
		// Only the list goes: without it the files are leftovers, and what
		// other sets need makes no difference.
		if err := removeFile(s.set(id)); err != nil {
			return 0, err
		}
		return 0, s.removeRest(id, release)
	}
	named, _, err := s.named(id, keep)
	if err != nil {
		return 0, err
	}
	if err := removeFile(s.set(id)); err != nil {
		return 0, err
	}
	freed, err := s.removeUnnamed(m, named)
	if err != nil {
		return freed, err
	}
	return freed, s.removeRest(id, release)
}

// stored is how many bytes of f the store holds: all or none.
func (s *Store) stored(f File) int64 {
	if _, err := os.Lstat(s.blob(f.SHA256)); err != nil {
		return 0
	}
	return f.Size
}

// removeUnnamed removes the files of m that aren't named.
func (s *Store) removeUnnamed(m Manifest, named map[string]bool) (freed int64, err error) {
	for _, f := range m.Files {
		if f.Size == 0 || named[f.SHA256] {
			continue
		}
		named[f.SHA256] = true // once
		size := s.stored(f)
		if err := removeFile(s.blob(f.SHA256)); err != nil {
			return freed, err
		}
		freed += size
	}
	return freed, nil
}

// removeRest removes what is left of a set once its entry is gone, last the
// lock that release lets go of.
func (s *Store) removeRest(id string, release func()) error {
	if err := errors.Join(removeTree(s.tree(id)), removeTree(s.tree(id)+".tmp"), removeFile(s.tree(id)+".lock"),
		removeFile(s.used(id)), removeFile(s.recheck(id))); err != nil {
		return err
	}
	for _, list := range []string{s.set(id), s.recheck(id), s.used(id)} {
		s.certain(list)
	}
	filelock.Remove(s.set(id)+".lock", release)
	return nil
}

// named are the files the sets name, but for the set but, and those in keep.
// The sets that went for a damaged file (retire) count: gone has these by
// their ID, with the bytes no other set names. An error means that it can't
// be told what some set names, and then no file may go: sending a large set
// again takes hours. That lasts no longer than doubtLasts: then the set
// names nothing. The caller holds the store's lock, or asks again once it
// does.
func (s *Store) named(but string, keep map[string]bool) (names map[string]bool, gone map[string]int64, err error) {
	here, went, err := s.ids()
	if err != nil {
		return nil, nil, err
	}
	names, gone = map[string]bool{}, map[string]int64{}
	maps.Copy(names, keep)
	add := func(file, id string) (own []File, err error) {
		m, err := readEntry(file, id)
		if err == nil {
			s.certain(file)
		} else if !errors.Is(err, ErrNoSet) && s.inDoubt(file) {
			return nil, fmt.Errorf("can't tell what the data set %s needs, so until %s no file goes: %w",
				id[:12], s.doubted(file).Local().Format("Jan 2 15:04"), err)
		}
		for _, f := range m.Files {
			if !names[f.SHA256] {
				names[f.SHA256] = true
				own = append(own, f)
			}
		}
		return own, nil
	}
	for _, id := range here {
		if id != but {
			if _, err := add(s.set(id), id); err != nil {
				return nil, nil, err
			}
		}
	}
	for _, id := range went {
		if id != but {
			own, err := add(s.recheck(id), id)
			if err != nil {
				return nil, nil, err
			}
			gone[id] = 0
			for _, f := range own {
				gone[id] += s.stored(f)
			}
		}
	}
	return names, gone, nil
}

// Uses are the files each set names with their sizes, for adding up what
// removing sets would free. A set whose manifest can't be read has none.
func (s *Store) Uses(id string) map[string]int64 {
	out := map[string]int64{}
	m, _ := s.load(id)
	for _, f := range m.Files {
		if f.Size > 0 {
			out[f.SHA256] = f.Size
		}
	}
	return out
}

// Leftover is something in the store no set needs: a file sent for a set
// that was never committed, part of one, what is left of a set whose entry
// is gone, or a list that was cut off as it was written.
type Leftover struct {
	Bytes   int64
	Changed time.Time
	Part    bool // it came in only partly
	path    string
	set     string // the ID of the set it is left of
}

// Leftovers lists what no set needs, but for files in keep. With an error it
// leaves out the stored files: it can't be told which of them some set names.
func (s *Store) Leftovers(keep map[string]bool) ([]Leftover, error) {
	var out []Leftover
	named, gone, doubt := s.named("", keep)
	if doubt == nil {
		_ = filepath.WalkDir(filepath.Join(s.dir, "blobs"), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || named[d.Name()] {
				return nil
			}
			if info, err := d.Info(); err == nil {
				out = append(out, Leftover{Bytes: info.Size(), Changed: changed(info), path: p})
			}
			return nil
		})
	}
	entries, _ := os.ReadDir(filepath.Join(s.dir, "incoming"))
	for _, e := range entries {
		if sha, _, _ := strings.Cut(e.Name(), "."); keep[sha] {
			continue
		}
		if part, ok := strings.CutSuffix(e.Name(), ".lock"); ok {
			if _, err := os.Stat(s.incoming(part) + ".part"); err == nil {
				continue // it goes with the part
			}
		}
		if info, err := e.Info(); err == nil {
			out = append(out, Leftover{Bytes: info.Size(), Changed: changed(info), Part: true, path: filepath.Join(s.dir, "incoming", e.Name())})
		}
	}
	for _, dir := range []string{"", "sets", "used"} { // where replaceFile was stopped
		entries, _ := os.ReadDir(filepath.Join(s.dir, dir))
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), newFile) {
				continue
			}
			if info, err := e.Info(); err == nil {
				out = append(out, Leftover{Bytes: info.Size(), Changed: changed(info), path: filepath.Join(s.dir, dir, e.Name())})
			}
		}
	}
	rest := map[string]time.Time{} // of sets without an entry, by ID: when it last changed
	for _, dir := range []string{"trees", "used", "sets"} {
		entries, _ := os.ReadDir(filepath.Join(s.dir, dir))
		for _, e := range entries {
			id, _, _ := strings.Cut(e.Name(), ".")
			if !ValidID(id) {
				continue
			}
			if _, err := os.Stat(s.set(id)); !errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if info, err := e.Info(); err == nil && !info.ModTime().Before(rest[id]) {
				rest[id] = info.ModTime()
			}
		}
	}
	for id, last := range rest {
		out = append(out, Leftover{Bytes: gone[id], Changed: last, set: id})
	}
	return out, doubt
}

// changed is when a file in the store last changed. A checked one has the
// one fixed time from then on, so when it came is in its ctime.
func changed(info fs.FileInfo) time.Time {
	return time.Unix(0, max(info.ModTime().UnixNano(), stampOf(info).ctime))
}

// RemoveLeftovers removes those of left that are still no set's, but for
// files in keep, unless a transfer that may need them did something since
// before, and says how many bytes went.
func (s *Store) RemoveLeftovers(left []Leftover, before time.Time, keep map[string]bool) (int64, error) {
	unlock, err := filelock.Lock(s.lock())
	if err != nil {
		return 0, err
	}
	defer unlock()
	named, _, doubt := s.named("", keep)
	var freed int64
	var failed error
	for _, l := range left {
		if s.LastArrival().After(before) {
			return freed, ErrInUse
		}
		name := filepath.Base(l.path)
		bytes, err := l.Bytes, error(nil)
		switch {
		case l.set != "":
			if _, err := os.Stat(s.set(l.set)); !errors.Is(err, fs.ErrNotExist) {
				continue
			}
			release, ok := filelock.TryLock(s.set(l.set) + ".lock")
			if !ok {
				continue // a job still uses it
			}
			m, unread := readEntry(s.recheck(l.set), l.set)
			bytes, err = 0, s.removeRest(l.set, release)
			release()
			if err == nil && !errors.Is(unread, ErrNoSet) {
				if named, _, doubt = s.named("", keep); doubt == nil {
					bytes, err = s.removeUnnamed(m, named)
				}
			}
		case l.Part:
			sha, _, _ := strings.Cut(name, ".")
			if validSHA(sha) {
				release, ok := filelock.TryLock(s.incoming(sha) + ".lock")
				if !ok {
					continue // more of it is coming in
				}
				err = removeFile(s.incoming(sha) + ".part")
				filelock.Remove(s.incoming(sha)+".lock", release)
			} else {
				err = removeFile(l.path)
			}
		case !validSHA(name):
			err = removeFile(l.path)
		case doubt != nil:
			failed = doubt
			continue
		case named[name]:
			continue
		default:
			err = removeFile(l.path)
		}
		if err != nil {
			failed = err
			continue
		}
		freed += bytes
	}
	return freed, failed
}

// removeFile removes a file that may be gone already.
func removeFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, fs.ErrPermission) {
		_ = os.Chmod(path, 0o644) // read-only, which Windows doesn't remove
		err = os.Remove(path)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// removeTree is os.RemoveAll for read-only files too, on Windows.
func removeTree(dir string) error {
	if os.RemoveAll(dir) == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// --- Pins -------------------------------------------------------------------

// pinsLast: a coordinator not heard from this long no longer keeps the sets
// it named.
const pinsLast = 7 * 24 * time.Hour

type pins struct {
	At   time.Time `json:"at"`
	Sets []string  `json:"sets"`
}

// errPins: pins.json holds something else.
var errPins = errors.New("the list of the data sets jobs wait for is damaged")

func (s *Store) readPins() (map[string]pins, error) {
	raw, err := os.ReadFile(s.pinned())
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]pins{}, nil
	}
	if err != nil {
		s.doubted(s.pinned())
		return nil, err
	}
	s.certain(s.pinned())
	all := map[string]pins{}
	if json.Unmarshal(raw, &all) != nil {
		return map[string]pins{}, errPins
	}
	return all, nil
}

// SetPins replaces the sets the coordinator owner keeps for its waiting and
// running jobs. It comes every minute, so it writes only news.
func (s *Store) SetPins(owner string, sets []string) error {
	known := func(all map[string]pins, err error) bool {
		old, had := all[owner]
		return err == nil && (!had && len(sets) == 0 || had && slices.Equal(old.Sets, sets) && s.now().Sub(old.At) < time.Hour)
	}
	if known(s.readPins()) {
		return nil
	}
	unlock, err := filelock.Lock(filepath.Join(s.dir, "pins.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	all, err := s.readPins()
	if err != nil && !errors.Is(err, errPins) {
		if s.inDoubt(s.pinned()) {
			return err
		}
		all = map[string]pins{} // every coordinator says its own again
	}
	maps.DeleteFunc(all, func(_ string, p pins) bool { return s.now().Sub(p.At) > pinsLast })
	if all[owner] = (pins{At: s.now(), Sets: sets}); len(sets) == 0 {
		delete(all, owner)
	}
	raw, err := json.Marshal(all)
	if err != nil {
		return err
	}
	if err := replaceFile(s.pinned(), raw); err != nil {
		return err
	}
	s.certain(s.pinned())
	return nil
}

// Pins are the sets coordinators keep for their jobs. With an error it can't
// be told, and none may go.
func (s *Store) Pins() (map[string]bool, error) {
	all, err := s.readPins()
	if err != nil {
		// Whatever it said is over once it is this old.
		since := s.now()
		if !errors.Is(err, errPins) {
			since = s.doubted(s.pinned()).Add(-doubtLasts)
		} else if info, err := os.Stat(s.pinned()); err == nil {
			since = info.ModTime()
		}
		if s.now().Sub(since) > pinsLast {
			return map[string]bool{}, nil
		}
		return nil, err
	}
	out := map[string]bool{}
	for _, p := range all {
		if s.now().Sub(p.At) <= pinsLast {
			for _, id := range p.Sets {
				out[id] = true
			}
		}
	}
	return out, nil
}
