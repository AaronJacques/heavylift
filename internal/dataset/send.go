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
)

// ChangedError says that a file is no longer what was hashed. Nobody has
// looked for a key in what it holds now, so none of that is sent: list and
// hash the folder again.
type ChangedError struct {
	Path string // from the project's folder
	// Unseen: its size and times are still those of what was hashed, so only
	// reading every file shows what it holds (Options.ReadAll).
	Unseen bool
}

func (e *ChangedError) Error() string { return e.Path + " " + errChanging.Error() }

// Contents gives the files of a hashed data folder, to send them.
type Contents struct {
	dir    *os.Root
	folder string
	at     map[string]entry
}

// Open opens the folder to send the files r found in it.
func (l *Listing) Open(r Result) (*Contents, error) {
	top, err := os.OpenRoot(l.root)
	if err != nil {
		return nil, err
	}
	defer top.Close()
	dir, err := top.OpenRoot(filepath.FromSlash(l.folder))
	if err != nil {
		return nil, err
	}
	return &Contents{dir: dir, folder: l.folder, at: r.at}, nil
}

func (c *Contents) Close() { _ = c.dir.Close() }

// Add puts length bytes of the file sha, from offset on, into the pack w. It
// fails with a *ChangedError as soon as the file isn't the one that was
// hashed.
func (c *Contents) Add(w *PackWriter, sha string, offset, length int64) error {
	e, ok := c.at[sha]
	if !ok {
		return fmt.Errorf("%s holds no file %s", c.folder, sha)
	}
	f, err := c.open(e)
	if err != nil {
		return err
	}
	defer f.Close()
	same := &unchanged{f: f, stamp: e.stamp}
	err = w.Add(sha, e.stamp.size, offset, length, io.NewSectionReader(same, offset, length))
	if same.changed || errors.Is(err, io.ErrUnexpectedEOF) {
		return c.changed(e)
	}
	return err
}

// Check reads the file sha. It fails with a *ChangedError when that holds
// something else, though its times may not say so.
func (c *Contents) Check(ctx context.Context, sha string) error {
	e, ok := c.at[sha]
	if !ok {
		return fmt.Errorf("%s holds no file %s", c.folder, sha)
	}
	f, err := c.open(e)
	if err != nil {
		return err
	}
	defer f.Close()
	h, buf := sha256.New(), make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("%s/%s can't be read: %w", c.folder, e.path, err)
		}
	}
	if hex.EncodeToString(h.Sum(nil)) != sha {
		return &ChangedError{Path: c.folder + "/" + e.path, Unseen: true}
	}
	return nil
}

// cloneTo makes dst a clone of the file sha, which holds just that. It reads
// the clone: a program that has the file mapped into its memory changes it
// long before its times tell.
func (c *Contents) cloneTo(sha, dst string, clone func(*os.File, string) error) error {
	e, ok := c.at[sha]
	if !ok {
		return fmt.Errorf("%s holds no file %s", c.folder, sha)
	}
	f, err := c.open(e)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := clone(f, dst); err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if stampOf(info) != e.stamp {
		return c.changed(e)
	}
	if sum, err := hashStored(dst); err != nil {
		return err
	} else if sum != sha {
		return &ChangedError{Path: c.folder + "/" + e.path, Unseen: true}
	}
	return nil
}

func (c *Contents) changed(e entry) error { return &ChangedError{Path: c.folder + "/" + e.path} }

// open opens the file at e, which must be the one hashed: no link that took
// its place is followed.
func (c *Contents) open(e entry) (*os.File, error) {
	name := filepath.FromSlash(e.path)
	failed := func(err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return c.changed(e)
		}
		return fmt.Errorf("%s/%s can't be read: %w", c.folder, e.path, err)
	}
	listed, err := c.dir.Lstat(name)
	if err != nil {
		return nil, failed(err)
	}
	if !listed.Mode().IsRegular() {
		return nil, c.changed(e)
	}
	f, err := c.dir.OpenFile(name, openFlags, 0)
	if err != nil {
		return nil, failed(err)
	}
	if info, err := f.Stat(); err != nil || !os.SameFile(listed, info) || stampOf(info) != e.stamp {
		_ = f.Close()
		return nil, c.changed(e)
	}
	return f, nil
}

// unchanged gives what it read of f only once it knows that f was still the
// file with that stamp.
type unchanged struct {
	f       *os.File
	stamp   stamp
	changed bool
}

func (u *unchanged) ReadAt(p []byte, off int64) (int, error) {
	n, err := u.f.ReadAt(p, off)
	if info, statErr := u.f.Stat(); statErr != nil || stampOf(info) != u.stamp {
		u.changed = true
		return 0, errChanging
	}
	return n, err
}
