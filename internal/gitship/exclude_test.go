package gitship

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestExcludePatternsReadLikeGitignore(t *testing.T) {
	for _, c := range []struct{ patterns, paths, want string }{
		{"prod.json", "prod.json a/prod.json dev.json", "prod.json a/prod.json"},
		{"/prod.json", "prod.json a/prod.json", "prod.json"},
		{"config/prod.json", "config/prod.json a/config/prod.json", "config/prod.json"},
		{"config/prod/", "config/prod/x config/prod/y/z config/prod.json", "config/prod/x config/prod/y/z"},
		{"google*.json !google.dev.json", "google.json google.beta.json google.dev.json", "google.json google.beta.json"},
		{"config/prod.json", "Config/PROD.json", "Config/PROD.json"},
		{"#keys", "#keys keys", "#keys"},
		{"secrets/ !secrets/dev.json", "secrets/dev.json secrets/prod.json", "secrets/dev.json secrets/prod.json"},
		{"**/keys/*.pem", "keys/a.pem x/y/keys/b.pem c.pem", "keys/a.pem x/y/keys/b.pem"},
	} {
		got, _, err := Excludes{{File: "takt.yml", Patterns: strings.Fields(c.patterns)}}.Match(strings.Fields(c.paths))
		var hit []string
		for _, p := range strings.Fields(c.paths) {
			if got[p] {
				hit = append(hit, p)
			}
		}
		if err != nil || strings.Join(hit, " ") != c.want {
			t.Errorf("%s: %v (%v), want %s", c.patterns, hit, err, c.want)
		}
	}
	// A submodule's files under the list of the repository it is in.
	got, used, err := Excludes{{File: "takt.yml", Prefix: "vendor/lib", Patterns: []string{"vendor/lib/keys/", "vendor/lib/none"}}}.Match([]string{"keys/a", "lib.c"})
	if err != nil || !got["keys/a"] || got["lib.c"] || len(used) != 1 {
		t.Errorf("submodule: %v %v %v", got, used, err)
	}
}

// An entry that is a file's name matches that file, whatever is in the name,
// in any case and in either Unicode form.
func TestExcludeMatchesAPlainName(t *testing.T) {
	const nfc, nfd = "schl\u00fcssel.json", "schlu\u0308ssel.json"
	for _, c := range []struct{ pattern, path string }{
		{nfc, "SCHL\u00dcSSEL.json"},
		{nfc, nfd},
		{nfd, nfc},
		{nfd, "a/SCHLU\u0308SSEL.JSON"},
		{"\u0130.pem", "I\u0307.pem"},
		{"app/[env]/keys.json", "app/[env]/keys.json"},
		{"/app/[Env]/", "app/[env]/x/keys.json"},
		{"[id].pem", "keys/[ID].pem"},
		{"what?.json", "what?.json"},
		{"a*b.json", "a*b.json"},
		{"#keys", "a/#keys"},
		{"prod.json ", "prod.json "},
		{"prod.json  ", "prod.json  "},
		{"prod.json ", "prod.json"},
		{" prod.json", " prod.json"},
		{" prod.json", "prod.json"},
		{"my keys.json", "my keys.json"},
		{"?prod.json", "!prod.json"},
	} {
		got, used, err := Excludes{{File: "takt.yml", Patterns: []string{c.pattern}}}.Match([]string{c.path, "other"})
		if err != nil || !got[c.path] || got["other"] || len(used) != 1 {
			t.Errorf("%q leaves %q in: %v %v", c.pattern, c.path, got, err)
		}
	}
	// It still reads as a pattern, and ! takes back a plain name too.
	got, _, err := Excludes{{File: "takt.yml", Patterns: []string{"app/[ab]/k", "app/[x]/", "!app/[x]/"}}}.Match([]string{"app/a/k", "app/[x]/k"})
	if err != nil || !got["app/a/k"] || got["app/[x]/k"] {
		t.Errorf("%v %v", got, err)
	}
	// Names that differ in case only, one of them a folder's: both are looked at.
	got, _, err = Excludes{{File: "takt.yml", Patterns: []string{"prod.json"}}}.Match([]string{"Config", "config/prod.json", "Prod.json", "prod.json", "prod.json/a"})
	if want := map[string]bool{"config/prod.json": true, "Prod.json": true, "prod.json": true, "prod.json/a": true}; err != nil || !maps.Equal(got, want) {
		t.Errorf("%v %v, want %v", got, err, want)
	}
}

// Another list is another store, and one with any list is never the store
// of the whole project, however long the folder's name is.
func TestStoreIDStaysAValidRepoID(t *testing.T) {
	one, two := Excludes{{Patterns: []string{"prod.json"}}}, Excludes{{Patterns: []string{"*.p12"}}}
	for _, n := range []int{1, 109, 110, 119} { // RepoID adds 9 characters, at most 128 in all
		id := strings.Repeat("a", n) + "-0123abcd"
		a, b := one.StoreID(id), two.StoreID(id)
		if !ValidRepoID.MatchString(id) || !ValidRepoID.MatchString(a) || !ValidRepoID.MatchString(b) || a == b || a == id {
			t.Errorf("%d characters: %s, %s", n, a, b)
		}
		if other := one.StoreID("b" + id[1:]); other == a {
			t.Errorf("%d characters: two repositories share %s", n, a)
		}
	}
	if id := (Excludes{}).StoreID("webapp-0123abcd"); id != "webapp-0123abcd" {
		t.Errorf("without a list: %s", id)
	}
}

// After a snapshot under a list, one of the whole project is refused,
// whatever the length of the folder's name, and other projects aren't.
func TestClaimStore(t *testing.T) {
	ex := Excludes{{Patterns: []string{"prod.json"}}}
	for _, n := range []int{6, 119} {
		dir, id := t.TempDir(), strings.Repeat("a", n)+"-0123abcd"
		if err := ClaimStore(dir, id); err != nil {
			t.Fatalf("before any list: %v", err)
		}
		for range 2 {
			if err := ClaimStore(dir, ex.StoreID(id)); err != nil {
				t.Fatal(err)
			}
		}
		if err := ClaimStore(dir, id); err == nil || !strings.Contains(err.Error(), "exclude") {
			t.Errorf("%d characters: the whole project was taken: %v", n, err)
		}
		if err := ClaimStore(dir, "b"+id[1:]); err != nil {
			t.Errorf("%d characters: another project: %v", n, err)
		}
	}
}

// The stores that may hold what the list keeps out: the whole project's and
// those of other lists, not this list's own, nor another project's.
func TestOtherStores(t *testing.T) {
	one, two := Excludes{{Patterns: []string{"prod.json"}}}, Excludes{{Patterns: []string{"*.p12"}}}
	for _, n := range []int{6, 119} {
		dir, id := t.TempDir(), strings.Repeat("a", n)+"-0123abcd"
		for _, name := range []string{id + ".git", one.StoreID(id) + ".git", two.StoreID(id) + ".git", id[1:] + "2.git", "b" + id[1:] + ".git", id + ".bak"} {
			if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		_ = os.WriteFile(filepath.Join(dir, id+".git.lock"), nil, 0o644)
		got := OtherStores(dir, one.StoreID(id))
		want := []string{filepath.Join(dir, id+".git"), filepath.Join(dir, two.StoreID(id)+".git")}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%d characters: %v, want %v", n, got, want)
		}
		if got := OtherStores(dir, id); len(got) > 0 {
			t.Errorf("without a list: %v", got)
		}
	}
}

func TestOldCopyLineCanBePasted(t *testing.T) {
	unix := oldCopyLine(false, "laptop", "/srv/it's here/a.git", "/srv/b")
	if want := `laptop still holds this project as it was sent under another exclude list or none: /srv/it's here/a.git. When none of its jobs run: rm -rf '/srv/it'\''s here/a.git' '/srv/b'`; unix != want {
		t.Errorf("%s", unix)
	}
	windows := oldCopyLine(true, "win-pc", `C:\it's\a.git`, `C:\b`)
	if want := `Remove-Item -Recurse -Force 'C:\it''s\a.git', 'C:\b'`; !strings.HasSuffix(windows, want) {
		t.Errorf("%s", windows)
	}
}

func excludeRepo(t *testing.T, files map[string]string) (dir string, git func(...string) string, put func(name, body string)) {
	t.Helper()
	dir = t.TempDir()
	git = func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	put = func(name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	for n, b := range files {
		put(n, b)
	}
	git("add", "-A")
	git("commit", "-qm", "one")
	return dir, git, put
}

func TestASnapshotUnderExcludeIsItsTreeAlone(t *testing.T) {
	dir, git, put := excludeRepo(t, map[string]string{"prod.json": "secret", "a.txt": "a"})
	ex := Excludes{{File: "takt.yml", Patterns: []string{"prod.json"}}}
	s, err := TakeSnapshot(dir, ex)
	if err != nil {
		t.Fatal(err)
	}
	if files := git("ls-tree", "-r", "--name-only", s.SHA); files != "a.txt" || !slices.Equal(s.Left, []string{"prod.json"}) {
		t.Fatalf("holds %q, left %v", files, s.Left)
	}
	if parents := git("rev-list", "--parents", "-n1", s.SHA); parents != s.SHA {
		t.Fatalf("has a history: %s", parents)
	}
	if status := git("status", "--porcelain"); status != "" {
		t.Fatalf("the checkout changed: %s", status)
	}
	// The same files are the same commit, so identical jobs share a run.
	put("prod.json", "another secret")
	if again, err := TakeSnapshot(dir, ex); err != nil || again.SHA != s.SHA {
		t.Fatalf("%v %v, want %s", again, err, s.SHA)
	}
}

func TestExcludedContentUnderAnotherNameStopsTheSnapshot(t *testing.T) {
	ex := Excludes{{File: "takt.yml", Patterns: []string{"prod.json"}}}
	dir, git, put := excludeRepo(t, map[string]string{"prod.json": "secret", "empty": "", "a.txt": "a"})
	put("copy.json", "secret")
	if _, err := TakeSnapshot(dir, ex); err == nil || !strings.Contains(err.Error(), "copy.json") {
		t.Errorf("a copy went along: %v", err)
	}
	_ = os.Remove(filepath.Join(dir, "copy.json"))
	put("prod.json", "a newer secret")
	put("copy.json", "secret")
	if _, err := TakeSnapshot(dir, ex); err == nil || !strings.Contains(err.Error(), "copy.json") {
		t.Errorf("a copy of the last commit's went along: %v", err)
	}
	_ = os.Remove(filepath.Join(dir, "copy.json"))
	put("prod.json", "secret")
	git("mv", "prod.json", "live.json")
	if _, err := TakeSnapshot(dir, ex); err == nil || !strings.Contains(err.Error(), "live.json") {
		t.Errorf("a renamed file went along: %v", err)
	}
	git("mv", "live.json", "prod.json")
	put("prod.json", "")
	if _, err := TakeSnapshot(dir, ex); err != nil {
		t.Errorf("two empty files: %v", err)
	}
}

// A copy of an older version is one too, however many commits ago it was,
// also in a merge that made it, and after the file moved.
func TestAnExcludedFilesPastUnderAnotherNameStopsTheSnapshot(t *testing.T) {
	ex := Excludes{{File: "takt.yml", Patterns: []string{"/prod.json", "*.pem"}}}
	stops := func(dir, file string) {
		t.Helper()
		if _, err := TakeSnapshot(dir, ex); err == nil || !strings.Contains(err.Error(), file) {
			t.Errorf("%s went along: %v", file, err)
		}
	}
	dir, git, put := excludeRepo(t, map[string]string{"prod.json": "secret one", "a.txt": "a", "keys/a.pem": "{}\n"})
	put("prod.json.bak", "secret one")
	put("prod.json", "secret two")
	stops(dir, "prod.json.bak")
	git("add", "-A")
	git("commit", "-qm", "two")
	stops(dir, "prod.json.bak")
	put("prod.json", "secret three")
	git("commit", "-qam", "three")
	stops(dir, "prod.json.bak")
	git("rm", "-q", "prod.json.bak")
	// {} was a stand-in, not a secret.
	put("keys/a.pem", "secret key")
	put("empty.json", "{}\n")
	git("add", "-A")
	git("commit", "-qm", "four")
	if _, err := TakeSnapshot(dir, ex); err != nil {
		t.Error(err)
	}
	// It moved, and commits came after.
	git("mv", "prod.json", "live.json")
	git("commit", "-qm", "five")
	put("a.txt", "b")
	git("commit", "-qam", "six")
	stops(dir, "live.json")

	// Among more files than git is asked about one by one.
	dir, git, put = excludeRepo(t, map[string]string{"prod.json": "secret one", "a.txt": "a"})
	for i := range 40 {
		put(fmt.Sprintf("keys/%d/%d.pem", i%4, i), fmt.Sprint("key ", i))
	}
	git("add", "-A")
	git("commit", "-qm", "keys")
	put("keys/3/39.pem", "newer")
	put("keys.txt", "key 39")
	git("add", "-A")
	git("commit", "-qm", "newer")
	stops(dir, "keys.txt")

	// What a merge made of two sides, and nobody else ever had.
	dir, git, put = excludeRepo(t, map[string]string{"prod.json": "secret\n"})
	main := git("symbolic-ref", "--short", "HEAD")
	git("checkout", "-qb", "side")
	put("prod.json", "secret side\n")
	git("commit", "-qam", "side")
	git("checkout", "-q", main)
	put("prod.json", "secret main\n")
	git("commit", "-qam", "main")
	git("merge", "-q", "-s", "ours", "--no-commit", "side")
	put("prod.json", "secret merged\n")
	git("commit", "-qam", "merge")
	put("prod.json", "secret after\n")
	put("old.json", "secret merged\n")
	git("add", "-A")
	git("commit", "-qm", "after")
	stops(dir, "old.json")

	// What only a side branch had, and its merge threw away.
	dir, git, put = excludeRepo(t, map[string]string{"prod.json": "secret\n"})
	main = git("symbolic-ref", "--short", "HEAD")
	git("checkout", "-qb", "side")
	put("prod.json", "secret side\n")
	git("commit", "-qam", "side")
	git("checkout", "-q", main)
	put("a.txt", "a")
	git("add", "-A")
	git("commit", "-qm", "main")
	git("merge", "-q", "-s", "ours", "-m", "merge", "side")
	put("prod.json.bak", "secret side\n")
	stops(dir, "prod.json.bak")
}

// It is found wherever the file was, and however the list names it.
func TestAnExcludedFilesPastIsFoundUnderAnyPattern(t *testing.T) {
	const was = "android/app/prod/google-services.json"
	for _, p := range []string{was, "/" + was, "google-services.json", "*google-services*.json*", "**/prod/", "prod/", "android/", "android/**/*.json", "Android/App/Prod/Google-Services.json", "GOOGLE-SERVICES.JSON"} {
		t.Run(p, func(t *testing.T) {
			t.Parallel()
			dir, git, _ := excludeRepo(t, map[string]string{was: "secret", "a.txt": "a"})
			_ = os.MkdirAll(filepath.Join(dir, "cfg"), 0o755)
			git("mv", was, "cfg/android-prod.txt")
			git("commit", "-qm", "moved")
			git("commit", "-q", "--allow-empty", "-m", "later")
			_, err := TakeSnapshot(dir, Excludes{{File: "takt.yml", Patterns: []string{p}}})
			if err == nil || !strings.Contains(err.Error(), "cfg/android-prod.txt has the content that "+was+" had") {
				t.Errorf("it went along: %v", err)
			}
		})
	}
	t.Run("from the repository around it", func(t *testing.T) {
		dir, git, _ := excludeRepo(t, map[string]string{"keys/live": "secret"})
		git("mv", "keys/live", "b.txt")
		git("commit", "-qm", "moved")
		ex := Excludes{{File: "takt.yml", Prefix: "vendor/lib", Patterns: []string{"vendor/*/keys/"}}}
		if _, err := TakeSnapshot(dir, ex); err == nil || !strings.Contains(err.Error(), "b.txt has the content that keys/live had") || strings.Contains(err.Error(), `"!`) {
			t.Errorf("%v", err)
		}
		ex[0].Patterns = append(ex[0].Patterns, "!vendor/lib/keys/live")
		if _, err := TakeSnapshot(dir, ex); err != nil {
			t.Error(err)
		}
	})
}

// Whichever commit of the clone had it: on another branch, in a stash, on a
// tag, or undone.
func TestAnExcludedFilesPastIsFoundInEveryCommit(t *testing.T) {
	ex := Excludes{{File: "takt.yml", Patterns: []string{"*.pem"}}}
	for name, leave := range map[string]func(git func(...string) string, main string){
		"another branch": func(git func(...string) string, main string) {
			git("commit", "-qm", "key")
			git("checkout", "-q", main)
		},
		"a remote's branch": func(git func(...string) string, main string) {
			git("commit", "-qm", "key")
			git("update-ref", "refs/remotes/origin/next", "HEAD")
			git("checkout", "-q", main)
			git("branch", "-qD", "next")
		},
		"a stash": func(git func(...string) string, main string) { git("stash", "-q"); git("checkout", "-q", main) },
		"a new stash": func(git func(...string) string, main string) {
			git("reset", "-q")
			git("stash", "-qu")
			git("checkout", "-q", main)
		},
		"an older stash": func(git func(...string) string, main string) {
			git("stash", "-q")
			git("commit", "-q", "--allow-empty", "-m", "x")
			git("rm", "-q", "--cached", "a.txt")
			git("stash", "-q")
			git("checkout", "-q", main)
		},
		"a tag": func(git func(...string) string, main string) {
			git("commit", "-qm", "key")
			git("tag", "v1")
			git("checkout", "-q", main)
			git("branch", "-qD", "next")
			git("reflog", "expire", "--expire=now", "--all")
		},
		"an undone commit": func(git func(...string) string, main string) {
			git("commit", "-qm", "key")
			git("reset", "-q", "--hard", main)
		},
		"a merge under way, of what git pull <url> got": func(git func(...string) string, main string) {
			git("commit", "-qm", "key")
			git("rm", "-qr", "deep")
			git("commit", "-qm", "gone")
			next := git("rev-parse", "HEAD")
			git("checkout", "-q", main)
			git("branch", "-qD", "next")
			git("reflog", "expire", "--expire=now", "--all")
			git("merge", "-q", "--no-ff", "--no-commit", next)
		},
		"another branch, before the first commit here": func(git func(...string) string, main string) {
			git("commit", "-qm", "key")
			git("checkout", "-q", "--orphan", "fresh")
			git("rm", "-rqf", ".")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, git, put := excludeRepo(t, map[string]string{"a.txt": "a", ".gitignore": "x\n"})
			main := git("symbolic-ref", "--short", "HEAD")
			git("checkout", "-qb", "next")
			put("deep/er/live.pem", "secret")
			git("add", "-A")
			leave(git, main)
			if _, err := TakeSnapshot(dir, ex); err != nil {
				t.Fatal(err)
			}
			put("notes.txt", "secret")
			if _, err := TakeSnapshot(dir, ex); err == nil || !strings.Contains(err.Error(), "notes.txt has the content that deep/er/live.pem had") {
				t.Errorf("it went along: %v", err)
			}
		})
	}
}

// A copy that is no secret stops the project only until its list says so. The
// message names both files, and never says to exclude README.md. The entry that
// lets it go is for the project's owner, in the manual.
func TestAHarmlessCopyIsLetGoByName(t *testing.T) {
	take := func(dir string, patterns ...string) error {
		_, err := TakeSnapshot(dir, Excludes{{File: "webapp/takt.yml", Patterns: patterns}})
		return err
	}
	dir, git, put := excludeRepo(t, map[string]string{"README.md": "hello", "README.md.orig": "hello", "docs/a.md": "a", "docs/a.md.bak": "a", "prod/keys/note.txt": "note"})
	git("rm", "-q", "README.md.orig", "docs/a.md.bak")
	git("commit", "-qm", "gone")
	err := take(dir, "*.orig", "*.bak")
	if err == nil {
		t.Fatal("nothing was said")
	}
	for _, want := range []string{"README.md has the content that README.md.orig had", `"*.orig" in webapp/takt.yml`, "docs/a.md (docs/a.md.bak)", "move README.md out of this checkout, or give it a name that exclude keeps here", "Only if it is no secret, change something in README.md, an empty line is enough"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q isn't in: %v", want, err)
		}
	}
	for _, never := range []string{`"README.md"`, `"/README.md"`, "exclude it too", "exclude README.md", `"!`} {
		if strings.Contains(err.Error(), never) {
			t.Errorf("%q is in: %v", never, err)
		}
	}
	if err := take(dir, "*.orig", "*.bak", "!/README.md.orig", "!docs/a.md.bak"); err != nil {
		t.Errorf("the owner lets it go: %v", err)
	}
	// Such an entry lets only that file go, and only after the one that keeps it.
	if err := take(dir, "*.orig", "*.bak", "!/README.md.orig"); err == nil || !strings.Contains(err.Error(), "docs/a.md has") {
		t.Errorf("%v", err)
	}
	if err := take(dir, "!/README.md.orig", "!docs/a.md.bak", "*.orig", "*.bak"); err == nil {
		t.Error("an older entry lets it go")
	}
	// Git reads none below an excluded folder: the file stays, and what it
	// holds now does too, by any name. What it held may go.
	put("notes.txt", "note")
	for _, list := range [][]string{{"prod/"}, {"prod/", "!prod/keys/note.txt"}} {
		if err := take(dir, list...); err == nil || !strings.Contains(err.Error(), `notes.txt has the content of prod/keys/note.txt, and exclude ("prod/" in`) || strings.Contains(err.Error(), `"!`) {
			t.Errorf("%q: %v", list, err)
		}
	}
	put("prod/keys/note.txt", "a newer note")
	s, err := TakeSnapshot(dir, Excludes{{File: "takt.yml", Patterns: []string{"prod/", "!prod/keys/note.txt"}}})
	if err != nil || !slices.Equal(s.Left, []string{"prod/keys/note.txt"}) {
		t.Errorf("%v %v", s.Left, err)
	}
}

// An empty line is enough for takt, so the message speaks of one only when all
// the files it names have what an excluded file held before.
func TestNoMessageOffersAnEmptyLineForWhatAnExcludedFileHoldsNow(t *testing.T) {
	dir, git, put := excludeRepo(t, map[string]string{".gitignore": "/local.json\n", "prod.json": "changeme", "a.txt": "changeme"})
	put("prod.json", "a real secret")
	git("commit", "-qam", "real")
	says := func(when string, line bool, want ...string) {
		t.Helper()
		_, err := TakeSnapshot(dir, Excludes{{File: "takt.yml", Patterns: []string{"prod.json", "local.json"}}})
		if err == nil {
			t.Fatalf("%s: nothing was said", when)
		}
		for _, w := range append(want, "out of this checkout, or give it a name that exclude keeps here") {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: %q isn't in: %v", when, w, err)
			}
		}
		if strings.Contains(err.Error(), "empty line") != line || strings.Contains(err.Error(), "change something") != line || strings.Contains(err.Error(), `"!`) {
			t.Errorf("%s: it says %v", when, err)
		}
	}
	says("held before", true, "a.txt has the content that prod.json had in another commit")
	put("b.txt", "a real secret")
	says("one of two holds it now", false, "a.txt has the content that prod.json had in another commit", "The same goes for b.txt (prod.json)", "take it out of a.txt")
	put("a.txt", "a")
	says("holds it now", false, "b.txt has the content of prod.json", "take it out of b.txt")
	put("b.txt", "b")
	put("local.json", "another secret")
	put("c.txt", "another secret")
	says("git ignores it", false, "c.txt has the content of local.json", "take it out of c.txt")
}

// Whoever does what the message says sends no file that exclude names, wherever
// there is one: it speaks of no entry that would let one go, and what it says
// instead lets the job go.
func TestNoMessageOffersToSendAFileThatExcludeNames(t *testing.T) {
	const held, holds = "changeme", "a real secret"
	type repo struct {
		dir string
		git func(...string) string
		put func(name, body string)
	}
	// now puts name into the next commit.
	now := func(name string) func(*testing.T, repo) {
		return func(_ *testing.T, r repo) { r.put(name, holds) }
	}
	for name, c := range map[string]struct {
		was     string                 // held it once
		pattern string                 // names it
		then    func(*testing.T, repo) // before the next commit
		last    func(repo)             // after it
	}{
		"the file":                     {was: "prod.json", pattern: "prod.json", then: now("prod.json")},
		"the file, edited":             {was: "prod.json", pattern: "prod.json", last: func(r repo) { r.put("prod.json", holds) }},
		"in another case":              {was: "prod.json", pattern: "prod.json", then: now("Prod.json")},
		"below a folder":               {was: "prod/x.json", pattern: "prod/", then: now("prod/x.json")},
		"a folder by now":              {was: "prod", pattern: "prod", then: now("prod/key.json")},
		"a name that is a pattern too": {was: "[ab].json", pattern: "*.json", then: now("a.json")},
		"another file, in a folder":    {was: "prod.json", pattern: "prod.json", then: now("app/prod.json")},
		"none":                         {was: "prod.json", pattern: "prod.json"},
		"git ignores it by now": {was: "prod.json", pattern: "prod.json", then: func(_ *testing.T, r repo) {
			r.put(".gitignore", "/prod.json\n")
			r.put("prod.json", holds)
		}},
		"in a submodule by now": {was: "vendor/lib/prod.json", pattern: "prod.json", then: func(t *testing.T, r repo) {
			lib, _, _ := excludeRepo(t, map[string]string{"prod.json": holds})
			r.git("rm", "-rq", "--cached", "vendor/lib")
			_ = os.RemoveAll(filepath.Join(r.dir, "vendor"))
			r.git("-c", "protocol.file.allow=always", "submodule", "-q", "add", lib, "vendor/lib")
		}},
		"not in a sparse checkout": {was: "config/prod.json", pattern: "prod.json", then: now("config/prod.json"), last: func(r repo) {
			r.git("sparse-checkout", "set", "--no-cone", "/*", "!/config/")
		}},
		"on another branch only": {was: "prod.json", pattern: "prod.json", last: func(r repo) {
			r.git("checkout", "-qb", "other")
			r.put("prod.json", holds)
			r.git("add", "-A")
			r.git("commit", "-qm", "other")
			r.git("checkout", "-q", "-")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if strings.ContainsAny(c.was, "[") && runtime.GOOS == "windows" {
				t.Skip("git add reads it as a pattern there")
			}
			dir, git, put := excludeRepo(t, map[string]string{c.was: held, "example.txt": held, "a.txt": "a"})
			if err := os.Remove(filepath.Join(dir, c.was)); err != nil {
				t.Fatal(err)
			}
			r := repo{dir, git, put}
			if c.then != nil {
				c.then(t, r)
			}
			git("add", "-A")
			git("commit", "-q", "--allow-empty", "-m", "two")
			if c.last != nil {
				c.last(r)
			}
			take := func() (Snapshot, error) {
				return TakeSnapshot(dir, Excludes{{File: "webapp/takt.yml", Patterns: []string{c.pattern}}})
			}
			_, err := take()
			if err == nil || !strings.Contains(err.Error(), "example.txt has the content that "+c.was+" had in ") {
				t.Fatalf("%v", err)
			}
			if strings.Contains(err.Error(), "!") || !strings.Contains(err.Error(), "change something in example.txt, an empty line is enough") {
				t.Errorf("it says %v", err)
			}
			put("example.txt", held+"\n")
			s, err := take()
			if err != nil {
				t.Fatalf("as the message says: %v", err)
			}
			if got := git("grep", "-h", "-e", held, "-e", holds, s.SHA); strings.Contains(got, holds) {
				t.Errorf("the snapshot holds %s", got)
			}
		})
	}
}

// A file that exclude names and git ignores has no blob, and a copy of it
// stays here all the same.
func TestACopyOfAnIgnoredFileStopsTheSnapshot(t *testing.T) {
	big := strings.Repeat("0123456789abcdef\n", 1000)
	for name, c := range map[string]struct {
		file, holds, copy, pattern string
		goes                       bool
	}{
		"a copy":                          {file: "prod.json", holds: "secret", copy: "secret", pattern: "prod.json"},
		"in another case":                 {file: "Prod.json", holds: "secret", copy: "secret", pattern: "/prod.JSON"},
		"in a folder that git ignores":    {file: "data/a/1.txt", holds: "secret", copy: "secret", pattern: "data/"},
		"by a wildcard":                   {file: "data/a/1.txt", holds: "secret", copy: "secret", pattern: "**/[a-c]/?.txt"},
		"a big one":                       {file: "prod.json", holds: big + "secret", copy: big + "secret", pattern: "prod.json"},
		"of one size, and begins alike":   {file: "prod.json", holds: big + "secret", copy: big + "public", pattern: "prod.json", goes: true},
		"of one size":                     {file: "prod.json", holds: "secret", copy: "public", pattern: "prod.json", goes: true},
		"a stand-in":                      {file: "prod.json", holds: "{}\n", copy: "{}\n", pattern: "prod.json", goes: true},
		"ignored, and not on the list":    {file: "other.json", holds: "secret", copy: "secret", pattern: "prod.json", goes: true},
		"ignored, and let go by an entry": {file: "prod.json", holds: "secret", copy: "secret", pattern: "prod.json !prod.json", goes: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, _, put := excludeRepo(t, map[string]string{"a.txt": "a", ".gitignore": "/data/\n/*.json\n"})
			put(c.file, c.holds)
			put("notes.txt", c.copy)
			_, err := TakeSnapshot(dir, Excludes{{File: "takt.yml", Patterns: strings.Fields(c.pattern)}})
			if c.goes && err != nil || !c.goes && (err == nil || !strings.Contains(err.Error(), "notes.txt has the content of "+c.file+", and exclude")) {
				t.Errorf("%v", err)
			}
		})
	}
}

// One that nobody can read may be a copy of what is as big, and the message says
// what to do. It stops nothing else.
func TestAnIgnoredFileThatCantBeRead(t *testing.T) {
	dir, _, put := excludeRepo(t, map[string]string{"a.txt": "a", ".gitignore": "/data/\n"})
	put("data/x", "secret")
	if err := os.Chmod(filepath.Join(dir, "data", "x"), 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(filepath.Join(dir, "data", "x")); err == nil {
		f.Close()
		t.Skip("this user reads everything")
	}
	ex := Excludes{{File: "takt.yml", Patterns: []string{"data/"}}}
	put("notes.txt", "public")
	_, err := TakeSnapshot(dir, ex)
	if err == nil {
		t.Fatal("nothing was said")
	}
	for _, want := range []string{"whether notes.txt, which would be sent, is a copy of data/x", "Make data/x readable for you, or move it out of this checkout", "Only if notes.txt is no copy, add an empty line to it"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q isn't in: %v", want, err)
		}
	}
	put("notes.txt", "public\n")
	if _, err := TakeSnapshot(dir, ex); err != nil {
		t.Errorf("as the message says: %v", err)
	}
}

// What is passed over at a glance is nothing that git would find.
func TestMayNameMissesNothing(t *testing.T) {
	paths := []string{"prod.json", "a/Prod.JSON", "keys/a.pem", "x/y/keys/b.pem", "a/c", "a/b/c", "app/[env]/k", "app/e/k", "#keys", "!x", "my keys.json", "schl\u00fcssel", "SCHLU\u0308SSEL", "a*b", "a]b", "deep/er/est/z.txt"}
	for _, p := range []string{"prod.json", "/prod.json", "**/keys/*.pem", "a/**/c", "app/[env]/", "app/[e]/k", "#keys", `\#keys`, "?x", "my keys.json", "schl\u00fcssel", "Schl?ssel", "a*b", `a\*b`, "a[]]b", "*", "**", "deep/", "*.txt", "[ab]", "prod.json "} {
		for _, prefix := range []string{"", "vendor/Lib"} {
			e := Excludes{{File: "takt.yml", Prefix: prefix, Patterns: []string{path.Join(prefix, p)}}}
			named, err := e.names(paths)
			if err != nil {
				t.Fatal(err)
			}
			may := e.mayName(slices.Clone(paths))
			for f := range named {
				if !slices.Contains(may, f) {
					t.Errorf("%q in %q names %s", p, prefix, f)
				}
			}
		}
	}
	if may := (Excludes{{Patterns: []string{"prod.json", "!a.pem"}}}).mayName(slices.Clone(paths)); len(may) != 2 {
		t.Errorf("git is asked about %q", may)
	}
}

// {} and the like say nothing, in a file that stays as it is too.
func TestAStandInThatStaysStopsNothing(t *testing.T) {
	for _, body := range []string{"{}\n", "[]", " null\n", "\n"} {
		dir, _, put := excludeRepo(t, map[string]string{"prod/x.json": body, ".prettierrc": body, "a.txt": "a"})
		ex := Excludes{{File: "takt.yml", Patterns: []string{"prod/"}}}
		if s, err := TakeSnapshot(dir, ex); err != nil || len(s.Left) != 1 {
			t.Errorf("%q: %v %v", body, s.Left, err)
		}
		put("prod/x.json", "secret") // the last commit has it
		if _, err := TakeSnapshot(dir, ex); err != nil {
			t.Errorf("%q, edited: %v", body, err)
		}
		put("a.txt", "secret")
		if _, err := TakeSnapshot(dir, ex); err == nil {
			t.Error("a copy went along beside it")
		}
	}
}

// What a list lets go again is told, with the entry that does so.
func TestAnEntryThatLetsAFileGoIsTold(t *testing.T) {
	dir, _, _ := excludeRepo(t, map[string]string{".env": "a", ".env.example": "b", "prod.json": "c", "keys/a.pem": "d", "keys/dev.pem": "e", "other": "f"})
	for _, c := range []struct{ list, want string }{
		{".env* !.env.example", "[{.env.example !.env.example}]"},
		{"prod.json !/prod.json", "[{prod.json !/prod.json}]"},
		{"*.pem !keys/ !dev.pem !none", "[{keys/dev.pem !dev.pem}]"},
		{"prod.json !/prod.json /prod.json", "[]"},
		{"!prod.json", "[]"}, // nothing here keeps it
		{"keys/ !keys/a.pem", "[]"},
		{".env* *.json !.env* !/prod.json", "[{prod.json !/prod.json} {.env !.env*} {.env.example !.env*}]"}, // first its very path
	} {
		s, err := TakeSnapshot(dir, Excludes{{File: "takt.yml", Patterns: strings.Fields(c.list)}})
		if got := fmt.Sprint(s.Let); err != nil || got != c.want {
			t.Errorf("%s: %s %v, want %s", c.list, got, err, c.want)
		}
	}
}

// A clone that lacks files or folders of earlier commits asks its server for
// none: what it has is enough, or it says what to do.
func TestAnExcludedFilesPastInAFilteredClone(t *testing.T) {
	ex := Excludes{{File: "takt.yml", Patterns: []string{"*.pem"}}}
	from, git, _ := excludeRepo(t, map[string]string{"keys/live.pem": "secret", "a.txt": "a"})
	git("config", "uploadpack.allowFilter", "true")
	git("mv", "keys/live.pem", "notes.txt")
	git("commit", "-qm", "moved")
	clone := func(filter string) (string, func(...string) string) {
		dir := filepath.Join(t.TempDir(), "clone")
		git("clone", "-q", "--filter="+filter, "file://"+filepath.ToSlash(from), dir)
		return dir, func(args ...string) string { return git(append([]string{"-C", dir}, args...)...) }
	}
	lacks := func(in func(...string) string) string {
		return in("rev-list", "--objects", "--all", "--missing=print", "--no-object-names")
	}
	const had = "notes.txt has the content that keys/live.pem had"

	dir, in := clone("blob:none")
	before := lacks(in)
	if _, err := TakeSnapshot(dir, ex); err == nil || !strings.Contains(err.Error(), had) {
		t.Errorf("without old files: %v", err)
	}
	if after := lacks(in); after != before {
		t.Errorf("it fetched:\n%s\nnow lacks\n%s", before, after)
	}

	dir, in = clone("tree:0")
	before = lacks(in)
	if !strings.Contains(before, "?") {
		t.Fatal("the clone lacks nothing")
	}
	const fix = "git fetch --refetch --filter=blob:none"
	if _, err := TakeSnapshot(dir, ex); err == nil || !strings.Contains(err.Error(), fix) {
		t.Errorf("without old folders: %v", err)
	}
	if after := lacks(in); after != before {
		t.Errorf("it fetched:\n%s\nnow lacks\n%s", before, after)
	}
	in(strings.Fields(fix)[1:]...)
	if _, err := TakeSnapshot(dir, ex); err == nil || !strings.Contains(err.Error(), had) {
		t.Errorf("after %s: %v", fix, err)
	}
}

// A person's git may check signatures in git log and git show, and say what
// it found among the answers: a snapshot is taken all the same, with a list
// or without.
func TestSnapshotOfSignedCommits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("gpg is a shell script here")
	}
	dir, git, put := excludeRepo(t, map[string]string{"prod.json": "secret one", "a.txt": "a"})
	gpg := filepath.Join(t.TempDir(), "gpg")
	if err := os.WriteFile(gpg, []byte("#!/bin/sh\necho 'gpg: Good signature' >&2\necho '[GNUPG:] GOODSIG 0 t'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	head, msg, _ := strings.Cut(git("cat-file", "commit", "HEAD"), "\n\n")
	signed := filepath.Join(t.TempDir(), "commit")
	if err := os.WriteFile(signed, []byte(head+"\ngpgsig -----BEGIN PGP SIGNATURE-----\n \n iQ==\n -----END PGP SIGNATURE-----\n\n"+msg+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("reset", "-q", git("hash-object", "-t", "commit", "-w", signed))
	git("config", "gpg.program", gpg)
	git("config", "log.showSignature", "true")
	if out := git("log", "--format=%H"); !strings.Contains(out, "Good signature") {
		t.Fatalf("git checks no signature here: %s", out)
	}
	put("prod.json", "secret two")
	for _, ex := range []Excludes{nil, {{File: "takt.yml", Patterns: []string{"prod.json"}}}} {
		s, err := TakeSnapshot(dir, ex)
		if err != nil {
			t.Errorf("%v: %v", ex, err)
		} else if at, want := git("show", "--no-show-signature", "-s", "--format=%cI", s.SHA), git("show", "--no-show-signature", "-s", "--format=%cI", "HEAD"); at != want {
			t.Errorf("%v: dated %s, want %s", ex, at, want)
		}
	}
}

func TestASecondSnapshotUnderExcludeSendsWhatChanged(t *testing.T) {
	t.Setenv("GIT_CONFIG_PARAMETERS", "'gc.auto=0' 'maintenance.auto=false'") // nothing left running in the store
	big := noise(2 << 20)
	dir, _, put := excludeRepo(t, map[string]string{"prod.json": "secret", "big.bin": string(big), "a.txt": "a"})
	ex := Excludes{{File: "takt.yml", Patterns: []string{"prod.json"}}}
	first, err := TakeSnapshot(dir, ex)
	if err != nil {
		t.Fatal(err)
	}
	put("a.txt", "b")
	second, err := TakeSnapshot(dir, ex)
	if err != nil {
		t.Fatal(err)
	}
	var b1, b2 bytes.Buffer
	if _, err := BundleSnapshot(dir, "refs/takt/s1", first.SHA, nil, &b1); err != nil {
		t.Fatal(err)
	}
	if _, err := BundleSnapshot(dir, "refs/takt/s2", second.SHA, []string{first.SHA}, &b2); err != nil {
		t.Fatal(err)
	}
	t.Logf("first %d bytes, second %d", b1.Len(), b2.Len())
	if b1.Len() < len(big) || b2.Len() > 10_000 {
		t.Fatalf("first %d bytes, second %d", b1.Len(), b2.Len())
	}
	store := filepath.Join(t.TempDir(), "s.git")
	for i, b := range []*bytes.Buffer{&b1, &b2} {
		p := filepath.Join(t.TempDir(), "b")
		_ = os.WriteFile(p, b.Bytes(), 0o644)
		if err := ReceiveBundle(store, p); err != nil {
			t.Fatalf("bundle %d: %v", i+1, err)
		}
	}
}

// A file that became a folder: git holds no index with both names in it.
func TestExcludeWhereAFileBecameAFolder(t *testing.T) {
	dir, git, put := excludeRepo(t, map[string]string{"config": "old secret", "a.txt": "a"})
	git("rm", "-q", "config")
	put("config/prod.json", "secret")
	s, err := TakeSnapshot(dir, Excludes{{File: "takt.yml", Patterns: []string{"config"}}})
	if err != nil || !slices.Equal(s.Left, []string{"config/prod.json"}) {
		t.Fatalf("%v %v", s, err)
	}
}

// A snapshot is of one commit from start to end, also when HEAD moves on
// while git reads the files (a commit made in the IDE, a pull).
func TestASnapshotWhileHEADMoves(t *testing.T) {
	// moving is a project whose HEAD goes to a commit without a past, with
	// the files as they are on disk, as soon as git reads a.txt.
	moving := func(t *testing.T, files map[string]string) (dir string, git func(...string) string) {
		dir, git, put := excludeRepo(t, map[string]string{"a.txt": "one\n", "prod.json": "old secret\n"})
		put("prod.json", "new secret\n")
		git("commit", "-qam", "two")
		first := git("rev-parse", "HEAD")
		for name, body := range files {
			put(name, body)
		}
		git("add", "-A")
		to := git("commit-tree", git("write-tree"), "-m", "elsewhere")
		git("reset", "-q", first)
		put(".git/info/attributes", "a.txt filter=move\n")
		git("config", "filter.move.clean", "git update-ref HEAD "+to+" && cat")
		return dir, git
	}
	t.Run("the working tree goes, not the old commit's", func(t *testing.T) {
		dir, git := moving(t, map[string]string{"a.txt": "two\n"})
		s, err := TakeSnapshot(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := git("show", s.SHA+":a.txt"); got != "two" {
			t.Errorf("a.txt is %q in the snapshot", got)
		}
	})
	t.Run("old versions of an excluded file are still known", func(t *testing.T) {
		dir, _ := moving(t, map[string]string{"copy.json": "old secret\n"})
		if _, err := TakeSnapshot(dir, Excludes{{File: "takt.yml", Patterns: []string{"prod.json"}}}); err == nil || !strings.Contains(err.Error(), "copy.json") {
			t.Errorf("the copy was taken: %v", err)
		}
	})
}
