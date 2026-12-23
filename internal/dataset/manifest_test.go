package dataset

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// check scans and hashes a folder of root, without an index.
func check(t *testing.T, root, folder string) Result {
	t.Helper()
	l, err := Scan(root, folder)
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.Hash(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A data set is named by what is in it: same files, same name, whatever
// else differs.
func TestManifestIsCanonical(t *testing.T) {
	files := map[string]string{"d/a.jpg": "one", "d/a-b.jpg": "two", "d/a/c.jpg": "three", "d/empty.txt": ""}
	root := t.TempDir()
	write(t, root, files)
	first := check(t, root, "d").Manifest
	if want := "takt-data 1\n" +
		"3fc4ccfe745870e2c0d99f71f30ff0656c8dedd41cc1d7d3d376b0dbe685e2f3 3 a-b.jpg\n" +
		"7692c3ad3540bb803c020b3aee66cd8887123234ea0c6e7143c0add73ff431ed 3 a.jpg\n" +
		"8b5b9db0c13db24256c829aa364aa90c6d2eba318b9232a4ab9313b954d3555f 5 a/c.jpg\n" +
		"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855 0 empty.txt\n"; string(first.Encode()) != want {
		t.Fatalf("manifest:\n%s", first.Encode())
	}
	if first.Bytes() != 11 || len(first.ID()) != 64 {
		t.Errorf("%d bytes, id %q", first.Bytes(), first.ID())
	}

	other := t.TempDir()
	write(t, other, map[string]string{"x/y/empty.txt": "", "x/y/a/c.jpg": "three", "x/y/a-b.jpg": "two", "x/y/a.jpg": "one"})
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(other, "x/y/a.jpg"), old, old)
	if got := check(t, other, "x/y").Manifest.ID(); got != first.ID() {
		t.Error("the same files in another folder, with other times, are another data set")
	}
	shuffled := slices.Clone(first.Files)
	slices.Reverse(shuffled)
	if m, err := NewManifest(shuffled); err != nil || m.ID() != first.ID() {
		t.Errorf("the order of the files matters: %v", err)
	}

	for what, change := range map[string]func(dir string) error{
		"renamed": func(d string) error { return os.Rename(filepath.Join(d, "a.jpg"), filepath.Join(d, "b.jpg")) },
		"deleted": func(d string) error { return os.Remove(filepath.Join(d, "a.jpg")) },
		"changed": func(d string) error { return os.WriteFile(filepath.Join(d, "a.jpg"), []byte("ONE"), 0o644) },
	} {
		root := t.TempDir()
		write(t, root, files)
		if err := change(filepath.Join(root, "d")); err != nil {
			t.Fatal(err)
		}
		if check(t, root, "d").Manifest.ID() == first.ID() {
			t.Errorf("%s: still the same data set", what)
		}
	}

	again, err := ParseManifest(bytes.NewReader(first.Encode()))
	if err != nil || again.ID() != first.ID() || !slices.Equal(again.Files, first.Files) {
		t.Errorf("read back: %v", err)
	}
}

// A worker reads manifests others wrote: it takes only one that names
// files inside the folder, in the one form a data set has.
func TestParseManifestRefusesWhatIsNotCanonical(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	good := "takt-data 1\n" + a + " 3 a\n" + b + " 4 b/c:d e\n" + emptySHA + " 0 z\n"
	if _, err := ParseManifest(strings.NewReader(good)); err != nil {
		t.Fatal(err)
	}
	for what, text := range map[string]string{
		"nothing":               "",
		"no files":              "takt-data 1\n",
		"another version":       strings.Replace(good, "data 1", "data 2", 1),
		"cut off":               good[:len(good)-1],
		"unsorted":              "takt-data 1\n" + a + " 3 b\n" + a + " 3 a\n",
		"twice":                 "takt-data 1\n" + a + " 3 a\n" + a + " 3 a\n",
		"up":                    "takt-data 1\n" + a + " 3 ../a\n",
		"up inside":             "takt-data 1\n" + a + " 3 a/../../b\n",
		"absolute":              "takt-data 1\n" + a + " 3 /etc/passwd\n",
		"dot":                   "takt-data 1\n" + a + " 3 ./a\n",
		"backslash":             "takt-data 1\n" + a + " 3 a\\b\n",
		"control character":     "takt-data 1\n" + a + " 3 a\rb\n",
		"not UTF-8":             "takt-data 1\n" + a + " 3 a\xff\n",
		"git's":                 "takt-data 1\n" + a + " 3 x/.Git/config\n",
		"file and folder":       "takt-data 1\n" + a + " 3 a\n" + a + " 3 a-\n" + a + " 3 a/b/c\n",
		"short hash":            "takt-data 1\nabc 3 a\n",
		"capital hash":          "takt-data 1\n" + strings.ToUpper(a) + " 3 a\n",
		"negative":              "takt-data 1\n" + a + " -3 a\n",
		"leading zero":          "takt-data 1\n" + a + " 03 a\n",
		"too large":             "takt-data 1\n" + a + " 9223372036854775807 a\n" + b + " 9223372036854775807 b\n",
		"two sizes":             "takt-data 1\n" + a + " 3 a\n" + a + " 4 b\n",
		"empty with a hash":     "takt-data 1\n" + a + " 0 a\n",
		"full with empty's":     "takt-data 1\n" + emptySHA + " 3 a\n",
		"no path":               "takt-data 1\n" + a + " 3 \n",
		"no path and no spaces": "takt-data 1\n" + a + "\n",
	} {
		if _, err := ParseManifest(strings.NewReader(text)); err == nil {
			t.Errorf("%s: taken", what)
		}
	}
	defer func(n int) { maxManifest = n }(maxManifest)
	maxManifest = len(good) - 1
	if _, err := ParseManifest(strings.NewReader(good)); err == nil {
		t.Error("a manifest over the limit was taken")
	}
}

func TestWindowsNames(t *testing.T) {
	manifest := func(names ...string) Manifest {
		var files []File
		for _, n := range names {
			files = append(files, File{Path: n, SHA256: emptySHA})
		}
		m, err := NewManifest(files) // what a container job sends
		if err != nil {
			t.Fatalf("%q can't reach a container: %v", names, err)
		}
		return m
	}
	for name, names := range map[string][]string{
		"CON.txt": {"CON.txt"}, "x/nul": {"x/nul"}, "aux/a": {"aux/a"}, "com1.tar.gz": {"com1.tar.gz"}, "LPT9": {"LPT9"},
		"a.": {"a."}, "b ": {"b "}, "dir./a": {"dir./a"}, "a:b": {"a:b"}, "a?": {"a?"}, "<a>": {"<a>"}, "a|b": {"a|b"}, `a"`: {`a"`}, "a*": {"a*"},
		"a.jpg": {"A.jpg", "a.jpg"}, "d/2": {"D/1", "d/2"}, "ü": {"Ü", "ü"},
	} {
		refused(t, name, manifest(names...).CheckWindowsNames("data/images"), "data/images/"+name, "Windows")
	}
	if err := manifest("CONSOLE.txt", "com10", "com", "a.b", "x/a.jpg", "y/a.jpg", ".hidden", "null").CheckWindowsNames("d"); err != nil {
		t.Errorf("refused names Windows takes: %v", err)
	}
}
