package dataset

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A program that has a file mapped into its memory changes it, and its times
// tell only later: this machine's own store doesn't take the new content for
// the old one.
func TestSeedOfAMappedFile(t *testing.T) {
	dir, s, m, from := seedable(t, map[string]string{"values.npy": "value one"}, later)
	s.cloneOpen = cloneOpen
	file := filepath.Join(dir, "data", "values.npy")
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	mapped, err := unix.Mmap(int(f.Fd()), 0, len("value one"), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Munmap(mapped) }()
	copy(mapped, "VALUE TWO")
	if b, _ := os.ReadFile(file); string(b) != "VALUE TWO" {
		t.Fatalf("the file holds %q", b)
	}
	var changed *ChangedError
	if err := s.Seed(context.Background(), m, "data", from); !errors.As(err, &changed) {
		t.Errorf("got %v", err)
	}
	if got := blobs(t, s); len(got) > 0 {
		t.Errorf("stored %q", got)
	}
}

// A file locked in the Finder can be taken in, and leaves nothing behind
// that nobody can remove.
func TestSeedOfALockedFile(t *testing.T) {
	dir, s, m, from := seedable(t, map[string]string{"a.jpg": "one"}, nil)
	s.cloneOpen = cloneOpen
	file := filepath.Join(dir, "data", "a.jpg")
	if err := unix.Chflags(file, unix.UF_IMMUTABLE); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Chflags(file, 0) })
	// Locking it moved its times.
	l, err := Scan(dir, "data")
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.Hash(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	from.Close()
	if from, err = l.Open(r); err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	if err := s.Seed(context.Background(), m, "data", from); err != nil {
		t.Fatal(err)
	}
	if want, err := s.Commit(m, "data"); err != nil || len(want) > 0 {
		t.Errorf("%d missing, %v", len(want), err)
	}
	if in, _ := os.ReadDir(filepath.Join(s.dir, "incoming")); len(in) > 0 {
		t.Errorf("left %v", in)
	}
	var st unix.Stat_t
	if err := unix.Stat(file, &st); err != nil || st.Flags&unix.UF_IMMUTABLE == 0 {
		t.Errorf("the file itself isn't locked any more: %v", err)
	}
}
