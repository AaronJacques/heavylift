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
	"time"
)

// Whatever is wrong with the store must end by itself: the disk would only
// ever fill up, or a set never be used again.

// cutShort damages the list at path, as a power cut may.
func cutShort(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err == nil {
		err = os.WriteFile(path, b[:len(b)-20], 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// loop makes reading path fail until it is written anew.
func loop(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	symlink(t, filepath.Base(path), path)
}

func TestDamagedListsHoldUpNothingForLong(t *testing.T) {
	one := map[string]string{"a": "one", "s": "shared"}
	two := map[string]string{"b": "two", "s": "shared"}
	three := map[string]string{"c": "three", "s": "shared"}
	begin := func(t *testing.T) (s *Store, now *time.Time, ids [3]string) {
		s = Open(t.TempDir())
		at := time.Now()
		now = &at
		s.now = func() time.Time { return *now }
		for i, files := range []map[string]string{one, two, three} {
			ids[i] = store(t, s, "d", files)
		}
		return s, now, ids
	}
	names := func(contents ...string) (out []string) {
		for _, c := range contents {
			out = append(out, sha(c))
		}
		slices.Sort(out)
		return out
	}
	later := func(now *time.Time) time.Time { return now.Add(time.Hour) }

	t.Run("two at once", func(t *testing.T) {
		s, now, ids := begin(t)
		cutShort(t, s.set(ids[0]))
		cutShort(t, s.set(ids[1]))
		if _, err := s.Remove(ids[2], later(now), nil); err == nil {
			t.Error("a set went although others may need its files")
		}
		for _, id := range ids {
			if _, err := s.Remove(id, later(now), nil); err != nil {
				t.Fatalf("%s: %v", id, err)
			}
		}
		// The third still said what it needed.
		if got, want := blobs(t, s), names("one", "two"); !slices.Equal(got, want) {
			t.Errorf("stored %q, want %q", got, want)
		}
		if n, err := s.RemoveLeftovers(leftovers(t, s), later(now), nil); err != nil || n != 6 || len(blobs(t, s)) != 0 {
			t.Errorf("%d bytes of leftovers went: %v", n, err)
		}
	})
	t.Run("in use, so that it stays", func(t *testing.T) {
		s, now, ids := begin(t)
		use(t, s, ids[0])
		cutShort(t, s.set(ids[0]))
		_, err := s.Remove(ids[1], later(now), nil)
		refused(t, "at first", err, "can't tell what the data set "+ids[0][:12]+" needs, so until "+now.Add(doubtLasts).Format("Jan 2 15:04")+" no file goes")
		*now = now.Add(doubtLasts - time.Minute)
		if _, err := s.Remove(ids[1], later(now), nil); err == nil {
			t.Error("the doubt ended early")
		}
		*now = now.Add(2 * time.Minute)
		if n, err := s.Remove(ids[1], later(now), nil); err != nil || n != 3 {
			t.Errorf("a day later, %d bytes went: %v", n, err)
		}
		// What a set names whose list can be read is in no doubt.
		if n, err := s.RemoveLeftovers(leftovers(t, s), later(now), nil); err != nil || n != 3 || !slices.Equal(blobs(t, s), names("three", "shared")) {
			t.Errorf("%d bytes went, %q are stored: %v", n, blobs(t, s), err)
		}
	})
	t.Run("the note of a set that went", func(t *testing.T) {
		s, now, ids := begin(t)
		cutShort(t, s.set(ids[0]))
		if _, err := s.Use(ids[0]); !errors.Is(err, ErrNoSet) {
			t.Fatal(err)
		}
		if _, err := s.Remove(ids[1], later(now), nil); err == nil {
			t.Error("a set went although another may be sent again and need its files")
		}
		*now = now.Add(doubtLasts + time.Minute)
		if _, err := s.Remove(ids[1], later(now), nil); err != nil {
			t.Error(err)
		}
	})
	t.Run("one that can't be read", func(t *testing.T) {
		s, now, ids := begin(t)
		unreadable(t, s.set(ids[0]))
		if _, err := s.Remove(ids[0], later(now), nil); err == nil {
			t.Error("it went at once")
		}
		sets := s.Sets()
		if len(sets) != 3 || slices.IndexFunc(sets, func(x Set) bool { return x.ID == ids[0] && x.Files == 0 }) < 0 {
			t.Errorf("nobody can use it, but: %+v", sets)
		}
		*now = now.Add(doubtLasts + time.Minute)
		if n, err := s.Remove(ids[1], later(now), nil); err != nil || n != 3 {
			t.Errorf("a day later, %d bytes of another set went: %v", n, err)
		}
		if _, err := s.Remove(ids[0], later(now), nil); err != nil {
			t.Errorf("nor can it go itself: %v", err)
		}
		left, _ := filepath.Glob(filepath.Join(s.dir, "*", ids[0]+"*"))
		left = slices.DeleteFunc(left, func(p string) bool { return strings.HasSuffix(p, ".aside") }) // unreadable's
		if len(left) != 0 {
			t.Errorf("left of it: %q", left)
		}
	})
	t.Run("one of which nothing can be read", func(t *testing.T) {
		s, now, ids := begin(t)
		unreadable(t, s.set(ids[0]))
		loop(t, s.used(ids[0]))
		if sets := s.Sets(); len(sets) != 2 {
			t.Errorf("nobody knows when it was used: %+v", sets)
		}
		if left, err := s.Leftovers(nil); err == nil {
			t.Errorf("no doubt: %+v", left)
		}
		*now = now.Add(doubtLasts + time.Minute)
		if sets := s.Sets(); len(sets) != 3 {
			t.Errorf("a day later it isn't there to remove: %+v", sets)
		}
		if _, err := s.Remove(ids[0], later(now), nil); err != nil || len(s.Sets()) != 2 {
			t.Errorf("it can't go: %v", err)
		}
	})
	t.Run("one that could be read in between", func(t *testing.T) {
		s, now, ids := begin(t)
		back := unreadable(t, s.set(ids[0]))
		if _, err := s.Leftovers(nil); err == nil {
			t.Fatal("no doubt")
		}
		back()
		leftovers(t, s)
		*now = now.Add(doubtLasts + time.Minute)
		unreadable(t, s.set(ids[0]))
		if _, err := s.Remove(ids[1], later(now), nil); err == nil {
			t.Error("a new doubt counts from an old one")
		}
	})
}

// A list the disk doesn't give back: the set is asked for again, for which
// nothing needs sending.
func TestUnreadableEntryIsMadeAnew(t *testing.T) {
	begin := func(t *testing.T) (*Store, string) {
		s := Open(t.TempDir())
		id := store(t, s, "d", photos)
		loop(t, s.set(id))
		return s, id
	}
	whole := func(t *testing.T, s *Store, id string) {
		t.Helper()
		if sets := s.Sets(); len(sets) != 1 || sets[0].Files != 4 {
			t.Errorf("sets %+v", sets)
		}
		wantFiles(t, "the tree", treeOf(t, s, id), photos)
		if left, _ := filepath.Glob(filepath.Join(s.dir, "*", "*"+unread)); len(left) != 0 {
			t.Errorf("it is still said to be unreadable: %q", left)
		}
	}
	t.Run("when a job needs it", func(t *testing.T) {
		s, id := begin(t)
		_, err := s.Use(id)
		if !errors.Is(err, ErrNoSet) || !errors.Is(err, syscall.ELOOP) {
			t.Errorf("a job isn't told to start again, and why: %v", err)
		}
		if sets := s.Sets(); len(sets) != 1 || sets[0].Files != 0 {
			t.Errorf("it says it has the set, so nobody sends it: %+v", sets)
		}
		store(t, s, "d", photos)
		whole(t, s, id)
	})
	t.Run("when all is read", func(t *testing.T) {
		s, id := begin(t)
		verifyFinds(t, s, photos, 0)
		whole(t, s, id)
	})
	t.Run("only for a moment", func(t *testing.T) {
		s := Open(t.TempDir())
		id := store(t, s, "d", photos)
		back := unreadable(t, s.set(id))
		if _, err := s.Use(id); !errors.Is(err, ErrNoSet) {
			t.Error(err)
		}
		back()
		whole(t, s, id)
	})
}

// The other lists: when a set was used, what jobs wait for, when something
// last came.
func TestOtherListsHoldUpNothingForLong(t *testing.T) {
	now := time.Now()
	s := Open(t.TempDir())
	s.now = func() time.Time { return now }
	id := store(t, s, "d", photos)
	if err := s.SetPins("one", []string{id}); err != nil {
		t.Fatal(err)
	}
	loop(t, s.used(id))
	loop(t, s.pinned())
	loop(t, s.arrived())
	if sets := s.Sets(); len(sets) != 0 {
		t.Errorf("sets %+v", sets)
	}
	if err := s.SetPins("two", []string{id}); err == nil {
		t.Error("a list nobody could read was replaced at once")
	}
	if last := s.LastArrival(); !last.Equal(now) {
		t.Errorf("something may be coming, but the last came %v", last)
	}

	now = now.Add(doubtLasts + time.Minute)
	if sets := s.Sets(); len(sets) != 1 || sets[0].Files != 4 || now.Sub(sets[0].LastUsed) > time.Minute {
		t.Errorf("a day later, sets %+v", sets)
	}
	if pins, err := s.Pins(); err == nil {
		t.Errorf("coordinators keep a set for a week, but: %v", pins)
	}
	if err := s.SetPins("two", []string{"x"}); err != nil {
		t.Error(err)
	}
	if pins, err := s.Pins(); err != nil || len(pins) != 1 || !pins["x"] {
		t.Errorf("pinned %v: %v", pins, err)
	}
	if last := s.LastArrival(); !last.IsZero() {
		t.Errorf("a day later, the last came %v", last)
	}
	if _, err := s.Missing(set(t, photos)); err != nil || !s.LastArrival().Equal(now) {
		t.Errorf("a transfer isn't noted any more: %v, %v", s.LastArrival(), err)
	}

	loop(t, s.pinned()) // and no coordinator is left to say more
	_, _ = s.Pins()
	now = now.Add(pinsLast + time.Minute)
	if pins, err := s.Pins(); err != nil || len(pins) != 0 {
		t.Errorf("a week later: pinned %v, %v", pins, err)
	}
}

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
				// Again when another file was put there meanwhile.
				for os.RemoveAll(filepath.Dir(to)) != nil {
				}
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

// Asking keeps the leftovers only when something is to come: whoever finds
// all of a set here, however often, must not.
func TestEnteringASetAgainKeepsNoLeftovers(t *testing.T) {
	s := Open(t.TempDir())
	now := time.Now().Truncate(time.Second)
	s.now = func() time.Time { return now }
	store(t, s, "d", photos)
	came := s.LastArrival()
	now = now.Add(2 * time.Hour)
	if want, err := s.Commit(set(t, photos), "d"); err != nil || len(want) != 0 {
		t.Fatalf("commit wants %v: %v", want, err)
	}
	verifyFinds(t, s, photos, 0)
	if _, err := s.Lacks(set(t, map[string]string{"a": "new"})); err != nil {
		t.Fatal(err)
	}
	if got := s.LastArrival(); !got.Equal(came) {
		t.Errorf("nothing came or will, but the last arrival is %v, not %v", got, came)
	}
	if want, err := s.Commit(set(t, map[string]string{"a": "new"}), "d"); err != nil || len(want) != 1 {
		t.Fatalf("commit wants %v: %v", want, err)
	}
	if got := s.LastArrival(); !got.Equal(now) {
		t.Errorf("a file is still to come, but the last arrival is %v", got)
	}
}

func TestLeftoversLeaveOutWhatIsToStay(t *testing.T) {
	s := Open(t.TempDir())
	files := map[string]string{"a": "one", "b": "two", "c": "three"}
	store(t, s, "d", files)
	if _, err := s.Put(pack(t, "orphan", "kept")); err != nil {
		t.Fatal(err)
	}
	spoil(t, s.blob(sha("one")))
	verifyFinds(t, s, files, 1) // the set went, and keeps "two" and "three" for a while
	write(t, s.dir, map[string]string{"incoming/" + sha("half") + ".part": "ha", "incoming/" + sha("other") + ".part": "oth"})
	keep := map[string]bool{sha("kept"): true, sha("two"): true, sha("half"): true}
	left, err := s.Leftovers(keep)
	var n int64
	for _, l := range left {
		n += l.Bytes
	}
	if want := int64(len("orphan") + len("three") + len("oth")); err != nil || n != want {
		t.Errorf("%d bytes are left over, want %d: %+v, %v", n, want, left, err)
	}
	if freed, err := s.RemoveLeftovers(leftovers(t, s), time.Now(), map[string]bool{sha("kept"): true, sha("two"): true}); err != nil || freed == 0 {
		t.Errorf("%d bytes went: %v", freed, err)
	}
	want := []string{sha("kept"), sha("two")}
	slices.Sort(want)
	if got := blobs(t, s); !slices.Equal(got, want) {
		t.Errorf("stored %q, want %q", got, want)
	}
}

// A second job may enter the same set while the first makes its folder of
// it: the first must not take the set for one that went.
func TestEnteringASetAgainLeavesItsUsesAlone(t *testing.T) {
	s := Open(t.TempDir())
	placing["links"](s)
	id := store(t, s, "d", photos)
	link := s.link
	var once sync.Once
	s.link = func(src, dst string) error {
		once.Do(func() { store(t, s, "d", photos) })
		return link(src, dst)
	}
	wantFiles(t, "the tree", treeOf(t, s, id), photos)
}

// Once damage was found, the stored files are read too, not only the ones in
// the tree: with links, both are one.
func TestDamageFoundOnceIsLookedForEverywhere(t *testing.T) {
	s := Open(t.TempDir())
	placing["links"](s)
	id := store(t, s, "d", photos)
	treeOf(t, s, id)
	spoil(t, s.blob(sha("one")))
	spoil(t, s.blob(sha("two")))
	// Only the first is found, and sent again.
	if err := s.drop(set(t, photos), map[string]bool{sha("one"): true}); err == nil {
		t.Fatal("no damage")
	}
	store(t, s, "d", photos)
	var damaged *DamagedError
	if tree, err := use(t, s, id).Tree(); !errors.As(err, &damaged) {
		t.Errorf("a job gets %q: %v", contents(t, tree), err)
	}
	if slices.Contains(blobs(t, s), sha("two")) {
		t.Error("the damaged file is still stored")
	}
	if _, err := os.Stat(s.set(id)); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the set is still there")
	}
}
