package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"takt.now/takt/internal/gitship"
)

func excludeGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	_ = os.MkdirAll(dir, 0o755)
	out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "-c", "protocol.file.allow=always"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func excludeRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	excludeGit(t, dir, "init", "-q")
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	excludeGit(t, dir, "add", "-A")
	excludeGit(t, dir, "commit", "-qm", "one")
}

func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// The same list holds wherever a job starts: in the main checkout, in a
// worktree of it, and in a submodule, which has the lists above it too.
func TestExcludesFromAWorktreeAndASubmodule(t *testing.T) {
	base := realDir(t)
	app, lib, linked := filepath.Join(base, "webapp"), filepath.Join(base, "lib"), filepath.Join(base, "linked")
	excludeRepo(t, lib, map[string]string{"lib.c": "x\n", "takt.yml": "exclude: own.pem\n"})
	excludeRepo(t, app, map[string]string{"prod.json": "secret\n", "takt.yml": "exclude: [prod.json, vendor/lib/keys/]\n"})
	excludeGit(t, app, "submodule", "-q", "add", lib, "vendor/lib")
	excludeGit(t, app, "commit", "-qm", "two")
	excludeGit(t, app, "worktree", "add", "-q", linked)

	list := func(dir string) gitship.Excludes {
		t.Helper()
		ex, err := Excludes(dir)
		if err != nil {
			t.Fatal(err)
		}
		return ex
	}
	main, wt := list(app), list(linked)
	if len(main) != 1 || !reflect.DeepEqual(main[0].Patterns, []string{"prod.json", "vendor/lib/keys/"}) || main[0].Prefix != "" {
		t.Fatalf("%+v", main)
	}
	if a, b := main.StoreID(gitship.RepoID(app)), wt.StoreID(gitship.RepoID(linked)); a != b || !reflect.DeepEqual(main[0].Patterns, wt[0].Patterns) {
		t.Errorf("the worktree sends to %s, the main checkout to %s", b, a)
	}
	sub := list(filepath.Join(app, "vendor", "lib"))
	if len(sub) != 2 || sub[0].Prefix != "" || sub[1].Prefix != "vendor/lib" {
		t.Fatalf("%+v", sub)
	}
	hit, _, err := sub.Match([]string{"own.pem", "keys/dev.pem", "prod.json", "lib.c"})
	if err != nil || !reflect.DeepEqual(hit, map[string]bool{"own.pem": true, "keys/dev.pem": true, "prod.json": true}) {
		t.Errorf("%v %v", hit, err)
	}
}

// A list that a job from the top would never read is an error, not a file sent.
func TestExcludeInTheWrongPlace(t *testing.T) {
	for name, c := range map[string]struct {
		files map[string]string
		want  string // "" for no error
	}{
		"in a folder":             {map[string]string{"apps/web/takt.yml": "exclude: prod.json\n"}, "at the repository's top"},
		"in a folder, broken":     {map[string]string{"apps/web/takt.yml": "exclude: [prod.json\n"}, "at the repository's top"},
		"in a folder's takt.toml": {map[string]string{"apps/takt.toml": "exclude = [\"prod.json\"]\n"}, "at the repository's top"},
		"in takt.toml":            {map[string]string{"takt.toml": "exclude = [\"prod.json\"]\n"}, "takt.yml only"},
		"beside a takt.toml":      {map[string]string{"takt.yml": "exclude: prod.json\n", "takt.toml": "exclude = \"x\"\n"}, "takt.yml only"},
		"a folder without a list": {map[string]string{"apps/web/takt.yml": "prepare: echo excluded\n"}, ""},
		"a folder kept back":      {map[string]string{"takt.yml": "exclude: third_party/\n", "third_party/x/takt.yml": "exclude: y\n"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := realDir(t)
			excludeRepo(t, dir, c.files)
			_, err := Excludes(dir)
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
		})
	}
}

// Quoted, an entry keeps the spaces around it: a file's name can end in one.
func TestExcludeKeepsQuotedSpaces(t *testing.T) {
	dir := realDir(t)
	excludeRepo(t, dir, map[string]string{"takt.yml": "exclude: ['prod.json ', a ]\n"})
	ex, err := Excludes(dir)
	if err != nil {
		t.Fatal(err)
	}
	if hit, _, err := ex.Match([]string{"prod.json "}); err != nil || !hit["prod.json "] || ex[0].Patterns[1] != "a" {
		t.Errorf("%q: %v %v", ex[0].Patterns, hit, err)
	}
}
