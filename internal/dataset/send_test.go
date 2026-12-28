package dataset

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// What was hashed can be sent, in pieces too; what the file became since
// can't, not even its first byte.
func TestOnlyWhatWasHashedIsSent(t *testing.T) {
	root := t.TempDir()
	long := strings.Repeat("0123456789", 20_000)
	write(t, root, map[string]string{"data/a.jpg": "one", "data/sub/b.bin": long, "data/c.txt": "three"})
	l, err := Scan(root, "data")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := l.Paths(), []string{"data/a.jpg", "data/c.txt", "data/sub/b.bin"}; !slices.Equal(got, want) {
		t.Errorf("paths %q", got)
	}
	r, err := l.Hash(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := l.Open(r)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	send := func(content string, offset, length int64) (string, error) {
		var b bytes.Buffer
		w := NewPackWriter(&b)
		err := errors.Join(c.Add(w, sha(content), offset, length), w.Close())
		return b.String(), err
	}
	if got, err := send("one", 0, 3); err != nil || !strings.Contains(got, "\none") {
		t.Fatalf("%q %v", got, err)
	}
	if got, err := send(long, 100_003, 7); err != nil || !strings.Contains(got, "\n3456789") {
		t.Fatalf("a piece: %q %v", got, err)
	}
	if _, err := send("elsewhere", 0, 1); err == nil {
		t.Error("a content the folder doesn't have")
	}

	file := func(name string) string { return filepath.Join(root, "data", name) }
	changed := func(what, content, path, never string) {
		t.Helper()
		got, err := send(content, 0, int64(len(content)))
		var c *ChangedError
		if !errors.As(err, &c) || c.Path != path || !strings.Contains(err.Error(), path+" keeps changing while Takt reads it") {
			t.Errorf("%s: %v", what, err)
		}
		if strings.Contains(got, never) {
			t.Errorf("%s: it was sent: %q", what, got)
		}
	}
	// The same size, and the time put back.
	info, _ := os.Stat(file("a.jpg"))
	time.Sleep(20 * time.Millisecond)
	write(t, root, map[string]string{"data/a.jpg": "ONE"})
	if stampOf(info).inode != 0 { // Windows can't tell this one
		_ = os.Chtimes(file("a.jpg"), info.ModTime(), info.ModTime())
	}
	changed("changed", "one", "data/a.jpg", "ONE")

	write(t, root, map[string]string{"secret": "three"})
	_ = os.Remove(file("c.txt"))
	changed("removed", "three", "data/c.txt", "\nthree")
	symlink(t, filepath.Join(root, "secret"), file("c.txt"))
	changed("a link in its place", "three", "data/c.txt", "\nthree")
}

// A file that changes while it is sent stops there.
func TestAFileThatChangesWhileItIsSent(t *testing.T) {
	root := t.TempDir()
	old := strings.Repeat("a", 1<<20)
	write(t, root, map[string]string{"data/a.bin": old})
	l, err := Scan(root, "data")
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.Hash(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := l.Open(r)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var got bytes.Buffer
	time.Sleep(20 * time.Millisecond)
	err = c.Add(NewPackWriter(writerFunc(func(p []byte) (int, error) {
		if got.Len() == 0 {
			f, err := os.OpenFile(filepath.Join(root, "data/a.bin"), os.O_WRONLY, 0)
			if err != nil {
				return 0, err
			}
			if _, err := f.WriteString(strings.Repeat("b", 1<<20)); err != nil {
				return 0, err
			}
			if err := f.Close(); err != nil {
				return 0, err
			}
		}
		return got.Write(p)
	})), sha(old), 0, 1<<20)
	var changed *ChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(got.String(), "bbbb") {
		t.Error("what it became was sent")
	}
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// seedable is a hashed folder with files in it, and a store on its disk.
func seedable(t *testing.T, files map[string]string, now func() time.Time) (dir string, s *Store, m Manifest, from *Contents) {
	t.Helper()
	dir = t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, "data", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l, err := Scan(dir, "data")
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.Hash(context.Background(), Options{now: now})
	if err != nil {
		t.Fatal(err)
	}
	if from, err = l.Open(r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(from.Close)
	s = Open(filepath.Join(dir, "store"))
	s.cloneOpen = func(src *os.File, dst string) error { // any disk can do this
		b, err := io.ReadAll(src)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, 0o600)
	}
	return dir, s, r.Manifest, from
}

func TestSeed(t *testing.T) {
	files := map[string]string{"a.jpg": "one", "b/c.jpg": "two", "b/again.jpg": "two", "empty": ""}
	ctx := context.Background()
	// A clone is as read-only as its source.
	for name, mode := range map[string]os.FileMode{"whole": 0o600, "read-only": 0o444} {
		t.Run(name, func(t *testing.T) {
			_, s, m, from := seedable(t, files, nil)
			clone := s.cloneOpen
			s.cloneOpen = func(src *os.File, dst string) error { return errors.Join(clone(src, dst), os.Chmod(dst, mode)) }
			if err := s.Seed(ctx, m, "data", from); err != nil {
				t.Fatal(err)
			}
			if want, err := s.Commit(m, "data"); err != nil || len(want) > 0 {
				t.Fatalf("%d missing, %v", len(want), err)
			}
			if sets := s.Sets(); len(sets) != 1 || !sets[0].Seeded || sets[0].Files != 4 || sets[0].Label != "data" {
				t.Errorf("sets %+v", sets)
			}
			if res, err := s.Verify(ctx, m); err != nil || res.Damaged > 0 {
				t.Errorf("verify: %+v %v", res, err)
			}
			if left := leftovers(t, s); len(left) > 0 {
				t.Errorf("left: %+v", left)
			}
		})
	}
	// A set that was sent takes room of its own.
	t.Run("sent", func(t *testing.T) {
		s := Open(t.TempDir())
		store(t, s, "data", files)
		if sets := s.Sets(); len(sets) != 1 || sets[0].Seeded {
			t.Errorf("sets %+v", sets)
		}
	})
	for name, tc := range map[string]struct {
		clone  func(src *os.File, dst string) error
		change bool
		err    any
	}{
		"no clones":          {clone: func(*os.File, string) error { return errors.ErrUnsupported }, err: ErrNoClone},
		"on another disk":    {clone: func(*os.File, string) error { return syscall.EXDEV }, err: ErrNoClone},
		"changed since":      {change: true, err: &ChangedError{}},
		"not what it hashed": {clone: func(_ *os.File, dst string) error { return os.WriteFile(dst, []byte("???"), 0o600) }, err: &ChangedError{}},
	} {
		t.Run(name, func(t *testing.T) {
			dir, s, m, from := seedable(t, files, nil)
			if tc.clone != nil {
				s.cloneOpen = tc.clone
			}
			if tc.change {
				if err := os.WriteFile(filepath.Join(dir, "data", "a.jpg"), []byte("ONE"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err := s.Seed(ctx, m, "data", from)
			var changed *ChangedError
			if want, ok := tc.err.(error); tc.err == ErrNoClone && !errors.Is(err, ErrNoClone) || tc.err != ErrNoClone && !errors.As(err, &changed) || !ok {
				t.Errorf("got %v, want %v", err, want)
			}
			if len(s.Sets()) > 0 || len(blobs(t, s)) > 0 {
				t.Errorf("there is %v, %v", s.Sets(), blobs(t, s))
			}
			if in, _ := os.ReadDir(filepath.Join(s.dir, "incoming")); len(in) > 0 {
				t.Errorf("left %v", in)
			}
		})
	}
	// Not even one whose hash is a while old is taken unread: its times may
	// not tell that a program changed it.
	t.Run("changed unseen", func(t *testing.T) {
		_, s, m, from := seedable(t, files, later)
		s.cloneOpen = func(_ *os.File, dst string) error { return os.WriteFile(dst, []byte("ONE"), 0o600) }
		var changed *ChangedError
		if err := s.Seed(ctx, m, "data", from); !errors.As(err, &changed) || !changed.Unseen {
			t.Errorf("got %v", err)
		}
		if len(blobs(t, s)) > 0 {
			t.Errorf("there is %v", blobs(t, s))
		}
	})
}

// The real thing, where the disk has it: a clone takes no room and is a file
// of its own.
func TestCloneOfAnOpenFile(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := os.WriteFile(src, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	before, _ := f.Stat()
	if err := cloneOpen(f, dst); err != nil {
		if runtime.GOOS == "darwin" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	if after, _ := f.Stat(); stampOf(after) != stampOf(before) {
		t.Error("a clone changes its source's times")
	}
	if err := os.WriteFile(src, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "one" {
		t.Errorf("the clone holds %q", b)
	}
}
