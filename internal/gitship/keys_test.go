package gitship

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/dataset"
)

// newKey is a fresh private key as openssl genpkey writes one. The start of
// each is the same: it says what kind of key follows.
func newKey(t *testing.T) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return pemOf(t, k)
}

func pemOf(t *testing.T, key any) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// googleKey is key in the file Google gives out for a service account.
func googleKey(t *testing.T, key string) string {
	t.Helper()
	b, err := json.MarshalIndent(map[string]string{"type": "service_account", "project_id": "webapp", "private_key": key}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestASnapshotWithANewPrivateKeyIsRefused(t *testing.T) {
	one, two := newKey(t), newKey(t)
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	small := pemOf(t, k)
	packed := func(s string) string { return "data:\n  key: " + base64.StdEncoding.EncodeToString([]byte(s)) + "\n" }
	const about = "assertTrue(s.startsWith(\"-----BEGIN PRIVATE KEY-----\"));\n"
	type files = map[string]string
	for name, c := range map[string]struct {
		head, now files
		git       []string // run after now is written
		ex        []string
		refused   []string // the files named, none: it is taken
	}{
		"PEM":                        {now: files{"notes.txt": "the key:\n" + one}, refused: []string{"notes.txt"}},
		"a short key":                {now: files{"notes.txt": small}, refused: []string{"notes.txt"}},
		"Google's JSON":              {now: files{"prod.json": googleKey(t, one)}, refused: []string{"prod.json"}},
		"in a folder, several":       {now: files{"b/x": one, "a/y.json": googleKey(t, two), "c": "c"}, refused: []string{"a/y.json, b/x"}},
		"staged":                     {now: files{"notes.txt": one}, git: []string{"add", "notes.txt"}, refused: []string{"notes.txt"}},
		"a versioned file, edited":   {head: files{"conf.py": "KEY = ''\n"}, now: files{"conf.py": "KEY = '''" + one + "'''\n"}, refused: []string{"conf.py"}},
		"another key than committed": {head: files{"dev.pem": one}, now: files{"dev.pem": two}, refused: []string{"dev.pem"}},
		"a second key beside one":    {head: files{"dev.pem": one}, now: files{"dev.pem": one + two}, refused: []string{"dev.pem"}},
		"committed, but excluded":    {head: files{"prod.pem": one}, now: files{"copy.txt": "a copy:\n" + one}, ex: []string{"prod.pem"}, refused: []string{"copy.txt"}},

		"in Base64":               {now: files{"secret.yaml": packed(one)}, refused: []string{"secret.yaml"}},
		"Google's JSON in Base64": {now: files{"prod.txt": packed(googleKey(t, one))}, refused: []string{"prod.txt"}},

		"committed in Base64":             {head: files{"dev.yaml": packed(one)}, now: files{"dev.yaml": "# new\n" + packed(one), "dev.pem": one}},
		"committed, now in Base64":        {head: files{"dev.pem": one}, now: files{"dev.yaml": packed(one)}},
		"a test about keys":               {head: files{"KeyTest.java": about}, now: files{"KeyTest.java": about + "void shouldRejectCertificatesIssuedByAnUnknownAuthority() {}\n"}},
		"committed":                       {head: files{"dev.pem": one, "dev.json": googleKey(t, two)}, now: files{"a.txt": "new"}},
		"committed, and edited around it": {head: files{"dev.pem": "old\n" + one}, now: files{"dev.pem": "new\n" + strings.ReplaceAll(one, "\n", "\r\n")}},
		"committed, and moved":            {head: files{"dev.pem": one}, now: files{"test/dev.txt": "moved\n" + one}, git: []string{"rm", "-qf", "dev.pem"}},
		"committed, now in JSON":          {head: files{"dev.pem": one}, now: files{"dev.json": googleKey(t, one)}},
		"ignored":                         {head: files{".gitignore": "*.pem\n"}, now: files{"prod.pem": one}},
		"excluded":                        {now: files{"prod.pem": one}, ex: []string{"prod.pem"}},
		"words about a key":               {now: files{"README.md": "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBg...\n-----END PRIVATE KEY-----\n"}},
		"no text":                         {now: files{"tool.bin": "\x7fELF\x00" + one}},
		"too big":                         {now: files{"dump.sql": strings.Repeat("x\n", dataset.MaxSearched/2) + one}},
	} {
		t.Run(name, func(t *testing.T) {
			if c.head == nil {
				c.head = files{}
			}
			c.head["kept.txt"] = "kept\n"
			dir, git, put := excludeRepo(t, c.head)
			for n, b := range c.now {
				put(n, b)
			}
			if c.git != nil {
				git(c.git...)
			}
			var ex Excludes
			if c.ex != nil {
				ex = Excludes{{File: "takt.yml", Patterns: c.ex}}
			}
			_, err := TakeSnapshot(dir, ex)
			refusedFor(t, err, c.refused, one, two, small)
		})
	}

	t.Run("before the first commit", func(t *testing.T) {
		dir, git, put := excludeRepo(t, map[string]string{"a.txt": "a"})
		git("update-ref", "-d", "HEAD")
		if _, err := TakeSnapshot(dir, nil); err != nil {
			t.Fatal(err)
		}
		put("prod.json", googleKey(t, one))
		_, err := TakeSnapshot(dir, nil)
		refusedFor(t, err, []string{"prod.json"}, one)
	})
}

// A key that a merge, a cherry-pick or a rebase brings in is committed, on
// another branch. One in a commit that was undone may be a real one.
func TestAKeyThatIsComingInIsKnown(t *testing.T) {
	key := newKey(t)
	// edit stops a rebase after side's commit, for a change to it.
	edit := func(git func(...string) string) {
		t.Setenv("GIT_SEQUENCE_EDITOR", "sed -i.bak s/^pick/edit/")
		git("checkout", "-q", "side")
		git("rebase", "-q", "-i", "HEAD~1")
	}
	for name, c := range map[string]struct {
		do      func(git func(...string) string, stops func(...string))
		refused []string
	}{
		"merge":       {do: func(_ func(...string) string, stops func(...string)) { stops("merge", "side") }},
		"cherry-pick": {do: func(_ func(...string) string, stops func(...string)) { stops("cherry-pick", "side") }},
		"rebase": {do: func(git func(...string) string, stops func(...string)) {
			git("checkout", "-q", "side")
			stops("rebase", "-")
		}},
		"rebase, resolved": {do: func(git func(...string) string, stops func(...string)) {
			git("checkout", "-q", "side")
			stops("rebase", "-")
			git("add", "a.txt")
		}},
		"rebase with patches": {do: func(git func(...string) string, stops func(...string)) {
			git("checkout", "-q", "side")
			stops("rebase", "--apply", "-")
		}},
		"an edit in a rebase, with a conflict": {do: func(git func(...string) string, stops func(...string)) {
			git("checkout", "-q", "side")
			t.Setenv("GIT_SEQUENCE_EDITOR", "sed -i.bak s/^pick/edit/")
			stops("rebase", "-i", "-")
		}},
		// Whoever takes a key out of a commit has it in a new file then.
		"merge, taken out": {do: func(git func(...string) string, stops func(...string)) {
			stops("merge", "side")
			git("rm", "-q", "--cached", "test/dev.pem")
		}, refused: []string{"test/dev.pem"}},
		"cherry-pick, taken out": {do: func(git func(...string) string, stops func(...string)) {
			stops("cherry-pick", "side")
			git("rm", "-q", "--cached", "test/dev.pem")
		}, refused: []string{"test/dev.pem"}},
		"rebase, reset": {do: func(git func(...string) string, stops func(...string)) {
			git("checkout", "-q", "side")
			stops("rebase", "-")
			git("reset", "-q")
		}, refused: []string{"test/dev.pem"}},
		"rebase, committed and undone": {do: func(git func(...string) string, stops func(...string)) {
			git("checkout", "-q", "side")
			stops("rebase", "-")
			git("add", "a.txt")
			git("commit", "-qm", "resolved")
			git("reset", "-q", "--soft", "HEAD~1")
		}, refused: []string{"test/dev.pem"}},
		"rebase, committed and undone on a new branch": {do: func(git func(...string) string, stops func(...string)) {
			git("checkout", "-q", "side")
			stops("rebase", "-")
			git("add", "a.txt")
			git("commit", "-qm", "resolved")
			git("reset", "-q", "--soft", "HEAD~1")
			git("checkout", "-q", "-b", "tmp")
		}, refused: []string{"test/dev.pem"}},
		"an edit in a rebase, undone": {do: func(git func(...string) string, _ func(...string)) {
			edit(git)
			git("reset", "-q", "HEAD~1")
		}, refused: []string{"test/dev.pem"}},
		"an edit in a rebase, undone and staged": {do: func(git func(...string) string, _ func(...string)) {
			edit(git)
			git("reset", "-q", "HEAD~1")
			git("add", "-A")
		}, refused: []string{"test/dev.pem"}},
		"an edit in a rebase, undone with the index left": {do: func(git func(...string) string, _ func(...string)) {
			edit(git)
			git("reset", "-q", "--soft", "HEAD~1")
		}, refused: []string{"test/dev.pem"}},
		"an edit in a rebase, undone and split": {do: func(git func(...string) string, _ func(...string)) {
			edit(git)
			git("reset", "-q", "--soft", "HEAD~1")
			git("commit", "-qm", "a part", "a.txt")
		}, refused: []string{"test/dev.pem"}},
		"undone": {do: func(git func(...string) string, _ func(...string)) {
			git("checkout", "-q", "side")
			git("reset", "-q", "--soft", "HEAD~1")
		}, refused: []string{"test/dev.pem"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir, git, put := excludeRepo(t, map[string]string{"a.txt": "a\n"})
			git("checkout", "-qb", "side")
			put("test/dev.pem", key)
			put("a.txt", "side\n")
			git("add", "-A")
			git("commit", "-qm", "side")
			git("checkout", "-q", "-")
			put("a.txt", "main\n")
			git("commit", "-qam", "main")
			c.do(git, func(args ...string) { t.Helper(); conflicts(t, dir, args...) })
			if _, err := os.Stat(filepath.Join(dir, "test", "dev.pem")); err != nil {
				t.Fatal(err)
			}
			_, err := TakeSnapshot(dir, nil)
			refusedFor(t, err, c.refused, key)
			if c.refused == nil {
				// Another one beside it isn't.
				put("prod.pem", newKey(t))
				_, err = TakeSnapshot(dir, nil)
				refusedFor(t, err, []string{"prod.pem"}, key)
			}
		})
	}
}

// conflicts runs a git command that ends in a conflict.
func conflicts(t *testing.T, dir string, args ...string) {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "CONFLICT") {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// Git doesn't always put a key where the commit has it, stops more than once,
// and picks commits whose key someone has taken out before.
func TestAKeyThatIsComingInIsKnownWhereverGitIs(t *testing.T) {
	t.Setenv("GIT_EDITOR", "true")
	key := newKey(t)
	type repo struct {
		git   func(...string) string
		put   func(name, body string)
		stops func(...string)
	}
	// commit commits files, by name and content, on the branch that is out.
	commit := func(r repo, subject string, files ...string) {
		for i := 0; i < len(files); i += 2 {
			r.put(files[i], files[i+1])
		}
		r.git("add", "-A")
		r.git("commit", "-qm", subject)
	}
	// moved has test/ as tests/ on the branch main, and side adds a key to test/.
	moved := func(r repo) {
		commit(r, "tests", "test/a.txt", "one\n", "test/b.txt", "two\n")
		r.git("checkout", "-qb", "side")
		commit(r, "key", "test/dev.pem", key)
		r.git("checkout", "-q", "main")
		r.git("mv", "test", "tests")
		commit(r, "moved")
	}
	// apart has a commit with a key on side, then b.txt, then one that is in
	// conflict with main, and stops for an edit of the first.
	apart := func(r repo) {
		r.git("checkout", "-qb", "side")
		commit(r, "key", "dev.pem", key, "part.txt", "part\n")
		commit(r, "b", "b.txt", "b\n")
		commit(r, "side", "a.txt", "side\n")
		r.git("checkout", "-q", "main")
		commit(r, "main", "a.txt", "main\n")
		r.git("checkout", "-q", "side")
		r.git("-c", "sequence.editor=sed -i.bak 1s/^pick/edit/", "rebase", "-q", "-i", "main")
		r.git("reset", "-q", "HEAD~1")
	}
	squashed := func(how string) func(repo) {
		return func(r repo) {
			commit(r, "one", "a.txt", "one\n")
			commit(r, "two", "a.txt", "two\n")
			commit(r, how+"! one", "a.txt", "three\n", "dev.pem", key)
			r.stops("-c", "sequence.editor=true", "rebase", "-i", "--autosquash", "HEAD~3")
		}
	}
	for name, c := range map[string]struct {
		do      func(repo)
		ex      []string
		refused []string
	}{
		"merge into a renamed folder": {do: func(r repo) { moved(r); r.stops("merge", "side") }},
		"merge into a renamed folder, resolved": {do: func(r repo) {
			moved(r)
			r.stops("merge", "side")
			r.git("add", "-A")
		}},
		"cherry-pick into a renamed folder": {do: func(r repo) { moved(r); r.stops("cherry-pick", "side") }},
		"rebase onto a renamed folder": {do: func(r repo) {
			moved(r)
			r.git("checkout", "-q", "side")
			r.stops("rebase", "main")
		}},
		"fixup":  {do: squashed("fixup")},
		"squash": {do: squashed("squash")},
		"the second conflict, the first one committed by hand": {do: func(r repo) {
			r.git("checkout", "-qb", "side")
			commit(r, "one", "a.txt", "side\n")
			commit(r, "two", "b.txt", "side\n", "dev.pem", key)
			r.git("checkout", "-q", "main")
			commit(r, "main", "a.txt", "main\n", "b.txt", "main\n")
			r.git("checkout", "-q", "side")
			r.stops("rebase", "main")
			commit(r, "one, by hand")
			r.stops("rebase", "--continue")
		}},
		// The commit in conflict has the key too, but doesn't bring it in.
		"taken out of an earlier commit, which was split": {do: func(r repo) {
			apart(r)
			r.git("add", "part.txt")
			r.git("commit", "-qm", "part")
			r.stops("rebase", "--continue")
			r.git("add", "-A")
		}, refused: []string{"dev.pem"}},
		"taken out of an earlier commit, which is gone": {do: func(r repo) {
			apart(r)
			r.stops("rebase", "--continue")
			r.git("add", "-A")
		}, refused: []string{"dev.pem"}},
		"taken out, and staged in a file that stays here": {do: func(r repo) {
			moved(r)
			r.stops("merge", "side")
			r.git("rm", "-qf", "--cached", "tests/dev.pem")
			r.put("prod.pem", "live\n"+key)
			r.git("add", "prod.pem")
		}, ex: []string{"prod.pem"}, refused: []string{"tests/dev.pem"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir, git, put := excludeRepo(t, map[string]string{"a.txt": "a\n"})
			git("branch", "-qM", "main")
			c.do(repo{git, put, func(args ...string) { t.Helper(); conflicts(t, dir, args...) }})
			_, err := TakeSnapshot(dir, Excludes{{File: "takt.yml", Patterns: append([]string{"none"}, c.ex...)}})
			refusedFor(t, err, c.refused, key)
			if c.refused == nil {
				put("prod.pem", newKey(t))
				_, err = TakeSnapshot(dir, nil)
				refusedFor(t, err, []string{"prod.pem"}, key)
			}
		})
	}
}

// refusedFor checks that err names files, says what an agent needs to know,
// and holds nothing of keys. With no files, there must be none.
func refusedFor(t *testing.T, err error, files []string, keys ...string) {
	t.Helper()
	if len(files) == 0 {
		if err != nil {
			t.Errorf("refused: %v", err)
		}
		return
	}
	if err == nil {
		t.Fatal("the snapshot was taken")
	}
	for _, want := range append(files, "nothing was sent and no job starts", "Never commit a real key", ".gitignore", "Only a key that was made for tests") {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q isn't in: %v", want, err)
		}
	}
	for _, k := range keys {
		for _, line := range strings.Split(k, "\n") {
			if line != "" && strings.Contains(err.Error(), line) {
				t.Errorf("the message holds a line of the key: %v", err)
			}
		}
	}
}

// What a refused snapshot had git store is gone again, and what a taken one
// did is where git looks for it: loose, in a pack (a big file) and from a
// linked worktree.
func TestARefusedSnapshotLeavesNoKeyBehind(t *testing.T) {
	dir, git, put := excludeRepo(t, map[string]string{"a.txt": "a"})
	git("config", "core.bigFileThreshold", "100k")
	linked := filepath.Join(t.TempDir(), "linked")
	git("worktree", "add", "-q", "--detach", linked)
	objects := func() string { return git("cat-file", "--batch-all-objects", "--batch", "--unordered") }
	leftovers := func() {
		t.Helper()
		if left, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", "tmp_*")); len(left) > 0 {
			t.Errorf("left over: %v", left)
		}
	}
	key := newKey(t)
	for _, root := range []string{dir, linked} {
		if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte(key), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := TakeSnapshot(root, nil)
		refusedFor(t, err, []string{"notes.txt"}, key)
		if strings.Contains(objects(), "PRIVATE KEY") {
			t.Errorf("%s: git still has the key", root)
		}
		leftovers()
		if err := os.Remove(filepath.Join(root, "notes.txt")); err != nil {
			t.Fatal(err)
		}
	}

	big := strings.Repeat("0123456789abcdef\n", 20_000)
	put("big.txt", big)
	put("small.txt", "small\n")
	s, err := TakeSnapshot(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	leftovers()
	if packs, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", "pack", "*.pack")); len(packs) == 0 {
		t.Error("the big file isn't in a pack: this test doesn't test what it says")
	}
	bare := filepath.Join(t.TempDir(), "bare.git")
	if err := PushSnapshot(dir, bare, "refs/takt/snap-1", s.SHA); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"big.txt": strings.TrimSpace(big), "small.txt": "small"} {
		if got := git("--git-dir", bare, "show", "refs/takt/snap-1:"+name); got != want {
			t.Errorf("%s arrived with %d bytes, want %d", name, len(got), len(want))
		}
	}
	git("fsck", "--strict")
}
