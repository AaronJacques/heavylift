package dataset

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
