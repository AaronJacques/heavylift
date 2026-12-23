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
	"path"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"

	"takt.now/takt/internal/filelock"
)

// treeWorkers make files at once.
const treeWorkers = 4

// each runs do on every file, a few at a time, until one fails.
func each(ctx context.Context, files []File, do func(File) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var turn atomic.Int64
	var wg sync.WaitGroup
	for range min(treeWorkers, len(files)) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(turn.Add(1)) - 1
				if i >= len(files) {
					return
				}
				if err := do(files[i]); err != nil {
					cancel(err)
				}
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

// checked says which files of the set aren't sound in the store.
func (u *InUse) checked(ctx context.Context) (map[string]bool, error) {
	bad := map[string]bool{}
	var mu sync.Mutex
	err := each(ctx, u.Manifest.Files, func(f File) error {
		if f.Size == 0 {
			return nil
		}
		ok, err := sound(u.store.blob(f.SHA256), f)
		if err == nil && !ok {
			mu.Lock()
			bad[f.SHA256] = true
			mu.Unlock()
		}
		return err
	})
	return bad, err
}

// Tree is the set as a folder a container can mount read-only, with every
// file's size and time looked at. The first use makes it, of links to the
// stored files where that is possible, so it takes no room of its own.
func (u *InUse) Tree() (string, error) {
	s, ctx := u.store, context.Background()
	dir := s.tree(u.id)
	unlock, err := filelock.Lock(dir + ".lock")
	if err != nil {
		return "", err
	}
	defer unlock()
	entry := s.entered(u.id) // before the look at the note, which drop leaves when the entry goes
	look := sound
	if _, err := os.Lstat(s.recheck(u.id)); !errors.Is(err, fs.ErrNotExist) {
		look = holds
	}
	if _, missing := os.Lstat(dir); missing == nil {
		err = u.mend(ctx, dir, look)
	} else {
		err = u.makeTree(ctx, dir)
	}
	if err != nil {
		return "", err
	}
	return dir, s.settle(u.id, entry, func() { _ = removeFile(s.recheck(u.id)) })
}

// makeTree makes the tree at dir, whole or not at all.
func (u *InUse) makeTree(ctx context.Context, dir string) error {
	s := u.store
	bad, err := u.checked(ctx)
	if err != nil {
		return err
	}
	if len(bad) > 0 {
		return s.drop(u.Manifest, bad)
	}
	tmp := dir + ".tmp"
	if err := removeTree(tmp); err != nil {
		return err
	}
	if err := u.makeDirs(tmp, true); err != nil {
		_ = removeTree(tmp)
		return err
	}
	if err := u.placeAll(ctx, u.Manifest.Files, tmp); err != nil {
		_ = removeTree(tmp)
		return err
	}
	return os.Rename(tmp, dir)
}

// makeDirs makes the set's folders at dir. In a fresh one, a folder that is
// there already is another of the set's, whose name this disk can't tell
// from it: they would become one.
func (u *InUse) makeDirs(dir string, fresh bool) error {
	if runtime.GOOS == "windows" {
		if err := u.Manifest.CheckWindowsNames(""); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	made, last := map[string]bool{}, "."
	for _, f := range u.Manifest.Files {
		d := path.Dir(f.Path)
		if d == last {
			continue
		}
		last = d
		for i := range len(d) + 1 {
			if i < len(d) && d[i] != '/' || made[d[:i]] || d == "." {
				continue
			}
			made[d[:i]] = true
			err := os.Mkdir(filepath.Join(dir, filepath.FromSlash(d[:i])), 0o755)
			if errors.Is(err, fs.ErrExist) {
				if !fresh {
					continue
				}
				err = nameTaken(d[:i])
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// placeAll puts stored files into the tree in dir.
func (u *InUse) placeAll(ctx context.Context, files []File, dir string) error {
	bad := map[string]bool{}
	var mu sync.Mutex
	err := each(ctx, files, func(f File) error {
		ok, err := u.store.place(f, filepath.Join(dir, filepath.FromSlash(f.Path)))
		if err == nil && !ok {
			mu.Lock()
			bad[f.SHA256] = true
			mu.Unlock()
		}
		return err
	})
	if err == nil && len(bad) > 0 {
		err = u.store.drop(u.Manifest, bad)
	}
	return err
}

// place puts a stored file at dst in a tree. A file system may allow only
// so many links to a file, or none: then it is a copy, and ok says whether
// what it read is right.
func (s *Store) place(f File, dst string) (ok bool, err error) {
	if f.Size > 0 {
		// A Mac clones faster than it links, and a clone is a file of its own.
		ways := []func(string, string) error{s.link}
		if runtime.GOOS == "darwin" {
			ways = []func(string, string) error{s.clone, s.link}
		}
		for _, way := range ways {
			err := way(s.blob(f.SHA256), dst)
			if err == nil {
				return true, nil
			}
			if errors.Is(err, fs.ErrExist) {
				return false, nameTaken(f.Path)
			}
		}
	}
	return s.copyFile(f, dst, 0o444)
}

// nameTaken: the paths of a set differ, but not every file system tells
// a.jpg from A.jpg.
func nameTaken(p string) error {
	return fmt.Errorf("%s can't be made here: this disk takes its name for that of another file or folder in the data set", p)
}

// copyFile writes a stored file to dst, and says whether what it read is
// what the file should hold: not when it can't be read. ErrNoSet when it
// went meanwhile, as another job found the set damaged.
func (s *Store) copyFile(f File, dst string, mode fs.FileMode) (bool, error) {
	sum, unread, err := s.copyOnce(f, dst)
	if unread != nil && !errors.Is(unread, fs.ErrNotExist) {
		if ok, err := holds(s.blob(f.SHA256), f); err != nil || !ok {
			return false, err
		}
		sum, unread, err = s.copyOnce(f, dst) // only for a moment
	}
	switch {
	case errors.Is(unread, fs.ErrNotExist):
		return false, ErrNoSet
	case unread != nil:
		return false, unread
	case err != nil:
		return false, err
	case sum != f.SHA256:
		return false, os.Remove(dst)
	}
	return true, finish(dst, mode)
}

// copyOnce makes dst, or leaves nothing there. unread is what kept it from
// reading the stored file, err what else went wrong.
func (s *Store) copyOnce(f File, dst string) (sum string, unread, err error) {
	w, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return "", nil, nameTaken(f.Path)
	}
	if err != nil {
		return "", nil, err
	}
	h := sha256.New()
	if f.Size > 0 {
		var r io.ReadCloser
		if r, unread = openStored(s.blob(f.SHA256)); unread == nil {
			from := &source{Reader: r}
			_, err = io.Copy(io.MultiWriter(w, h), from)
			_ = r.Close()
			if from.failed != nil {
				unread, err = from.failed, nil
			}
		}
	}
	if closed := w.Close(); err == nil {
		err = closed
	}
	if unread != nil || err != nil {
		_ = os.Remove(dst)
	}
	return hex.EncodeToString(h.Sum(nil)), unread, err
}

// source keeps the error reading ended with, to tell it from one writing.
type source struct {
	io.Reader
	failed error
}

func (r *source) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.failed = err
	}
	return n, err
}

// mend looks at every file of a tree made before, as look does, and puts
// right what changed there while the store still has it.
func (u *InUse) mend(ctx context.Context, dir string, look func(string, File) (bool, error)) error {
	s := u.store
	files, dirs := map[string]bool{}, map[string]bool{".": true}
	for _, f := range u.Manifest.Files {
		files[f.Path] = true
		for d := path.Dir(f.Path); !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if rel = filepath.ToSlash(rel); d.IsDir() && dirs[rel] || d.Type().IsRegular() && files[rel] {
			return nil
		}
		// Not the set's, or not what it was: the job must not see it.
		if err := removeTree(p); err != nil {
			return err
		}
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return err
	}
	bad := map[string]bool{}
	var broken []File
	var mu sync.Mutex
	err = each(ctx, u.Manifest.Files, func(f File) error {
		ok, err := look(filepath.Join(dir, filepath.FromSlash(f.Path)), f)
		if err != nil || ok {
			return err
		}
		stored := f.Size == 0
		if !stored {
			if stored, err = look(s.blob(f.SHA256), f); err != nil {
				return err
			}
		}
		mu.Lock()
		defer mu.Unlock()
		broken = append(broken, f)
		if !stored {
			bad[f.SHA256] = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(bad) > 0 {
		return s.drop(u.Manifest, bad)
	}
	if len(broken) == 0 {
		return nil
	}
	if err := u.makeDirs(dir, false); err != nil {
		return err
	}
	for _, f := range broken {
		if err := removeFile(filepath.Join(dir, filepath.FromSlash(f.Path))); err != nil {
			return err
		}
	}
	return u.placeAll(ctx, broken, dir)
}

// Copy makes the set's folder at dst as files of the job's own, which it may
// change. Where the disk can, they share their room with the stored ones
// until then. verified says every byte was read and is right; otherwise the
// files' sizes and times were looked at. dst must be missing or empty.
func (u *InUse) Copy(ctx context.Context, dst string) (verified bool, err error) {
	if info, err := os.Lstat(dst); err == nil && !info.IsDir() {
		return false, fmt.Errorf("%s is no folder", dst)
	}
	if entries, err := os.ReadDir(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	} else if len(entries) > 0 {
		return false, fmt.Errorf("%s isn't empty", dst)
	}
	s := u.store
	entry := s.entered(u.id)
	bad, err := u.checked(ctx)
	if err != nil {
		return false, err
	}
	if len(bad) > 0 {
		return false, s.drop(u.Manifest, bad)
	}
	defer func() {
		if err != nil {
			_ = removeTree(dst)
		}
	}()
	if err := u.makeDirs(dst, true); err != nil {
		return false, err
	}
	var mu sync.Mutex
	var cloned atomic.Bool
	err = each(ctx, u.Manifest.Files, func(f File) error {
		to := filepath.Join(dst, filepath.FromSlash(f.Path))
		if f.Size > 0 {
			switch err := s.clone(s.blob(f.SHA256), to); {
			case err == nil:
				cloned.Store(true)
				_ = os.Chmod(to, 0o644) // the mode of the stored file came along
				return finish(to, 0o644)
			case errors.Is(err, fs.ErrExist):
				return nameTaken(f.Path)
			}
		}
		ok, err := s.copyFile(f, to, 0o644)
		if err == nil && !ok {
			mu.Lock()
			bad[f.SHA256] = true
			mu.Unlock()
		}
		return err
	})
	if err == nil && len(bad) > 0 {
		err = s.drop(u.Manifest, bad)
	}
	if err == nil && cloned.Load() {
		err = s.settle(u.id, entry, func() {})
	}
	return !cloned.Load(), err
}
