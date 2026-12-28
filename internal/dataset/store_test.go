package dataset

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/filelock"
)

func sha(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// set is the data set of files, content by path.
func set(t *testing.T, files map[string]string) Manifest {
	t.Helper()
	var list []File
	for p, content := range files {
		list = append(list, File{Path: p, Size: int64(len(content)), SHA256: sha(content)})
	}
	m, err := NewManifest(list)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// pack holds each content whole.
func pack(t *testing.T, contents ...string) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	w := NewPackWriter(&b)
	for _, c := range contents {
		if err := w.Add(sha(c), int64(len(c)), 0, int64(len(c)), strings.NewReader(c)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &b
}

// store takes files as a client sends them: what is missing, then commit.
func store(t *testing.T, s *Store, label string, files map[string]string) string {
	t.Helper()
	m := set(t, files)
	want, err := s.Missing(m)
	if err != nil {
		t.Fatal(err)
	}
	byHash := map[string]string{}
	for _, c := range files {
		byHash[sha(c)] = c
	}
	var contents []string
	for _, w := range want {
		contents = append(contents, byHash[w.SHA256])
	}
	if _, err := s.Put(pack(t, contents...)); err != nil {
		t.Fatal(err)
	}
	if want, err = s.Commit(m, label); err != nil || len(want) > 0 {
		t.Fatalf("commit wants %v: %v", want, err)
	}
	return m.ID()
}

func use(t *testing.T, s *Store, id string) *InUse {
	t.Helper()
	u, err := s.Use(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(u.Release)
	return u
}

// contents reads a folder, by slash-separated path.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func same(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || v != w {
			return false
		}
	}
	return true
}

func blobs(t *testing.T, s *Store) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(filepath.Join(s.dir, "blobs"), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, d.Name())
		}
		return nil
	})
	slices.Sort(out)
	return out
}

// overwrite changes a stored file in place, as something outside Takt
// would, keeping its size.
func overwrite(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(path, 0o644)
	for i := range b {
		b[i] = '!'
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

var photos = map[string]string{"a.jpg": "one", "b/c.jpg": "two", "b/copy.jpg": "one", "b/empty.txt": ""}

func TestStoreKeepsASet(t *testing.T) {
	s := Open(t.TempDir())
	m := set(t, photos)
	want, err := s.Missing(m)
	if err != nil {
		t.Fatal(err)
	}
	// A content twice in the set travels once, an empty file never.
	if !slices.Equal(want, []Wanted{{sha("one"), 3, 0}, {sha("two"), 3, 0}}) {
		t.Fatalf("missing %v", want)
	}
	res, err := s.Put(pack(t, "one", "two"))
	if err != nil || !reflect.DeepEqual(res, PutResult{Files: 2, Bytes: 6}) {
		t.Fatalf("put %+v: %v", res, err)
	}
	if res, err = s.Put(pack(t, "one", "two")); err != nil || !reflect.DeepEqual(res, PutResult{}) {
		t.Fatalf("the same again: %+v, %v", res, err)
	}
	if want, err = s.Commit(m, "data/images"); err != nil || len(want) > 0 {
		t.Fatalf("commit wants %v: %v", want, err)
	}
	sets := s.Sets()
	if len(sets) != 1 || sets[0].ID != m.ID() || sets[0].Label != "data/images" || sets[0].Files != 4 || sets[0].Bytes != 9 || time.Since(sets[0].LastUsed) > time.Minute {
		t.Fatalf("sets %+v", sets)
	}

	tree, err := use(t, s, m.ID()).Tree()
	if err != nil {
		t.Fatal(err)
	}
	if got := contents(t, tree); !same(got, photos) {
		t.Errorf("the tree holds %q", got)
	}
	info, err := os.Stat(filepath.Join(tree, "b", "c.jpg"))
	if err != nil || info.Mode().Perm()&0o222 != 0 || !info.ModTime().Equal(fileTime) {
		t.Errorf("a file in the tree: %v %v, %v", info.Mode(), info.ModTime(), err)
	}
	if _, err := s.Use(sha("another")); !errors.Is(err, ErrNoSet) {
		t.Errorf("a set it doesn't have: %v", err)
	}
	if _, err := s.Use("../../x"); !errors.Is(err, ErrNoSet) {
		t.Errorf("an ID that is a path: %v", err)
	}
}

func TestPutRefusesWrongContent(t *testing.T) {
	head := func(line string) string { return packHeader + line + "\n" }
	good := pack(t, "one").String()
	for what, text := range map[string]string{
		"wrong hash":      strings.Replace(good, "\none", "\nOne", 1),
		"too long":        strings.Replace(good, " 3 0 3\none", " 4 0 4\nonee", 1),
		"too short":       strings.Replace(good, " 3 0 3\none", " 2 0 2\non", 1),
		"cut off":         good[:len(good)-len("end\n")-1],
		"no end":          strings.TrimSuffix(good, "end\n"),
		"more after it":   good + "x",
		"a path":          head("../../../../x 3 0 3") + "oneend\n",
		"a path as long":  head(strings.Repeat("../", 21)+"x 3 0 3") + "oneend\n",
		"empty":           head(emptySHA+" 0 0 0") + "end\n",
		"past its size":   head(sha("one")+" 3 1 3") + "oneend\n",
		"negative":        head(sha("one")+" 3 -1 3") + "oneend\n",
		"too large":       head(sha("one")+" 99999999999 0 99999999999") + "oneend\n",
		"a gap":           head(sha("one")+" 3 1 2") + "neend\n",
		"another version": strings.Replace(good, "pack 1", "pack 2", 1),
		"nothing":         "",
	} {
		s := Open(t.TempDir())
		if _, err := s.Put(strings.NewReader(text)); err == nil {
			t.Errorf("%s: taken", what)
		}
		// The entry before what is wrong with the pack may stay.
		if got := blobs(t, s); len(got) > 0 && what != "no end" && what != "more after it" {
			t.Errorf("%s: stored %q", what, got)
		}
		for _, name := range blobs(t, s) {
			if name != sha("one") {
				t.Errorf("%s: stored %q", what, name)
			}
		}
	}
	// What a set names can only be a file inside its folder.
	if _, err := ParseManifest(strings.NewReader(manifestHeader + sha("one") + " 3 ../one\n")); err == nil {
		t.Error("a path out of the folder was taken")
	}

	defer func(n int64) { MaxPackBytes = n }(MaxPackBytes)
	MaxPackBytes = 5
	if _, err := Open(t.TempDir()).Put(pack(t, "one", "two")); err == nil {
		t.Error("a pack over the limit was taken")
	}
}

func TestPutResumesALargeFile(t *testing.T) {
	big := strings.Repeat("0123456789abcdef", 6<<20/16) // over largeFile
	m := set(t, map[string]string{"big.bin": big})
	size := int64(len(big))
	piece := func(offset, length int64) *bytes.Buffer {
		var b bytes.Buffer
		w := NewPackWriter(&b)
		if err := w.Add(sha(big), size, offset, length, strings.NewReader(big[offset:offset+length])); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return &b
	}
	have := func(s *Store) int64 {
		t.Helper()
		want, err := s.Missing(m)
		if err != nil || len(want) != 1 {
			t.Fatalf("missing %v: %v", want, err)
		}
		return want[0].Have
	}
	s := Open(t.TempDir())
	// The connection breaks in the middle of the file.
	cut := piece(0, size).Bytes()[:4<<20]
	if _, err := s.Put(bytes.NewReader(cut)); err == nil {
		t.Fatal("half a file was taken as whole")
	}
	at := have(s)
	if at < 4<<20-1000 || at >= size {
		t.Fatalf("it has %d bytes of the file", at)
	}
	if _, err := s.Put(piece(at+1, 100)); err == nil {
		t.Error("a piece after a gap was taken")
	}
	// An overlap is skipped, and only the rest is counted.
	res, err := s.Put(piece(at-10, 110))
	if err != nil || !reflect.DeepEqual(res, PutResult{Bytes: 100}) {
		t.Errorf("an overlapping piece: %+v, %v", res, err)
	}
	if got := have(s); got != at+100 {
		t.Fatalf("then it has %d bytes, want %d", got, at+100)
	}
	res, err = s.Put(piece(at+100, size-at-100))
	if err != nil || !reflect.DeepEqual(res, PutResult{Files: 1, Bytes: size - at - 100}) {
		t.Fatalf("the rest: %+v, %v", res, err)
	}
	if want, err := s.Commit(m, "d"); err != nil || len(want) > 0 {
		t.Fatalf("commit wants %v: %v", want, err)
	}
	if left, _ := os.ReadDir(filepath.Join(s.dir, "incoming")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}

	// All of it came, but the worker stopped before storing it: a last
	// byte is asked for, so that it is.
	s = Open(t.TempDir())
	if _, err := s.Put(bytes.NewReader(cut)); err == nil {
		t.Fatal("half a file was taken as whole")
	}
	part := filepath.Join(s.dir, "incoming", sha(big)+".part")
	if err := os.WriteFile(part, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := have(s); got != size-1 {
		t.Fatalf("a whole part: it says it has %d of %d bytes", got, size)
	}
	if res, err := s.Put(piece(size-1, 1)); err != nil || res.Files != 1 {
		t.Errorf("the last byte again: %+v, %v", res, err)
	}

	// A part damaged on the disk is found once whole, and starts over.
	s = Open(t.TempDir())
	if _, err := s.Put(bytes.NewReader(cut)); err == nil {
		t.Fatal("half a file was taken as whole")
	}
	at = have(s)
	overwrite(t, filepath.Join(s.dir, "incoming", sha(big)+".part"))
	if _, err := s.Put(piece(at, size-at)); err == nil {
		t.Error("a file with a damaged part was stored")
	}
	if got := have(s); got != 0 {
		t.Errorf("the damaged part is still there: %d bytes", got)
	}
}

// Two computers may send the same file at once: neither waits for the
// other with its request's body unread.
func TestPutNeverWaits(t *testing.T) {
	s := Open(t.TempDir())
	big := strings.Repeat("x", largeFile+1)
	unlock, err := filelock.Lock(filepath.Join(s.dir, "incoming", sha(big)+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Put(pack(t, big, "one"))
	unlock()
	if err != nil || !reflect.DeepEqual(res, PutResult{Files: 1, Bytes: 3, Busy: []string{sha(big)}}) {
		t.Errorf("while another sends it: %+v, %v", res, err)
	}

	var wg sync.WaitGroup
	files := map[string]string{"big": big, "a": "one", "b": "two", "c": "three"}
	for range 4 {
		p := pack(t, big, "one", "two", "three")
		wg.Go(func() {
			if _, err := s.Put(p); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	store(t, s, "d", files)
}

func TestCommitNeedsEveryFile(t *testing.T) {
	s := Open(t.TempDir())
	m := set(t, photos)
	if _, err := s.Put(pack(t, "one")); err != nil {
		t.Fatal(err)
	}
	want, err := s.Commit(m, "d")
	if err != nil || !slices.Equal(want, []Wanted{{sha("two"), 3, 0}}) {
		t.Fatalf("commit wants %v: %v", want, err)
	}
	if len(s.Sets()) != 0 {
		t.Error("a set with a gap was entered")
	}
	if _, err := s.Use(m.ID()); !errors.Is(err, ErrNoSet) {
		t.Errorf("a set with a gap can be used: %v", err)
	}
	// A file changed since it was stored is a gap too.
	if _, err := s.Put(pack(t, "two")); err != nil {
		t.Fatal(err)
	}
	overwrite(t, s.blob(sha("one")))
	want, err = s.Commit(m, "d")
	if err != nil || !slices.Equal(want, []Wanted{{sha("one"), 3, 0}}) || len(s.Sets()) != 0 {
		t.Fatalf("with a changed file, commit wants %v: %v", want, err)
	}
	store(t, s, "d", photos)
}

func TestRenameAndDeleteSendNothing(t *testing.T) {
	s := Open(t.TempDir())
	store(t, s, "d", photos)
	next := map[string]string{"renamed.jpg": "one", "b/c.jpg": "two"}
	want, err := s.Missing(set(t, next))
	if err != nil || len(want) != 0 {
		t.Fatalf("missing %v: %v", want, err)
	}
	tree, err := use(t, s, store(t, s, "d", next)).Tree()
	if err != nil {
		t.Fatal(err)
	}
	if got := contents(t, tree); !same(got, next) {
		t.Errorf("the new set's tree holds %q", got)
	}
}

func TestTreeSurvivesLinkLimit(t *testing.T) {
	s := Open(t.TempDir())
	limit := errors.New("too many links")
	s.clone = func(string, string) error { return limit }
	s.link = func(string, string) error { return limit }
	tree, err := use(t, s, store(t, s, "d", photos)).Tree()
	if err != nil {
		t.Fatal(err)
	}
	if got := contents(t, tree); !same(got, photos) {
		t.Errorf("the tree holds %q", got)
	}
	info, err := os.Stat(filepath.Join(tree, "a.jpg"))
	if err != nil || info.Mode().Perm()&0o222 != 0 || !info.ModTime().Equal(fileTime) {
		t.Errorf("a copied file: %v %v, %v", info.Mode(), info.ModTime(), err)
	}
}

// A set from Linux can hold a.jpg beside A.jpg. Where a disk takes them for
// one name, a job must not get one's content under the other's name.
func TestNamesThisDiskCannotTellApart(t *testing.T) {
	probe := t.TempDir()
	write(t, probe, map[string]string{"a": "x"})
	_, err := os.Stat(filepath.Join(probe, "A"))
	folds := err == nil
	t.Run("files", func(t *testing.T) {
		cannotTellApart(t, folds, map[string]string{"a.jpg": "one", "A.jpg": "two"}, ".jpg can't")
	})
	t.Run("folders", func(t *testing.T) {
		cannotTellApart(t, folds, map[string]string{"Dir/a": "one", "dir/b": "two"}, "dir can't be made here")
	})
	t.Run("folders in folders", func(t *testing.T) {
		cannotTellApart(t, folds, map[string]string{"x/Dir/y/a": "one", "x/dir/z/b": "two"}, "x/dir can't be made here")
	})
}

func cannotTellApart(t *testing.T, folds bool, files map[string]string, says string) {
	if runtime.GOOS == "windows" {
		says = "can't exist on Windows" // asked before a file is made (CheckWindowsNames)
	}
	s := Open(t.TempDir())
	u := use(t, s, store(t, s, "d", files))
	tree, treeErr := u.Tree()
	dst := filepath.Join(t.TempDir(), "copy")
	_, copyErr := u.Copy(context.Background(), dst)
	if !folds {
		if treeErr != nil || copyErr != nil || !same(contents(t, tree), files) || !same(contents(t, dst), files) {
			t.Errorf("a disk that tells them apart: %v, %v", treeErr, copyErr)
		}
		return
	}
	refused(t, "a tree", treeErr, says)
	refused(t, "a copy", copyErr, says)
	if _, err := os.Stat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Error("half a copy was left")
	}
}

func TestChangedStoreIsNoticed(t *testing.T) {
	damaged := func(t *testing.T, s *Store, id string, err error) {
		t.Helper()
		var d *DamagedError
		if !errors.As(err, &d) || d.Files != 2 { // "one" is in the set twice
			t.Fatalf("a changed file went unnoticed: %v", err)
		}
		if len(s.Sets()) != 0 {
			t.Error("the set is still there")
		}
		if got := blobs(t, s); !slices.Equal(got, []string{sha("two")}) {
			t.Errorf("stored %q", got)
		}
		// Sent again, it is whole again.
		store(t, s, "d", photos)
		tree, err := use(t, s, id).Tree()
		if err != nil {
			t.Fatal(err)
		}
		if got := contents(t, tree); !same(got, photos) {
			t.Errorf("sent again, the tree holds %q", got)
		}
	}
	t.Run("before a tree is made", func(t *testing.T) {
		s := Open(t.TempDir())
		id := store(t, s, "d", photos)
		overwrite(t, s.blob(sha("one")))
		_, err := use(t, s, id).Tree()
		damaged(t, s, id, err)
	})
	t.Run("before a copy is made", func(t *testing.T) {
		s := Open(t.TempDir())
		id := store(t, s, "d", photos)
		overwrite(t, s.blob(sha("one")))
		dst := filepath.Join(t.TempDir(), "copy")
		_, err := use(t, s, id).Copy(context.Background(), dst)
		damaged(t, s, id, err)
	})
	t.Run("linked into a tree", func(t *testing.T) {
		s := Open(t.TempDir())
		s.clone = func(string, string) error { return errors.New("no clones") }
		id := store(t, s, "d", photos)
		tree, err := use(t, s, id).Tree()
		if err != nil {
			t.Fatal(err)
		}
		overwrite(t, filepath.Join(tree, "a.jpg"))
		_, err = use(t, s, id).Tree()
		damaged(t, s, id, err)
	})
	t.Run("only in the tree", func(t *testing.T) {
		s := Open(t.TempDir())
		s.clone = func(string, string) error { return errors.New("no clones") }
		s.link = s.clone
		id := store(t, s, "d", photos)
		tree, err := use(t, s, id).Tree()
		if err != nil {
			t.Fatal(err)
		}
		overwrite(t, filepath.Join(tree, "a.jpg"))
		if err := os.Remove(filepath.Join(tree, "b", "c.jpg")); err != nil {
			t.Fatal(err)
		}
		write(t, tree, map[string]string{"b/new.jpg": "x", "new/x.jpg": "x"})
		again, err := use(t, s, id).Tree()
		if err != nil || again != tree {
			t.Fatalf("%q: %v", again, err)
		}
		if got := contents(t, tree); !same(got, photos) {
			t.Errorf("the tree wasn't mended: %q", got)
		}
	})
	t.Run("only its time", func(t *testing.T) {
		s := Open(t.TempDir())
		id := store(t, s, "d", photos)
		now := time.Now()
		_ = os.Chmod(s.blob(sha("one")), 0o644) // Windows sets no time on a read-only file
		if err := os.Chtimes(s.blob(sha("one")), now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := use(t, s, id).Tree(); err != nil {
			t.Errorf("a file with the right content was refused: %v", err)
		}
		if info, err := os.Stat(s.blob(sha("one"))); err != nil || !info.ModTime().Equal(fileTime) {
			t.Error("its time wasn't put right: it would be read before every job")
		}
	})
}

// A native job may write to its folder: that must never reach the store.
func TestCopyIsTheJobsOwn(t *testing.T) {
	for name, clones := range map[string]bool{"cloned where it can be": true, "copied": false} {
		t.Run(name, func(t *testing.T) {
			s := Open(t.TempDir())
			if !clones {
				s.clone = func(string, string) error { return errors.New("no clones") }
			}
			id := store(t, s, "d", photos)
			dst := filepath.Join(t.TempDir(), "data", "images")
			verified, err := use(t, s, id).Copy(context.Background(), dst)
			if err != nil {
				t.Fatal(err)
			}
			if !clones && !verified {
				t.Error("a copy reads every byte, and doesn't say so")
			}
			if got := contents(t, dst); !same(got, photos) {
				t.Fatalf("the copy holds %q", got)
			}
			if err := os.WriteFile(filepath.Join(dst, "a.jpg"), []byte("mine"), 0o644); err != nil {
				t.Errorf("the job can't write to its copy: %v", err)
			}
			if err := os.RemoveAll(filepath.Join(dst, "b")); err != nil {
				t.Error(err)
			}
			next := filepath.Join(t.TempDir(), "next")
			if _, err := use(t, s, id).Copy(context.Background(), next); err != nil {
				t.Fatal(err)
			}
			if got := contents(t, next); !same(got, photos) {
				t.Errorf("the next job sees %q", got)
			}
			if _, err := use(t, s, id).Copy(context.Background(), next); err == nil {
				t.Error("it copied over a folder that holds files")
			}
			if got := contents(t, next); !same(got, photos) {
				t.Errorf("a refused copy touched the folder: %q", got)
			}
		})
	}
}

// Verify reads everything: it finds a change that left size and time alone.
func TestVerifyReadsTheStore(t *testing.T) {
	s := Open(t.TempDir())
	id := store(t, s, "d", photos)
	m := set(t, photos)
	if res, err := s.Verify(context.Background(), m); err != nil || res != (VerifyResult{Files: 4, Bytes: 9}) {
		t.Fatalf("a sound set: %+v, %v", res, err)
	}
	overwrite(t, s.blob(sha("two")))
	_ = os.Chtimes(s.blob(sha("two")), fileTime, fileTime)
	if _, err := use(t, s, id).Tree(); err != nil {
		t.Fatalf("only reading tells, but it was noticed: %v", err)
	}
	res, err := s.Verify(context.Background(), m)
	if err != nil || res != (VerifyResult{Files: 4, Bytes: 9, Damaged: 1}) {
		t.Fatalf("a changed set: %+v, %v", res, err)
	}
	if len(s.Sets()) != 0 || !slices.Equal(blobs(t, s), []string{sha("one")}) {
		t.Errorf("left: sets %v, files %q", s.Sets(), blobs(t, s))
	}
	store(t, s, "d", photos)
	tree, err := use(t, s, id).Tree()
	if err != nil {
		t.Fatal(err)
	}
	if res, err := s.Verify(context.Background(), m); err != nil || res.Damaged != 0 {
		t.Errorf("sent again: %+v, %v", res, err)
	}
	if got := contents(t, tree); !same(got, photos) {
		t.Errorf("sent again, the tree holds %q", got)
	}
}

func TestRemoveKeepsWhatOthersUse(t *testing.T) {
	s := Open(t.TempDir())
	first := store(t, s, "d", map[string]string{"a": "one", "b": "two", "c": "three"})
	second := store(t, s, "d", map[string]string{"a": "one", "b": "TWO"})
	later := time.Now().Add(time.Hour)

	u, err := s.Use(first)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Tree(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Remove(first, later, nil); !errors.Is(err, ErrInUse) {
		t.Fatalf("a set a job uses: %v", err)
	}
	u.Release()
	if _, err := s.Remove(first, time.Now().Add(-time.Hour), nil); !errors.Is(err, ErrInUse) {
		t.Errorf("a set used since: %v", err)
	}
	keep := map[string]bool{sha("three"): true}
	freed, err := s.Remove(first, later, keep)
	if err != nil || freed != 3 {
		t.Errorf("freed %d: %v", freed, err)
	}
	want := []string{sha("one"), sha("TWO"), sha("three")}
	slices.Sort(want)
	if got := blobs(t, s); !slices.Equal(got, want) {
		t.Errorf("stored %q, want %q", got, want)
	}
	if sets := s.Sets(); len(sets) != 1 || sets[0].ID != second {
		t.Errorf("sets %+v", sets)
	}
	for _, dir := range []string{"sets", "trees", "used"} {
		entries, _ := os.ReadDir(filepath.Join(s.dir, dir))
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), first) {
				t.Errorf("%s/%s is left", dir, e.Name())
			}
		}
	}
	if tree, err := use(t, s, second).Tree(); err != nil || !same(contents(t, tree), map[string]string{"a": "one", "b": "TWO"}) {
		t.Errorf("the other set: %v", err)
	}
}

func leftovers(t *testing.T, s *Store) []Leftover {
	t.Helper()
	left, err := s.Leftovers(nil)
	if err != nil {
		t.Fatal(err)
	}
	return left
}

func TestLeftoversAreWhatNoSetNames(t *testing.T) {
	s := Open(t.TempDir())
	id := store(t, s, "d", map[string]string{"a": "one"})
	big := strings.Repeat("x", largeFile+1)
	p := pack(t, "orphan", big).Bytes()
	if _, err := s.Put(bytes.NewReader(p[:len(p)-1000])); err == nil {
		t.Fatal("a pack cut off was taken")
	}
	write(t, s.dir, map[string]string{"trees/" + sha("gone") + "/a": "x"})
	var orphans, parts int
	left := leftovers(t, s)
	for _, l := range left {
		if l.Part {
			parts++
		} else {
			orphans++
		}
		if time.Since(l.Changed) > time.Minute {
			t.Errorf("%s: changed %v", l.path, l.Changed)
		}
	}
	if orphans != 2 || parts != 1 {
		t.Fatalf("%d files and trees no set names, %d parts: %+v", orphans, parts, left)
	}
	// A set that names one meanwhile keeps it.
	store(t, s, "d", map[string]string{"b": "orphan"})
	if _, err := s.RemoveLeftovers(left, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	want := []string{sha("one"), sha("orphan")}
	slices.Sort(want)
	if got := blobs(t, s); !slices.Equal(got, want) {
		t.Errorf("stored %q", got)
	}
	if left := leftovers(t, s); len(left) != 0 {
		t.Errorf("still left: %+v", left)
	}
	if _, err := use(t, s, id).Tree(); err != nil {
		t.Error(err)
	}
}

func TestPins(t *testing.T) {
	s := Open(filepath.Join(t.TempDir(), "data"))
	now := time.Now()
	s.now = func() time.Time { return now }
	if err := s.SetPins("one", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.dir); !errors.Is(err, fs.ErrNotExist) {
		t.Error("no pins made a folder on a machine without data")
	}
	for owner, ids := range map[string][]string{"one": {"a", "b"}, "two": {"c"}} {
		if err := s.SetPins(owner, ids); err != nil {
			t.Fatal(err)
		}
	}
	pinned := func() string {
		var ids []string
		all, err := s.Pins()
		if err != nil {
			t.Fatal(err)
		}
		for id := range all {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		return strings.Join(ids, " ")
	}
	if got := pinned(); got != "a b c" {
		t.Errorf("pinned %q", got)
	}
	_ = s.SetPins("one", []string{"b"})
	if got := pinned(); got != "b c" {
		t.Errorf("a new list: pinned %q", got)
	}
	now = now.Add(6 * 24 * time.Hour)
	_ = s.SetPins("one", []string{"b"}) // still said
	now = now.Add(2 * 24 * time.Hour)
	if got := pinned(); got != "b" {
		t.Errorf("a coordinator not heard from for a week: pinned %q", got)
	}
	_ = s.SetPins("one", nil)
	if got := pinned(); got != "" {
		t.Errorf("nothing waits any more: pinned %q", got)
	}
}

func TestPackWriterRefusesShortContent(t *testing.T) {
	w := NewPackWriter(io.Discard)
	if err := w.Add(sha("one"), 3, 0, 3, strings.NewReader("on")); err == nil {
		t.Error("a file shorter than it says went into a pack")
	}
}

// spoil changes a stored file so that only reading it tells: its size and
// time stay.
func spoil(t *testing.T, path string) {
	t.Helper()
	overwrite(t, path)
	if err := os.Chtimes(path, fileTime, fileTime); err != nil {
		t.Fatal(err)
	}
}

// Files get into trees and copies as links, clones or copies, whatever the
// disk these tests run on does.
var placing = map[string]func(*Store){
	"links": func(s *Store) {
		s.clone = func(string, string) error { return errors.ErrUnsupported }
	},
	"clones": func(s *Store) { // files of their own, that nobody read
		s.clone = func(src, dst string) error {
			b, err := os.ReadFile(src)
			if err == nil {
				err = os.WriteFile(dst, b, 0o644)
			}
			if err == nil {
				err = finish(dst, 0o444)
			}
			return err
		}
		s.link = s.clone
	},
	"copies": func(s *Store) {
		s.clone = func(string, string) error { return errors.ErrUnsupported }
		s.link = s.clone
	},
}

func treeOf(t *testing.T, s *Store, id string) string {
	t.Helper()
	tree, err := use(t, s, id).Tree()
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func wantFiles(t *testing.T, what, dir string, want map[string]string) {
	t.Helper()
	if got := contents(t, dir); !same(got, want) {
		t.Errorf("%s holds %q, want %q", what, got, want)
	}
}

func verifyFinds(t *testing.T, s *Store, files map[string]string, damaged int) {
	t.Helper()
	if res, err := s.Verify(context.Background(), set(t, files)); err != nil || res.Damaged != damaged {
		t.Fatalf("verify: %+v, %v, want %d damaged", res, err, damaged)
	}
}

// Once a damaged file was found, no set may hand it to a job again, nor may
// a job that runs already read it any more.
func TestDamagedFileLeavesEveryTree(t *testing.T) {
	one := map[string]string{"x": "shared", "a": "one"}
	two := map[string]string{"x": "shared", "b": "two", "again/x": "shared"}
	for name, how := range placing {
		t.Run("found by verifying another set, "+name, func(t *testing.T) {
			s := Open(t.TempDir())
			how(s)
			first, second := store(t, s, "d", one), store(t, s, "d", two)
			treeOf(t, s, first)
			if name == "clones" {
				spoil(t, s.blob(sha("shared"))) // before it is cloned
			}
			running := treeOf(t, s, second)
			if name != "clones" {
				spoil(t, s.blob(sha("shared")))
			}
			verifyFinds(t, s, one, 1)
			still := map[string]string{"b": "two"}
			if name == "copies" {
				still = two // each a file of its own, and right
			}
			wantFiles(t, "a running job's tree", running, still)
			store(t, s, "d", one)
			store(t, s, "d", two)
			wantFiles(t, "the first set's tree", treeOf(t, s, first), one)
			wantFiles(t, "the second set's tree", treeOf(t, s, second), two)
		})
	}
	t.Run("found by a native job", func(t *testing.T) {
		s := Open(t.TempDir())
		placing["links"](s)
		id := store(t, s, "d", one)
		treeOf(t, s, id)
		spoil(t, s.blob(sha("shared")))
		var d *DamagedError
		if _, err := use(t, s, id).Copy(context.Background(), filepath.Join(t.TempDir(), "copy")); !errors.As(err, &d) || d.Files != 1 {
			t.Fatalf("the copy: %v", err)
		}
		store(t, s, "d", one)
		wantFiles(t, "the tree", treeOf(t, s, id), one)
	})
	t.Run("in the tree of a set that went before", func(t *testing.T) {
		s := Open(t.TempDir())
		placing["links"](s)
		first, second := store(t, s, "d", one), store(t, s, "d", two)
		running := treeOf(t, s, second)
		spoil(t, s.blob(sha("two")))
		verifyFinds(t, s, two, 1) // the second goes for another file
		spoil(t, s.blob(sha("shared")))
		verifyFinds(t, s, one, 1)
		wantFiles(t, "the tree of the running job", running, map[string]string{})
		store(t, s, "d", two)
		wantFiles(t, "the tree", treeOf(t, s, second), two)
		store(t, s, "d", one)
		wantFiles(t, "the first set's tree", treeOf(t, s, first), one)
	})
	t.Run("beside a set whose entry can't be read", func(t *testing.T) {
		s := Open(t.TempDir())
		placing["links"](s)
		store(t, s, "d", one)
		second := store(t, s, "d", two)
		treeOf(t, s, second)
		back := unreadable(t, s.set(second))
		spoil(t, s.blob(sha("shared")))
		verifyFinds(t, s, one, 1)
		back()
		if sets := s.Sets(); len(sets) != 1 || sets[0].ID != second {
			t.Errorf("a set nobody could look at went: %+v", sets)
		}
		store(t, s, "d", one) // and with it the shared file
		wantFiles(t, "the tree", treeOf(t, s, second), two)
	})
}

// unreadable makes reading the file at path fail, as a disk may for a
// moment, until back is called.
func unreadable(t *testing.T, path string) (back func()) {
	t.Helper()
	if err := os.Rename(path, path+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil { // reads as one, whoever runs this
		t.Fatal(err)
	}
	return func() {
		if err := errors.Join(os.Remove(path), os.Rename(path+".aside", path)); err != nil {
			t.Fatal(err)
		}
	}
}

// A damaged file found while another job's folder is being made may be in
// that folder already.
func TestDamageFoundWhileAFolderIsMade(t *testing.T) {
	files := map[string]string{"x": "shared", "a": "one"}
	other := map[string]string{"x": "shared"}
	begin := func(t *testing.T) (*Store, string) {
		s := Open(t.TempDir())
		placing["clones"](s)
		id := store(t, s, "d", files)
		store(t, s, "d", other)
		spoil(t, s.blob(sha("shared")))
		place := s.clone
		var once sync.Once
		s.clone = func(src, dst string) error {
			err := place(src, dst)
			if filepath.Base(dst) == "x" {
				once.Do(func() { // it is found, and both sets are sent again
					verifyFinds(t, s, other, 1)
					store(t, s, "d", files)
					store(t, s, "d", other)
				})
			}
			return err
		}
		s.link = s.clone
		return s, id
	}
	t.Run("a tree", func(t *testing.T) {
		s, id := begin(t)
		if _, err := use(t, s, id).Tree(); !errors.Is(err, ErrNoSet) {
			t.Errorf("a job got a tree with a damaged file: %v", err)
		}
		wantFiles(t, "the next job's tree", treeOf(t, s, id), files)
		if left, _ := filepath.Glob(filepath.Join(s.dir, "sets", "*.recheck")); len(left) != 1 { // the other's
			t.Errorf("a tree read once is read again: %q", left)
		}
	})
	t.Run("a copy", func(t *testing.T) {
		s, id := begin(t)
		dst := filepath.Join(t.TempDir(), "copy")
		if _, err := use(t, s, id).Copy(context.Background(), dst); !errors.Is(err, ErrNoSet) {
			t.Errorf("a job got a copy with a damaged file: %v", err)
		}
		if _, err := os.Stat(dst); !errors.Is(err, fs.ErrNotExist) {
			t.Error("the copy is left")
		}
		if _, err := use(t, s, id).Copy(context.Background(), dst); err != nil {
			t.Fatal(err)
		}
		wantFiles(t, "the next job's copy", dst, files)
	})
}

// Who waits to add to a large file while its last piece comes in must not
// hold a lock nobody else sees once it is stored: two would write to one
// part then, and only what each received is checked.
func TestStoredFileLeavesNoLockBehind(t *testing.T) {
	big := strings.Repeat("x", largeFile+1)
	for range 20 {
		s := Open(t.TempDir())
		lock := s.incoming(sha(big)) + ".lock"
		if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
			t.Fatal(err)
		}
		stored := make(chan bool)
		var once sync.Once
		waits := make(chan func(), 1)
		var body bytes.Buffer
		body.Write(pack(t, big).Bytes())
		cut := body.Len() - 100
		head, rest := bytes.NewReader(body.Bytes()[:cut]), bytes.NewReader(body.Bytes()[cut:])
		in := io.MultiReader(head, readerFunc(func(p []byte) (int, error) {
			once.Do(func() { // Put holds the lock now
				go func() {
					release, err := filelock.Lock(lock)
					if err != nil {
						t.Error(err)
					}
					waits <- release
				}()
				time.Sleep(10 * time.Millisecond)
			})
			return rest.Read(p)
		}))
		go func() {
			if _, err := s.Put(in); err != nil {
				t.Error(err)
			}
			close(stored)
		}()
		release := <-waits
		<-stored
		other, ok := filelock.TryLock(lock)
		if ok {
			other()
		}
		release()
		if ok {
			t.Fatal("two hold the lock of one file")
		}
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// Sending a large set again takes hours: while it can't be read what some
// set needs, no file goes, and no other set either.
func TestNothingGoesWhileInDoubt(t *testing.T) {
	later := time.Now().Add(time.Hour)
	begin := func(t *testing.T) (s *Store, first, second string, orphan []Leftover, all []string) {
		s = Open(t.TempDir())
		first = store(t, s, "d", map[string]string{"a": "one", "s": "shared"})
		second = store(t, s, "d", map[string]string{"b": "two", "s": "shared"})
		if _, err := s.Put(pack(t, "orphan")); err != nil {
			t.Fatal(err)
		}
		return s, first, second, leftovers(t, s), blobs(t, s)
	}
	check := func(t *testing.T, s *Store, remove string, orphan []Leftover, all []string, back func()) {
		t.Helper()
		if left, err := s.Leftovers(nil); err == nil || len(left) != 0 {
			t.Errorf("leftovers: %+v, %v", left, err)
		}
		if n, err := s.RemoveLeftovers(append(orphan, Leftover{path: s.blob(sha("two"))}), time.Now(), nil); err == nil || n != 0 {
			t.Errorf("removed %d bytes of leftovers: %v", n, err)
		}
		if n, err := s.Remove(remove, later, nil); err == nil || n != 0 {
			t.Errorf("removed %d bytes of a set: %v", n, err)
		}
		if got := blobs(t, s); !slices.Equal(got, all) {
			t.Errorf("stored then: %q, want %q", got, all)
		}
		back()
		if n := len(s.Sets()); n != 2 {
			t.Errorf("%d sets are left", n)
		}
		if n, err := s.RemoveLeftovers(leftovers(t, s), time.Now(), nil); err != nil || n != int64(len("orphan")) {
			t.Errorf("read again, %d bytes of leftovers went: %v", n, err)
		}
	}
	t.Run("another set's entry", func(t *testing.T) {
		s, first, second, orphan, all := begin(t)
		check(t, s, first, orphan, all, unreadable(t, s.set(second)))
	})
	t.Run("the set's own entry", func(t *testing.T) {
		s, first, _, orphan, all := begin(t)
		check(t, s, first, orphan, all, unreadable(t, s.set(first)))
	})
	t.Run("the folder of entries", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows says of a file in its place that there is none")
		}
		s, first, _, orphan, all := begin(t)
		dir := filepath.Join(s.dir, "sets")
		if err := errors.Join(os.Rename(dir, dir+".aside"), os.WriteFile(dir, nil, 0o644)); err != nil {
			t.Fatal(err)
		}
		check(t, s, first, orphan, all, func() {
			if err := errors.Join(os.Remove(dir), os.Rename(dir+".aside", dir)); err != nil {
				t.Fatal(err)
			}
		})
	})
	t.Run("when a set was used", func(t *testing.T) {
		s, first, _, _, all := begin(t)
		used := s.used(first)
		if err := os.Remove(used); err != nil {
			t.Fatal(err)
		}
		symlink(t, filepath.Base(used), used) // to itself
		if n, err := s.Remove(first, later, nil); err == nil || n != 0 || !slices.Equal(blobs(t, s), all) {
			t.Errorf("removed %d bytes: %v", n, err)
		}
		for _, set := range s.Sets() {
			if set.ID == first {
				t.Errorf("it is listed as last used %v", set.LastUsed)
			}
		}
	})
	t.Run("what jobs wait for", func(t *testing.T) {
		s, first, _, _, _ := begin(t)
		now := time.Now()
		s.now = func() time.Time { return now }
		if err := s.SetPins("one", []string{first}); err != nil {
			t.Fatal(err)
		}
		back := unreadable(t, s.pinned())
		if pins, err := s.Pins(); err == nil {
			t.Errorf("pinned %v", pins)
		}
		if err := s.SetPins("two", nil); err == nil {
			t.Error("a list nobody could read was replaced")
		}
		back()
		if err := os.WriteFile(s.pinned(), []byte("{"), 0o644); err != nil {
			t.Fatal(err)
		}
		if pins, err := s.Pins(); err == nil {
			t.Errorf("of a damaged list: pinned %v", pins)
		}
		now = now.Add(8 * 24 * time.Hour)
		if pins, err := s.Pins(); err != nil || len(pins) != 0 {
			t.Errorf("a week later: pinned %v, %v", pins, err)
		}
		now = now.Add(-8 * 24 * time.Hour)
		if err := s.SetPins("two", nil); err != nil {
			t.Fatal(err)
		}
		if pins, err := s.Pins(); err != nil || len(pins) != 0 {
			t.Errorf("said anew: pinned %v, %v", pins, err)
		}
	})
}

// A set that went for one damaged file is likely to be sent again soon: its
// other files wait for that, however long ago they came.
func TestDamagedSetKeepsItsOtherFiles(t *testing.T) {
	s := Open(t.TempDir())
	files := map[string]string{"a": "one", "b": "two", "s": "shared"}
	id := store(t, s, "d", files)
	store(t, s, "d", map[string]string{"s": "shared"})
	spoil(t, s.blob(sha("one")))
	verifyFinds(t, s, files, 1)
	left := leftovers(t, s)
	if len(left) != 1 || left[0].set != id || left[0].Bytes != int64(len("two")) || time.Since(left[0].Changed) > time.Minute {
		t.Fatalf("left over: %+v", left)
	}
	if want, err := s.Missing(set(t, files)); err != nil || !slices.Equal(want, []Wanted{{sha("one"), 3, 0}}) {
		t.Errorf("missing %v: %v", want, err)
	}
	n, err := s.RemoveLeftovers(left, time.Now(), nil)
	if want := []string{sha("shared")}; err != nil || n != int64(len("two")) || !slices.Equal(blobs(t, s), want) {
		t.Errorf("%d bytes went: %v; stored %q", n, err, blobs(t, s))
	}
	if left := leftovers(t, s); len(left) != 0 {
		t.Errorf("still left: %+v", left)
	}
}

// A set whose entry is damaged is no use to a job, however often it is
// asked for: it must be entered again, for which nothing needs sending.
func TestDamagedEntryIsMadeAnew(t *testing.T) {
	begin := func(t *testing.T) (*Store, string) {
		s := Open(t.TempDir())
		id := store(t, s, "data/images", photos)
		b, err := os.ReadFile(s.set(id))
		if err == nil {
			err = os.WriteFile(s.set(id), b[:len(b)-20], 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
		return s, id
	}
	t.Run("when a job needs it", func(t *testing.T) {
		s, id := begin(t)
		all := blobs(t, s)
		if _, err := s.Use(id); !errors.Is(err, ErrNoSet) {
			t.Fatalf("used: %v", err)
		}
		if sets := s.Sets(); len(sets) != 0 {
			t.Errorf("it says it still has %+v", sets)
		}
		if left, err := s.Leftovers(nil); err == nil || len(left) != 1 || left[0].set != id {
			t.Errorf("nobody knows what it needs, but %+v may go: %v", left, err)
		}
		if want, err := s.Commit(set(t, photos), "data/images"); err != nil || len(want) != 0 || !slices.Equal(blobs(t, s), all) {
			t.Fatalf("entered again, it wants %v: %v", want, err)
		}
		wantFiles(t, "the tree", treeOf(t, s, id), photos)
	})
	t.Run("when all is read", func(t *testing.T) {
		s, id := begin(t)
		verifyFinds(t, s, photos, 0)
		wantFiles(t, "the tree", treeOf(t, s, id), photos)
		if sets := s.Sets(); len(sets) != 1 || sets[0].Label != "data/images" {
			t.Errorf("sets %+v", sets)
		}
	})
	t.Run("when nobody asks for it", func(t *testing.T) {
		s, id := begin(t)
		if err := os.Remove(s.used(id)); err != nil {
			t.Fatal(err)
		}
		sets := s.Sets()
		if len(sets) != 1 || sets[0].Files != 0 || time.Since(sets[0].LastUsed) > time.Minute {
			t.Fatalf("sets %+v", sets)
		}
		if _, err := s.Remove(id, time.Now().Add(time.Hour), nil); err != nil {
			t.Fatal(err)
		}
		if left := leftovers(t, s); len(left) != 2 {
			t.Errorf("its files are left over then, not %+v", left)
		}
	})
}

// Files that came and were checked wait for the rest of their pack with the
// time every stored file has, which is long ago: a cleanup must not take
// them for old.
func TestLeftoversKnowWhatJustCame(t *testing.T) {
	s := Open(t.TempDir())
	seen := 0
	s.flush = func(string) error {
		for _, l := range leftovers(t, s) {
			seen++
			if age := time.Since(l.Changed); age > time.Minute {
				t.Errorf("%s came %v ago", filepath.Base(l.path), age)
			}
		}
		return nil
	}
	store(t, s, "d", photos)
	if seen != 2 {
		t.Errorf("looked at %d files, want 2", seen)
	}
}

// A computer that stops while it writes a list leaves the new one behind.
func TestLeftoversHoldListsCutOff(t *testing.T) {
	s := Open(t.TempDir())
	store(t, s, "d", photos)
	if err := s.SetPins("one", []string{"a"}); err != nil {
		t.Fatal(err)
	}
	before := contents(t, s.dir)
	write(t, s.dir, map[string]string{"sets/.new-1": "cut", "used/.new-2": "off", ".new-3": "list"})
	left := leftovers(t, s)
	if len(left) != 3 {
		t.Errorf("left over: %+v", left)
	}
	if n, err := s.RemoveLeftovers(left, time.Now(), nil); err != nil || n != 10 {
		t.Errorf("%d bytes went: %v", n, err)
	}
	if after := contents(t, s.dir); !same(after, before) {
		t.Errorf("then the store holds %q, want %q", after, before)
	}
}

// Where files are copied, every byte is read and checked: a change nothing
// else shows must not reach a job, nor count as verified.
func TestCopyingFindsSilentDamage(t *testing.T) {
	damaged := func(t *testing.T, s *Store, err error) {
		t.Helper()
		var d *DamagedError
		if !errors.As(err, &d) || d.Files != 2 { // "one" is in the set twice
			t.Errorf("silent damage: %v", err)
		}
		if len(s.Sets()) != 0 || slices.Contains(blobs(t, s), sha("one")) {
			t.Errorf("the store keeps it: sets %+v, files %q", s.Sets(), blobs(t, s))
		}
	}
	t.Run("for a native job", func(t *testing.T) {
		s := Open(t.TempDir())
		placing["copies"](s)
		id := store(t, s, "d", photos)
		spoil(t, s.blob(sha("one")))
		dst := filepath.Join(t.TempDir(), "copy")
		_, err := use(t, s, id).Copy(context.Background(), dst)
		damaged(t, s, err)
		if _, err := os.Stat(dst); !errors.Is(err, fs.ErrNotExist) {
			t.Error("the wrong copy is left")
		}
	})
	t.Run("for a new tree", func(t *testing.T) {
		s := Open(t.TempDir())
		placing["copies"](s)
		id := store(t, s, "d", photos)
		spoil(t, s.blob(sha("one")))
		_, err := use(t, s, id).Tree()
		damaged(t, s, err)
		if _, err := os.Stat(s.tree(id)); !errors.Is(err, fs.ErrNotExist) {
			t.Error("a tree with a wrong file is there")
		}
	})
	t.Run("for a tree that lacks a file", func(t *testing.T) {
		s := Open(t.TempDir())
		placing["copies"](s)
		id := store(t, s, "d", photos)
		if err := os.Remove(filepath.Join(treeOf(t, s, id), "a.jpg")); err != nil {
			t.Fatal(err)
		}
		spoil(t, s.blob(sha("one")))
		_, err := use(t, s, id).Tree()
		damaged(t, s, err)
	})
}

// A file gets its place once its content is on the disk: a power cut in
// between must not leave an empty one that looks stored.
func TestFilesReachTheDiskBeforeTheirPlace(t *testing.T) {
	big := strings.Repeat("x", largeFile+1)
	s := Open(t.TempDir())
	var mu sync.Mutex
	var did []string
	note := func(what string) {
		mu.Lock()
		defer mu.Unlock()
		if got := blobs(t, s); len(got) > 0 {
			t.Errorf("%s: %q have their places already", what, got)
		}
		did = append(did, what)
	}
	s.write = func(f *os.File) error {
		b, err := os.ReadFile(f.Name())
		note("write " + string(b))
		return errors.Join(err, f.Sync())
	}
	s.flush = func(string) error { note("flush"); return nil }
	s.sync = func(f *os.File) error { note("sync"); return f.Sync() }
	if _, err := s.Put(pack(t, "one", "two", "three")); err != nil {
		t.Fatal(err)
	}
	if len(did) != 4 || did[3] != "flush" {
		t.Fatalf("it did %q", did)
	}
	slices.Sort(did[:3])
	if !slices.Equal(did[:3], []string{"write one", "write three", "write two"}) {
		t.Errorf("before the flush: %q", did)
	}
	s, did = Open(t.TempDir()), nil
	s.sync = func(f *os.File) error { note("sync"); return f.Sync() }
	if _, err := s.Put(pack(t, big)); err != nil || !slices.Equal(did, []string{"sync"}) {
		t.Errorf("a large file: %q, %v", did, err)
	}

	broken := errors.New("the disk is gone")
	for what, breaks := range map[string]func(*Store){
		"write": func(s *Store) { s.write = func(*os.File) error { return broken } },
		"flush": func(s *Store) { s.flush = func(string) error { return broken } },
		"sync":  func(s *Store) { s.sync = func(*os.File) error { return broken } },
	} {
		s := Open(t.TempDir())
		breaks(s)
		p := pack(t, "one", "two")
		if what == "sync" {
			p = pack(t, big)
		}
		if _, err := s.Put(p); !errors.Is(err, broken) || len(blobs(t, s)) > 0 {
			t.Errorf("without %s, stored %q: %v", what, blobs(t, s), err)
		}
	}
}

// What is about to be entered or used may be removed at that moment: who
// removes it holds the lock, and the look that counts comes after.
func TestLocksComeBeforeTheLookThatCounts(t *testing.T) {
	waits := func(t *testing.T, done chan error) {
		t.Helper()
		select {
		case err := <-done:
			t.Fatalf("it didn't wait for the lock: %v", err)
		case <-time.After(200 * time.Millisecond):
		}
	}
	t.Run("entering a set", func(t *testing.T) {
		s := Open(t.TempDir())
		if _, err := s.Put(pack(t, "one", "two")); err != nil {
			t.Fatal(err)
		}
		unlock, err := filelock.Lock(s.lock()) // a cleanup
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		var want []Wanted
		go func() {
			var err error
			want, err = s.Commit(set(t, photos), "d")
			done <- err
		}()
		waits(t, done)
		err = removeFile(s.blob(sha("two")))
		unlock()
		if err := errors.Join(err, <-done); err != nil || !slices.Equal(want, []Wanted{{sha("two"), 3, 0}}) || len(s.Sets()) != 0 {
			t.Errorf("a file went meanwhile: it wants %v, %v, and has %+v", want, err, s.Sets())
		}
	})
	t.Run("using a set", func(t *testing.T) {
		s := Open(t.TempDir())
		id := store(t, s, "d", photos)
		unlock, err := filelock.Lock(s.set(id) + ".lock") // Remove
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			u, err := s.Use(id)
			if err == nil {
				u.Release()
			}
			done <- err
		}()
		waits(t, done)
		err = removeFile(s.set(id))
		unlock()
		if used := <-done; err != nil || !errors.Is(used, ErrNoSet) {
			t.Errorf("the set went meanwhile: %v, %v", used, err)
		}
	})
}

// A transfer in several goes counts on what came before: that must stay
// while more of it comes, however slowly.
func TestLeftoversStayWhileATransferGoesOn(t *testing.T) {
	s := Open(filepath.Join(t.TempDir(), "data"))
	now := time.Now().Truncate(time.Second)
	s.now = func() time.Time { return now }
	arrived := func(what string, want time.Time) {
		t.Helper()
		if got := s.LastArrival(); !got.Equal(want) {
			t.Errorf("%s: the last arrival was %v, want %v", what, got, want)
		}
	}
	arrived("an empty store", time.Time{})
	if _, err := s.Missing(set(t, photos)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.dir); err == nil {
		t.Error("only asking made a folder on a machine without data")
	}
	if _, err := s.Put(pack(t, "one")); err != nil {
		t.Fatal(err)
	}
	arrived("a pack", now)
	left := leftovers(t, s)
	now = now.Add(2 * time.Hour)
	if _, err := s.Missing(set(t, photos)); err != nil {
		t.Fatal(err)
	}
	arrived("asking what is missing", now)
	if n, err := s.RemoveLeftovers(left, now.Add(-time.Hour), nil); !errors.Is(err, ErrInUse) || n != 0 || len(blobs(t, s)) != 1 {
		t.Errorf("%d bytes went although more is coming: %v", n, err)
	}

	// One pack over a slow link.
	in := pack(t, "two", "three")
	slow := readerFunc(func(p []byte) (int, error) {
		now = now.Add(30 * time.Minute)
		return in.Read(p[:min(len(p), 100)])
	})
	began := now
	if _, err := s.Put(slow); err != nil {
		t.Fatal(err)
	}
	if last := s.LastArrival(); last.Sub(began) < time.Hour {
		t.Errorf("a pack that took %v last arrived after %v", now.Sub(began), last.Sub(began))
	}
	left = leftovers(t, s)
	if n, err := s.RemoveLeftovers(left, now.Add(time.Hour), nil); err != nil || n != 11 {
		t.Errorf("once nothing comes any more, %d bytes went: %v", n, err)
	}
}

// Several coordinators may say at one moment what their jobs wait for.
func TestPinsOfTwoCoordinatorsAtOnce(t *testing.T) {
	s := Open(t.TempDir())
	for round := range 20 {
		var wg sync.WaitGroup
		for _, owner := range []string{"one", "two", "three"} {
			wg.Go(func() {
				if err := s.SetPins(owner, []string{owner, strings.Repeat("x", round)}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if pins, err := s.Pins(); err != nil || !pins["one"] || !pins["two"] || !pins["three"] {
			t.Fatalf("round %d: pinned %v, %v", round, pins, err)
		}
	}
}
