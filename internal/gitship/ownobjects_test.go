package gitship

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"takt.now/takt/internal/filelock"
)

// below lists the files in dir, with their sizes.
func below(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err == nil {
			rel, _ := filepath.Rel(dir, p)
			if d.IsDir() {
				out = append(out, rel+"/")
			} else {
				out = append(out, fmt.Sprintf("%s %d", rel, info.Size()))
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A preview can be looked into like a snapshot, and leaves nothing behind,
// with a list or without.
func TestAPreviewLeavesNothingInTheRepository(t *testing.T) {
	for name, ex := range map[string]Excludes{"no list": nil, "a list": {{File: "takt.yml", Patterns: []string{"prod.json"}}}} {
		t.Run(name, func(t *testing.T) {
			dir, git, put := excludeRepo(t, map[string]string{"a.txt": "a", "prod.json": "secret"})
			git("config", "core.bigFileThreshold", "100k")
			before := below(t, filepath.Join(dir, ".git"))
			put("new/b.txt", "new")
			put("big.txt", strings.Repeat("0123456789abcdef\n", 20_000))
			s, err := PreviewSnapshot(dir, ex)
			if err != nil {
				t.Fatal(err)
			}
			files, err := s.Files()
			if err != nil || !slices.Contains(Paths(files), "new/b.txt") || slices.Contains(Paths(files), "prod.json") != (ex == nil) {
				t.Errorf("holds %v %v", files, err)
			}
			if past, err := s.PastFiles(); err != nil || !slices.Contains(Paths(past), "big.txt") {
				t.Errorf("the history has %v %v", past, err)
			}
			if _, err := s.SameContent([]string{git("rev-parse", "HEAD")}, files); err != nil {
				t.Error(err)
			}
			s.Drop()
			if after := below(t, filepath.Join(dir, ".git")); !slices.Equal(after, before) {
				t.Errorf(".git had\n%s\nand has\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
			}
			taken, err := TakeSnapshot(dir, ex)
			if err != nil || taken.SHA != s.SHA {
				t.Errorf("a job gets %s %v, the preview was %s", taken.SHA, err, s.SHA)
			}
		})
	}
}

// What exclude names stays out of the object store too: only the snapshot
// goes there.
func TestASnapshotStoresNoExcludedFile(t *testing.T) {
	dir, git, put := excludeRepo(t, map[string]string{"a.txt": "a"})
	put("prod.pem", newKey(t))
	put("prod.json", "a new secret")
	put("b.txt", "new")
	s, err := TakeSnapshot(dir, Excludes{{File: "takt.yml", Patterns: []string{"prod.*"}}})
	if err != nil {
		t.Fatal(err)
	}
	all := git("cat-file", "--batch-all-objects", "--batch", "--unordered")
	if strings.Contains(all, "PRIVATE KEY") || strings.Contains(all, "a new secret") {
		t.Error("git has the excluded files")
	}
	if got := git("show", s.SHA+":b.txt"); got != "new" {
		t.Errorf("b.txt is %q", got)
	}
	git("fsck", "--strict")
}

// The other takt of TestOnlyAKilledTaktsObjectsAreClearedAway.
func TestHelperHoldsOwnObjects(t *testing.T) {
	dir := os.Getenv("TAKT_TEST_OWN_OBJECTS")
	if dir == "" {
		t.Skip("runs in a process of its own")
	}
	o, err := newOwnObjects(dir, OwnEnv())
	if err != nil {
		t.Fatal(err)
	}
	if err := runGitEnv(dir, append(slices.Clone(o.env), "GIT_INDEX_FILE="+filepath.Join(t.TempDir(), "index")), "add", "-A"); err != nil {
		t.Fatal(err)
	}
	fmt.Println("holds " + o.dir)
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n') // until it is killed
}

// A takt that is killed can't clear away what it had git write. The next one
// does so, and leaves alone what a running one has, or may have.
func TestOnlyAKilledTaktsObjectsAreClearedAway(t *testing.T) {
	dir, _, put := excludeRepo(t, map[string]string{"a.txt": "a"})
	put("new.txt", "new")
	store := filepath.Join(dir, ".git", "objects")
	own := func() (names []string) {
		found, _ := filepath.Glob(filepath.Join(store, "tmp_*"))
		for _, f := range found {
			names = append(names, filepath.Base(f))
		}
		return names
	}
	start := func() (at string, kill func()) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHoldsOwnObjects$")
		cmd.Env = append(os.Environ(), "TAKT_TEST_OWN_OBJECTS="+dir)
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		kill = sync.OnceFunc(func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); _ = in.Close() })
		t.Cleanup(kill)
		lines := bufio.NewScanner(out)
		for lines.Scan() {
			if at, ok := strings.CutPrefix(lines.Text(), "holds "); ok {
				return filepath.Base(at), kill
			}
		}
		t.Fatal("the other takt didn't start")
		return "", nil
	}
	take := func() {
		t.Helper()
		if _, err := TakeSnapshot(dir, nil); err != nil {
			t.Fatal(err)
		}
	}
	killed, kill := start()
	running, stop := start()
	kill()
	// One made this moment has no lock yet, and one of another machine that
	// shares the folder isn't known to be gone.
	fresh, other := "tmp_takt_"+lockScope()+"_1", "tmp_takt_000000_1"
	for _, d := range []string{fresh, other} {
		if err := os.Mkdir(filepath.Join(store, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(store, other, ownLock), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if left := own(); len(left) != 4 || !slices.Contains(left, killed) {
		t.Fatalf("there are %v, one of them %s", left, killed)
	}
	take()
	left := own()
	if slices.Contains(left, killed) || len(left) != 3 || !slices.Contains(left, running) || !slices.Contains(left, fresh) || !slices.Contains(left, other) {
		t.Errorf("left are %v, want %s, %s and %s", left, running, fresh, other)
	}
	if objects, _ := filepath.Glob(filepath.Join(store, running, "??", "*")); len(objects) == 0 {
		t.Error("the running takt lost its objects")
	}
	stop()
	take()
	if left := own(); slices.Contains(left, running) {
		t.Errorf("left are %v", left)
	}
}

// ownFolder is a folder that a takt which is gone left in store, with files.
func ownFolder(t *testing.T, store, name string, files ...string) string {
	t.Helper()
	dir := filepath.Join(store, "tmp_takt_"+lockScope()+"_"+name)
	for _, f := range append(files, ownLock) {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A link that is called like a takt's folder isn't one: what it leads to stays.
func TestClearingAwayFollowsNoLink(t *testing.T) {
	store, elsewhere := t.TempDir(), t.TempDir()
	theirs := ownFolder(t, elsewhere, "1", "ab/object")
	before := below(t, theirs)
	link := filepath.Join(store, "tmp_takt_"+lockScope()+"_1")
	if err := os.Symlink(theirs, link); err != nil {
		t.Skip(err)
	}
	old := ownFolder(t, store, "2", "ab/object")
	clearOwnObjects(store, "tmp_takt_"+lockScope()+"_")
	if after := below(t, theirs); !slices.Equal(after, before) {
		t.Errorf("there was %v, and is %v", before, after)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("the takt's own folder is left")
	}
}

// The git of a takt that was killed goes on for a moment. What it writes while
// the next takt clears up is for the one after that, so the folder keeps its
// lock's file for as long as there is something in it.
func TestWhatAKilledTaktsGitWritesLateIsClearedAwayToo(t *testing.T) {
	store := t.TempDir()
	dir := ownFolder(t, store, "1", "ab/object")
	unlock, ok := filelock.TryLock(filepath.Join(dir, ownLock))
	if !ok {
		t.Fatal("no lock")
	}
	late := func() {
		unlock()
		if err := os.MkdirAll(filepath.Join(dir, "cd"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cd", "object"), []byte("late"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	(&ownObjects{dir: dir, unlock: late}).drop() // as it lets go of the lock, the last moment there is
	if _, err := os.Stat(filepath.Join(dir, "cd", "object")); err != nil {
		t.Fatal(err)
	}
	clearOwnObjects(store, "tmp_takt_"+lockScope()+"_")
	if left := below(t, store); len(left) != 1 {
		t.Errorf("left are %v", left)
	}
}

// Another takt may take a folder for an old one, and away, before it is locked.
func TestAFolderThatAnotherTaktTookAwayIsMadeAgain(t *testing.T) {
	dir, git, put := excludeRepo(t, map[string]string{"a.txt": "a"})
	put("new.txt", "new")
	var tried []string
	tryLock = func(path string) (func(), bool) {
		tried = append(tried, filepath.Dir(path))
		if len(tried) > 1 {
			return filelock.TryLock(path)
		}
		theirs, ok := filelock.TryLock(path)
		if !ok {
			t.Fatal("no lock")
		}
		unlock, ok := filelock.TryLock(path)
		(&ownObjects{dir: filepath.Dir(path), unlock: theirs}).drop()
		return unlock, ok
	}
	t.Cleanup(func() { tryLock = filelock.TryLock })
	s, err := TakeSnapshot(dir, nil)
	if err != nil || git("show", s.SHA+":new.txt") != "new" {
		t.Errorf("%v", err)
	}
	if len(tried) != 2 || tried[0] == tried[1] {
		t.Errorf("locked %v", tried)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", "tmp_*")); len(left) > 0 {
		t.Errorf("left over: %v", left)
	}
}

// Many at once, each clearing up: all are taken, and are the same.
func TestSnapshotsAtOnce(t *testing.T) {
	dir, git, put := excludeRepo(t, map[string]string{"a.txt": "a"})
	for i := range 40 {
		put(fmt.Sprintf("new/%d.txt", i), fmt.Sprint("new ", i))
	}
	var wg sync.WaitGroup
	shas := make([]string, 24)
	for i := range 6 {
		wg.Go(func() {
			for j := range 4 {
				s, err := TakeSnapshot(dir, nil)
				if err != nil {
					t.Error(err)
				}
				shas[4*i+j] = s.SHA
			}
		})
	}
	wg.Wait()
	if same := slices.Compact(shas); len(same) != 1 {
		t.Errorf("not the same: %v", same)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", "tmp_*")); len(left) > 0 {
		t.Errorf("left over: %v", left)
	}
	git("fsck", "--strict")
}
