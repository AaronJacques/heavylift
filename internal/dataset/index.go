package dataset

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// stamp is what tells whether a file changed without reading it.
type stamp struct {
	size  int64
	mtime int64 // nanoseconds
	ctime int64 // nanoseconds; when it was created on Windows, which keeps no ctime
	inode uint64
}

// Options are how a listing is hashed.
type Options struct {
	// IndexDir keeps the hashes of files between runs, so only changed ones
	// are read again; "" keeps none.
	IndexDir string
	// ReadAll reads every file, whatever the index says.
	ReadAll bool
	// Progress is told now and then how much was read, from any goroutine.
	Progress func(files int, bytes int64)

	now     func() time.Time  // tests: the clock
	midRead func(path string) // tests: called once a file's first part was read
}

// Result is a data folder's set.
type Result struct {
	Manifest    Manifest
	Hashed      int // files read; the others were unchanged since last time
	HashedBytes int64

	at     map[string]entry // a file with each content, as it was then
	stamps []stamp          // of all files, in the listing's order
}

const (
	// hashWorkers read files at once: more gained nothing where measured.
	hashWorkers = 4
	// freshFor: a file changed this shortly before it was read may change
	// again without its times telling, so the index doesn't take it (git
	// has the same rule).
	freshFor = 2 * time.Second
	// maxReads is how often a file that changes while it is read is tried.
	maxReads = 3
)

// Hash reads the listing's files that aren't in the index and returns their
// data set, or refuses it for the private keys it found in them. The index
// has only files of folders that were not refused. It fails with a
// *ChangedError when the folder changed since it was listed: a set is always
// what the folder held at one moment.
func (l *Listing) Hash(ctx context.Context, opt Options) (Result, error) {
	if opt.now == nil {
		opt.now = time.Now
	}
	top, err := os.OpenRoot(l.root)
	if err != nil {
		return Result{}, err
	}
	defer top.Close()
	dir, err := top.OpenRoot(filepath.FromSlash(l.folder))
	if errors.Is(err, fs.ErrNotExist) {
		return Result{}, &ChangedError{Path: l.folder}
	}
	if err != nil {
		return Result{}, err
	}
	defer dir.Close()

	index := indexFile(opt.IndexDir, l.root, l.folder)
	known := map[string]indexed{}
	if !opt.ReadAll {
		known = readIndex(index)
	}
	files := make([]File, len(l.entries))
	stamps := make([]stamp, len(l.entries))
	next := make([]indexed, len(l.entries))
	var toRead []int
	for i, e := range l.entries {
		if k, ok := known[e.path]; ok && k.stamp == e.stamp {
			files[i], next[i], stamps[i] = File{Path: e.path, Size: e.stamp.size, SHA256: k.sha}, k, e.stamp
			continue
		}
		toRead = append(toRead, i)
	}

	var done, bytes atomic.Int64
	var mu sync.Mutex
	var secret []finding
	read := func(ctx context.Context, which []int) error {
		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		var wg sync.WaitGroup
		var turn atomic.Int64
		for range min(hashWorkers, runtime.NumCPU(), len(which)) {
			wg.Go(func() {
				buf := make([]byte, 1<<20)
				for ctx.Err() == nil {
					n := int(turn.Add(1)) - 1
					if n >= len(which) {
						return
					}
					i := which[n]
					began := opt.now()
					p := l.entries[i].path
					sha, st, key, err := hashFile(ctx, dir, p, buf, opt.midRead)
					if errors.Is(err, fs.ErrNotExist) {
						cancel(&ChangedError{Path: l.folder + "/" + p})
						return
					}
					if err != nil {
						cancel(fmt.Errorf("%s/%s %w", l.folder, p, err))
						return
					}
					if key {
						mu.Lock()
						secret = append(secret, finding{l.folder + "/" + p, true})
						mu.Unlock()
					}
					files[i], stamps[i] = File{Path: p, Size: st.size, SHA256: sha}, st
					if began.Sub(time.Unix(0, max(st.mtime, st.ctime))) >= freshFor {
						next[i] = indexed{stamp: st, sha: sha}
					}
					count, total := done.Add(1), bytes.Add(st.size)
					if opt.Progress != nil {
						opt.Progress(int(count), total)
					}
				}
			})
		}
		wg.Wait()
		return context.Cause(ctx)
	}
	refuse := func() error {
		if len(secret) == 0 {
			return nil
		}
		slices.SortFunc(secret, func(a, b finding) int { return strings.Compare(a.path, b.path) })
		return secretsError(l.folder, secret)
	}
	// Those most likely to hold a key first: one is told of, with all others,
	// before gigabytes of images are read.
	var mayHold, others []int
	for _, i := range toRead {
		if mayHoldKey(l.entries[i].path) {
			mayHold = append(mayHold, i)
		} else {
			others = append(others, i)
		}
	}
	for _, which := range [][]int{mayHold, others} {
		if err := read(ctx, which); err != nil {
			return Result{}, err
		}
		if err := refuse(); err != nil {
			return Result{}, err
		}
	}
	at := make(map[string]entry, len(files))
	for i, f := range files {
		at[f.SHA256] = entry{path: f.Path, stamp: stamps[i]}
	}
	m, err := NewManifest(files)
	if err != nil {
		return Result{}, fmt.Errorf("%s: %w", l.folder, err)
	}
	if index != "" && len(toRead) > 0 {
		// Only a shortcut: without it the next run reads more.
		_ = writeIndex(index, next, l.entries)
	}
	r := Result{Manifest: m, Hashed: len(toRead), HashedBytes: bytes.Load(), at: at, stamps: stamps}
	if err := l.Unchanged(r); err != nil {
		return Result{}, err
	}
	return r, nil
}

// Unchanged lists the folder again. It fails with a *ChangedError unless each
// file is still the one r was read from, and there is no other.
func (l *Listing) Unchanged(r Result) error {
	now, err := Scan(l.root, l.folder)
	if errors.Is(err, fs.ErrNotExist) {
		return &ChangedError{Path: l.folder}
	}
	if err != nil {
		return err
	}
	changed := func(p string) error { return &ChangedError{Path: l.folder + "/" + p} }
	for i, e := range l.entries {
		if i == len(now.entries) || now.entries[i].path > e.path {
			return changed(e.path) // it went
		}
		if n := now.entries[i]; n.path != e.path {
			return changed(n.path)
		} else if n.stamp == r.stamps[i] {
			continue
		}
		// Windows lists a file's times late: ask for the file itself.
		info, err := os.Lstat(filepath.Join(l.root, filepath.FromSlash(l.folder), filepath.FromSlash(e.path)))
		if err != nil || !info.Mode().IsRegular() || stampOf(info) != r.stamps[i] {
			return changed(e.path)
		}
	}
	if len(now.entries) > len(l.entries) {
		return changed(now.entries[len(l.entries)].path)
	}
	return nil
}

var (
	errChanging = errors.New("keeps changing while Takt reads it: stop what writes it, then run again")
	errSwapped  = errors.New("is no longer a file: stop what changes the folder, then run again")
)

// hashFile hashes one file as it is at one moment: one that changes while it
// is read is read again. key says that it holds a private key (searchFor).
func hashFile(ctx context.Context, dir *os.Root, p string, buf []byte, midRead func(string)) (sha string, st stamp, key bool, err error) {
	for range maxReads {
		var same bool
		sha, st, key, same, err = hashOnce(ctx, dir, filepath.FromSlash(p), buf, func() {
			if midRead != nil {
				midRead(p)
			}
		})
		if err != nil || same {
			return sha, st, key, err
		}
	}
	return "", stamp{}, false, errChanging
}

func hashOnce(ctx context.Context, dir *os.Root, name string, buf []byte, midRead func()) (sha string, before stamp, key, same bool, err error) {
	// The folder may have changed since it was listed: still follow no link.
	listed, err := dir.Lstat(name)
	if err != nil {
		return "", before, false, false, fmt.Errorf("can't be read: %w", err)
	}
	if !listed.Mode().IsRegular() {
		return "", before, false, false, errSwapped
	}
	f, err := dir.OpenFile(name, openFlags, 0)
	if err != nil {
		return "", before, false, false, fmt.Errorf("can't be read: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", before, false, false, fmt.Errorf("can't be read: %w", err)
	}
	if !os.SameFile(listed, info) {
		return "", before, false, false, nil
	}
	before = stampOf(info)
	h := sha256.New()
	var finder *keyFinder
	var size int64
	for {
		if err := ctx.Err(); err != nil {
			return "", before, false, false, err
		}
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if size == 0 {
			finder = searchFor(name, before.size, buf[:n])
		}
		if finder != nil {
			_, _ = finder.Write(buf[:n])
		}
		if size == 0 {
			midRead()
		}
		size += int64(n)
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", before, false, false, fmt.Errorf("can't be read: %w", err)
		}
	}
	if info, err = f.Stat(); err != nil {
		return "", before, false, false, fmt.Errorf("can't be read: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), before, finder != nil && finder.found, stampOf(info) == before && size == before.size, nil
}

// The index is a text file per data folder, with a line per file:
//
//	takt-data-index 1
//	<mtime> <ctime> <inode> <size> <sha256> <path>
//	end <sha256 of the lines above>
const indexHeader = "takt-data-index 1\n"

type indexed struct {
	stamp stamp
	sha   string // "": not known
}

// indexFile is the index of the data folder at folder in root, "" for none.
func indexFile(dir, root, folder string) string {
	if dir == "" {
		return ""
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	sum := sha256.Sum256([]byte(root + "\x00" + folder))
	return filepath.Join(dir, hex.EncodeToString(sum[:16]))
}

// readIndex reads an index, empty when there is none or it is damaged.
func readIndex(file string) map[string]indexed {
	out := map[string]indexed{}
	if file == "" {
		return out
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return out
	}
	end := strings.LastIndex(string(raw), "end ")
	if end < 0 {
		return out
	}
	text := string(raw[:end])
	if sum := sha256.Sum256([]byte(text)); string(raw[end:]) != "end "+hex.EncodeToString(sum[:])+"\n" {
		return out
	}
	lines, ok := strings.CutPrefix(text, indexHeader)
	if !ok {
		return out
	}
	for line := range strings.Lines(lines) {
		var k indexed
		var path string
		fields := strings.SplitN(strings.TrimSuffix(line, "\n"), " ", 6)
		if len(fields) == 6 {
			k.sha, path = fields[4], fields[5]
			if _, err := fmt.Sscan(strings.Join(fields[:4], " "), &k.stamp.mtime, &k.stamp.ctime, &k.stamp.inode, &k.stamp.size); err != nil {
				continue
			}
		}
		if validSHA(k.sha) {
			out[path] = k
		}
	}
	return out
}

// writeIndex keeps the hashes of entries that may be trusted next time.
func writeIndex(file string, known []indexed, entries []entry) error {
	var b strings.Builder
	b.WriteString(indexHeader)
	for i, k := range known {
		if k.sha != "" {
			fmt.Fprintf(&b, "%d %d %d %d %s %s\n", k.stamp.mtime, k.stamp.ctime, k.stamp.inode, k.stamp.size, k.sha, entries[i].path)
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	fmt.Fprintf(&b, "end %s\n", hex.EncodeToString(sum[:]))
	return replaceFile(file, []byte(b.String()))
}

// newFile starts the names of files replaceFile is still writing.
const newFile = ".new-"

// replaceFile writes a file whole or not at all.
func replaceFile(file string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(file), newFile+"*")
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	if err == nil {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = os.Rename(f.Name(), file)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}
