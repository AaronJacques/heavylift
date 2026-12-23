package dataset

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// later is a clock on which files just written are old enough to trust.
func later() time.Time { return time.Now().Add(time.Minute) }

func hashFolder(t *testing.T, root, folder string, opt Options) Result {
	t.Helper()
	l, err := Scan(root, folder)
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.Hash(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestIndexRehashesOnlyWhatChanged(t *testing.T) {
	root, opt := t.TempDir(), Options{IndexDir: t.TempDir(), now: later}
	write(t, root, map[string]string{"d/a.jpg": "one", "d/b.jpg": "two", "d/c/d.jpg": "three"})
	first := hashFolder(t, root, "d", opt)
	if first.Hashed != 3 || first.HashedBytes != 11 {
		t.Fatalf("the first run read %d files, %d bytes", first.Hashed, first.HashedBytes)
	}
	if again := hashFolder(t, root, "d", opt); again.Hashed != 0 || again.Manifest.ID() != first.Manifest.ID() {
		t.Errorf("an unchanged folder: read %d files, the same set: %v", again.Hashed, again.Manifest.ID() == first.Manifest.ID())
	}

	// The same size, and its time put back: only ctime tells. Windows has
	// no such time, so there the change keeps its own.
	a := filepath.Join(root, "d", "a.jpg")
	st, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a, []byte("ONE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chtimes(a, st.ModTime(), st.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	changed := hashFolder(t, root, "d", opt)
	if changed.Hashed != 1 || changed.Manifest.ID() == first.Manifest.ID() {
		t.Errorf("one file changed: read %d, a new set: %v", changed.Hashed, changed.Manifest.ID() != first.Manifest.ID())
	}
	if want := check(t, root, "d").Manifest.ID(); changed.Manifest.ID() != want {
		t.Error("the index gives another set than reading every file")
	}

	verify := opt
	verify.ReadAll = true
	if all := hashFolder(t, root, "d", verify); all.Hashed != 3 {
		t.Errorf("asked to read all, it read %d files", all.Hashed)
	}

	// Another folder has its own index.
	write(t, root, map[string]string{"e/a.jpg": "one"})
	if other := hashFolder(t, root, "e", opt); other.Hashed != 1 {
		t.Errorf("another folder: read %d files", other.Hashed)
	}
	if again := hashFolder(t, root, "d", opt); again.Hashed != 0 {
		t.Errorf("another folder took this one's index: read %d", again.Hashed)
	}
}

// The index is a shortcut: one that is damaged is as good as none.
func TestDamagedIndexIsIgnored(t *testing.T) {
	root, opt := t.TempDir(), Options{IndexDir: t.TempDir(), now: later}
	write(t, root, map[string]string{"d/a.jpg": "one", "d/b.jpg": "two"})
	id := hashFolder(t, root, "d", opt).Manifest.ID()
	files, _ := filepath.Glob(filepath.Join(opt.IndexDir, "*"))
	if len(files) != 1 {
		t.Fatalf("index files %q", files)
	}
	good, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Replace(string(good), "7692c3ad", "7692c3ae", 1)
	if other == string(good) {
		t.Fatal("the hash isn't in the index")
	}
	for what, content := range map[string]string{"cut off": string(good[:len(good)/2]), "empty": "", "another hash": other, "junk": "\x00\x01junk\n"} {
		if err := os.WriteFile(files[0], []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if r := hashFolder(t, root, "d", opt); r.Hashed != 2 || r.Manifest.ID() != id {
			t.Errorf("%s: read %d files, the right set: %v", what, r.Hashed, r.Manifest.ID() == id)
		}
	}
	if r := hashFolder(t, root, "d", opt); r.Hashed != 0 {
		t.Errorf("it wasn't written anew: read %d files", r.Hashed)
	}
}

// A file written a moment ago may be written again within the same tick of
// the file system's clock, and look unchanged.
func TestIndexDistrustsFreshFiles(t *testing.T) {
	root, opt := t.TempDir(), Options{IndexDir: t.TempDir()}
	write(t, root, map[string]string{"d/a.jpg": "one"})
	hashFolder(t, root, "d", opt)
	if r := hashFolder(t, root, "d", opt); r.Hashed != 1 {
		t.Errorf("a file just written was taken from the index: read %d", r.Hashed)
	}
	opt.now = later
	hashFolder(t, root, "d", opt)
	if r := hashFolder(t, root, "d", opt); r.Hashed != 0 {
		t.Errorf("an older one was read again: %d", r.Hashed)
	}
}

func TestFileChangingWhileHashedIsReadAgain(t *testing.T) {
	root := t.TempDir()
	before, after := bytes.Repeat([]byte("a"), 3<<20), bytes.Repeat([]byte("b"), 3<<20)
	write(t, root, map[string]string{"d/big": string(before)})
	big := filepath.Join(root, "d", "big")
	var once sync.Once
	r := hashFolder(t, root, "d", Options{midRead: func(string) {
		once.Do(func() {
			if err := os.WriteFile(big, after, 0o644); err != nil {
				t.Error(err)
			}
		})
	}})
	want := t.TempDir()
	write(t, want, map[string]string{"d/big": string(after)})
	if r.Manifest.ID() != check(t, want, "d").Manifest.ID() {
		t.Error("the hash isn't of the file as it is now")
	}

	l, err := Scan(root, "d")
	if err != nil {
		t.Fatal(err)
	}
	n := byte(0)
	_, err = l.Hash(context.Background(), Options{midRead: func(string) {
		n++
		if err := os.WriteFile(big, bytes.Repeat([]byte{n}, 3<<20+int(n)), 0o644); err != nil {
			t.Error(err)
		}
	}})
	refused(t, "a file that never rests", err, "d/big keeps changing while Takt reads it: stop what writes it, then run again")
}

func TestHashRefusesAFileSwappedForALink(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"d/a.jpg": "one", "d/b.jpg": "two"})
	l, err := Scan(root, "d")
	if err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(root, "d", "a.jpg")
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	symlink(t, "b.jpg", a)
	_, err = l.Hash(context.Background(), Options{})
	refused(t, "a link where a file was", err, "d/a.jpg is no longer a file")
}

// The keys Google hands out go by any name: what is in a JSON file tells,
// before any of the folder is sent, and so before there is a data set.
func TestHashRefusesKeysInJSON(t *testing.T) {
	const secret = "hunter2-the-secret"
	key := `{"type": "service_account", "private_key": "-----BEGIN PRIVATE KEY-----\\n` + secret + `"}`
	pad := func(n int) string { return `{"notes": "` + strings.Repeat("x", n) + `", "key": ` }
	many := map[string]string{}
	for i := range 7 {
		many[fmt.Sprintf("d/%d/labels.json", i)] = key
	}
	for name, files := range map[string]map[string]string{
		"d/webapp-0123456789ab.json (1 in all)": {"d/webapp-0123456789ab.json": key},
		"d/sub/A.JSON (1 in all)":               {"d/sub/A.JSON": key},
		"d/late.json (1 in all)":                {"d/late.json": pad(3<<20) + key + "}"},
		// Its first letters end what is read at once, the rest starts the next.
		"d/seam.json (1 in all)":     {"d/seam.json": pad(1<<20-len(pad(0))-strings.Index(key, "PRIVATE")-3) + key + "}"},
		"d/4/labels.json (7 in all)": many,
	} {
		root, opt := t.TempDir(), Options{IndexDir: t.TempDir(), now: later}
		write(t, root, map[string]string{"d/a.jpg": "one", "d/labels.json": `{"private": "KEY"}`, "d/notes.txt": key})
		write(t, root, files)
		for _, again := range []string{"", ", asked again"} {
			l, err := Scan(root, "d")
			if err != nil {
				t.Fatal(err)
			}
			r, err := l.Hash(context.Background(), opt)
			refused(t, name+again, err, "d holds files that look like keys or passwords: ", name, "secrets:")
			if len(r.Manifest.Files) > 0 {
				t.Errorf("%s%s: there is a set to send", name, again)
			}
			if err != nil && (strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "d/5/")) {
				t.Errorf("%s%s: the message says too much: %v", name, again, err)
			}
		}
	}

	// One that becomes a key later is read again, as any change is.
	root, opt := t.TempDir(), Options{IndexDir: t.TempDir(), now: later}
	write(t, root, map[string]string{"d/a.jpg": "one", "d/labels.json": "{}"})
	hashFolder(t, root, "d", opt)
	write(t, root, map[string]string{"d/labels.json": key})
	l, err := Scan(root, "d")
	if err != nil {
		t.Fatal(err)
	}
	_, err = l.Hash(context.Background(), opt)
	refused(t, "a file that became a key", err, "d/labels.json")
}

func TestKeyFinderSeesOverSeams(t *testing.T) {
	text := "--BEGIN PRIVATE KEY--"
	for size := 1; size <= len(text); size++ {
		k := new(keyFinder)
		for at := 0; at < len(text); at += size {
			_, _ = k.Write([]byte(text[at:min(at+size, len(text))]))
		}
		if !k.found {
			t.Errorf("not found in pieces of %d", size)
		}
	}
	k := new(keyFinder)
	for _, p := range []string{"PRIVATE ", "", "KE", "KEY", "PRIVATE", "KEY"} {
		_, _ = k.Write([]byte(p))
	}
	if k.found {
		t.Error("found where there is none")
	}
}
