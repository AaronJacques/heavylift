package dataset

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// Whatever is wrong with the store must end by itself: the disk would only
// ever fill up, or a set never be used again.

// brokenDisk makes reading the file at path fail with err as often as times
// says, after its first byte.
func brokenDisk(t *testing.T, path string, times int, err error) {
	t.Helper()
	old := openStored
	t.Cleanup(func() { openStored = old })
	var mu sync.Mutex
	openStored = func(p string) (io.ReadCloser, error) {
		r, opened := old(p)
		mu.Lock()
		defer mu.Unlock()
		if opened != nil || p != path || times == 0 {
			return r, opened
		}
		times--
		first := true
		return struct {
			io.Reader
			io.Closer
		}{readerFunc(func(b []byte) (int, error) {
			if first {
				first = false
				return r.Read(b[:1])
			}
			return 0, err
		}), r}, nil
	}
}

// A stored file the disk doesn't give back is as good as damaged: it goes,
// and is sent again.
func TestUnreadableFileIsSentAgain(t *testing.T) {
	copyTo := func(t *testing.T, s *Store, id string) (string, error) {
		dst := filepath.Join(t.TempDir(), "copy")
		_, err := use(t, s, id).Copy(context.Background(), dst)
		return dst, err
	}
	begin := func(t *testing.T, times int, err error) (*Store, string) {
		s := Open(t.TempDir())
		placing["copies"](s)
		id := store(t, s, "d", photos)
		brokenDisk(t, s.blob(sha("two")), times, err)
		return s, id
	}
	heals := func(t *testing.T, s *Store, id string) {
		t.Helper()
		if got := blobs(t, s); !slices.Equal(got, []string{sha("one")}) {
			t.Fatalf("stored %q", got)
		}
		openStored = func(p string) (io.ReadCloser, error) { return os.Open(p) } // its new place is a sound one
		store(t, s, "d", photos)
		dst, err := copyTo(t, s, id)
		if err != nil {
			t.Fatal(err)
		}
		wantFiles(t, "the copy", dst, photos)
	}
	var damaged *DamagedError
	t.Run("found by a native job", func(t *testing.T) {
		s, id := begin(t, -1, syscall.EIO)
		if _, err := copyTo(t, s, id); !errors.As(err, &damaged) || damaged.Files != 1 {
			t.Fatal(err)
		}
		heals(t, s, id)
	})
	t.Run("found as a tree is made", func(t *testing.T) {
		s, id := begin(t, -1, syscall.EIO)
		if _, err := use(t, s, id).Tree(); !errors.As(err, &damaged) || damaged.Files != 1 {
			t.Fatal(err)
		}
		heals(t, s, id)
	})
	t.Run("found by reading all", func(t *testing.T) {
		s, id := begin(t, -1, syscall.EIO)
		verifyFinds(t, s, photos, 1)
		heals(t, s, id)
	})
	t.Run("only for a moment", func(t *testing.T) {
		s, id := begin(t, 1, syscall.EIO)
		if dst, err := copyTo(t, s, id); err != nil {
			t.Error(err)
		} else {
			wantFiles(t, "the copy", dst, photos)
		}
		s, _ = begin(t, 1, syscall.EIO)
		verifyFinds(t, s, photos, 0)
	})
	t.Run("as this computer has too many files open", func(t *testing.T) {
		s, _ := begin(t, -1, syscall.EMFILE)
		if _, err := s.Verify(context.Background(), set(t, photos)); !errors.Is(err, syscall.EMFILE) || len(blobs(t, s)) != 2 {
			t.Errorf("that is no damage, but %q are stored: %v", blobs(t, s), err)
		}
	})
	t.Run("without the right to read it", func(t *testing.T) {
		s := Open(t.TempDir())
		placing["copies"](s)
		store(t, s, "d", photos)
		if err := os.Chmod(s.blob(sha("two")), 0); err != nil {
			t.Fatal(err)
		}
		verifyFinds(t, s, photos, 0)
		if len(blobs(t, s)) != 2 {
			t.Error("a file that is right went")
		}
	})
	t.Run("one that can't be removed either", func(t *testing.T) {
		s := Open(t.TempDir())
		placing["links"](s)
		id := store(t, s, "d", photos)
		tree := treeOf(t, s, id)
		spoil(t, s.blob(sha("one")))
		stuck := s.blob(sha("two"))
		if err := removeFile(stuck); err != nil {
			t.Fatal(err)
		}
		write(t, stuck, map[string]string{"x": "x"}) // a folder in its place
		_, err := s.Verify(context.Background(), set(t, photos))
		refused(t, "without a person's help", err, stuck)
		if _, err := os.Stat(s.blob(sha("one"))); !errors.Is(err, fs.ErrNotExist) {
			t.Error("the other damaged file is still stored")
		}
		wantFiles(t, "a running job's tree", tree, map[string]string{"b/c.jpg": "two", "b/empty.txt": ""})
	})
	t.Run("when the copy can't be written", func(t *testing.T) {
		s, id := begin(t, 0, nil)
		dst := filepath.Join(t.TempDir(), "copy")
		s.clone = func(_, to string) error {
			if filepath.Base(to) == "c.jpg" {
				_ = os.RemoveAll(filepath.Dir(to))
			}
			return errors.ErrUnsupported
		}
		if _, err := use(t, s, id).Copy(context.Background(), dst); err == nil || errors.As(err, &damaged) || len(blobs(t, s)) != 2 {
			t.Errorf("the store is blamed for it: %v", err)
		}
	})
}

// The part of a large file that can't be read comes anew, too: a transfer
// that goes on with it would fail for good.
func TestUnreadablePartIsSentAgain(t *testing.T) {
	s := Open(t.TempDir())
	big := strings.Repeat("0123456789abcdef", largeFile/16+1)
	m := set(t, map[string]string{"big": big})
	put := func(offset, end int) error {
		var b bytes.Buffer
		w := NewPackWriter(&b)
		if err := errors.Join(w.Add(sha(big), int64(len(big)), int64(offset), int64(end-offset), strings.NewReader(big[offset:end])), w.Close()); err != nil {
			t.Fatal(err)
		}
		_, err := s.Put(&b)
		return err
	}
	have := func() int64 {
		want, err := s.Missing(m)
		if err != nil || len(want) != 1 {
			t.Fatalf("missing %v: %v", want, err)
		}
		return want[0].Have
	}
	if err := put(0, 1000); err != nil {
		t.Fatal(err)
	}
	for _, too := range []error{syscall.EMFILE, syscall.EIO} {
		brokenDisk(t, s.incoming(sha(big))+".part", 1, too)
		if err := put(int(have()), len(big)); !errors.Is(err, too) {
			t.Fatalf("stored although nobody could read it: %v", err)
		}
		if got, want := have(), map[error]int64{syscall.EMFILE: int64(len(big)) - 1, syscall.EIO: 0}[too]; got != want {
			t.Errorf("after %v it has %d bytes, want %d", too, got, want)
		}
	}
	if err := put(0, len(big)); err != nil {
		t.Fatal(err)
	}
	if want, err := s.Commit(m, "d"); err != nil || len(want) != 0 {
		t.Errorf("commit wants %v: %v", want, err)
	}
}

// Another job found the set damaged while this one still copies it: that is
// one of the errors that say to start again, not a path of the store.
func TestFileThatWentMeanwhile(t *testing.T) {
	begin := func(t *testing.T) (*Store, string) {
		s := Open(t.TempDir())
		id := store(t, s, "d", photos)
		gone := func(_, dst string) error {
			if filepath.Base(dst) == "c.jpg" {
				_ = removeFile(s.blob(sha("two")))
			}
			return errors.ErrUnsupported
		}
		s.clone = gone
		s.link = gone
		return s, id
	}
	s, id := begin(t)
	if _, err := use(t, s, id).Tree(); !errors.Is(err, ErrNoSet) {
		t.Errorf("a tree: %v", err)
	}
	s, id = begin(t)
	if _, err := use(t, s, id).Copy(context.Background(), filepath.Join(t.TempDir(), "copy")); !errors.Is(err, ErrNoSet) {
		t.Errorf("a copy: %v", err)
	}

	// Or while it is read.
	s = Open(t.TempDir())
	store(t, s, "d", photos)
	old := openStored
	defer func() { openStored = old }()
	openStored = func(path string) (io.ReadCloser, error) {
		b, err := os.ReadFile(path)
		if path == s.blob(sha("two")) {
			_ = removeFile(path)
		}
		return io.NopCloser(strings.NewReader(string(b))), err
	}
	verifyFinds(t, s, photos, 1)
}
