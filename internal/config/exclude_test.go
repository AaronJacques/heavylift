package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"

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
		"in a folder":                         {map[string]string{"apps/web/takt.yml": "exclude: prod.json\n"}, "at the repository's top"},
		"in a folder, broken":                 {map[string]string{"apps/web/takt.yml": "exclude: [prod.json\n"}, "at the repository's top"},
		"in a folder's takt.toml":             {map[string]string{"apps/takt.toml": "exclude = [\"prod.json\"]\n"}, "at the repository's top"},
		"in takt.toml":                        {map[string]string{"takt.toml": "exclude = [\"prod.json\"]\n"}, "takt.yml only"},
		"beside a takt.toml":                  {map[string]string{"takt.yml": "exclude: prod.json\n", "takt.toml": "exclude = \"x\"\n"}, "takt.yml only"},
		"in takt.yaml":                        {map[string]string{"takt.yaml": "exclude: prod.json\n"}, "Takt reads takt.yml only"},
		"in .takt.yml":                        {map[string]string{".takt.yml": "exclude: [prod.json\n", "takt.yml": "image: x\n"}, "Takt reads takt.yml only"},
		"in takt.yaml, no } at the end":       {map[string]string{"takt.yaml": "{image: x, exclude: [prod.json]\n"}, "Takt reads takt.yml only"},
		"in takt.yaml, no ]":                  {map[string]string{"takt.yaml": "{image: x, 'exclude': [prod.json}\n"}, "Takt reads takt.yml only"},
		"in takt.yaml, misspelled, no }":      {map[string]string{"takt.yaml": "{image: x, exlude: [prod.json]\n"}, "Takt reads takt.yml only"},
		"in takt.yaml, no colon":              {map[string]string{"takt.yaml": "image: x\nexclude\n  - prod.json\n"}, "Takt reads takt.yml only"},
		"in takt.yaml, no line break":         {map[string]string{"takt.yaml": "image: x exclude: [prod.json]\n"}, "Takt reads takt.yml only"},
		"in takt.yaml, ? before it, broken":   {map[string]string{"takt.yaml": "? exclude\n: [prod.json\n"}, "Takt reads takt.yml only"},
		"in takt.yaml, UTF-16, broken":        {map[string]string{"takt.yaml": utf16LE("exclude: [prod.json\n")}, "Takt reads takt.yml only"},
		"in a folder, no } at the end":        {map[string]string{"apps/takt.yml": "{image: x, exclude: [prod.json]\n"}, "at the repository's top"},
		"in a folder, a BOM, broken below":    {map[string]string{"apps/takt.yml": "\ufeffexclude: [prod.json]\nimage: [\n"}, "at the repository's top"},
		"in a folder's takt.toml, in a table": {map[string]string{"apps/takt.toml": "windows = { exclude = [\"prod.json\"] }\n"}, "at the repository's top"},
		"in a folder's takt.toml, in quotes":  {map[string]string{"apps/takt.toml": "windows.\"exclude\" = [\"prod.json\"]\n"}, "at the repository's top"},
		"in a folder's takt.toml, broken":     {map[string]string{"apps/takt.toml": "windows = { exclude = [\"prod.json\" }\n"}, "at the repository's top"},
		"takt.yml broken without one":         {map[string]string{"takt.yml": "image: [\n"}, ""},
		"takt.yml wrong without one":          {map[string]string{"takt.yml": "image: [a, b]\n", "takt.toml": "image = \"a\"\ndockerfile = \"b\"\n"}, ""},
		"takt.yml wrong, with one":            {map[string]string{"takt.yml": "image: [a, b]\nexclude: prod.json\n"}, "image"},
		"takt.yml no file":                    {map[string]string{"takt.yml/a": "a\n"}, "takt.yml"},
		"takt.toml broken, with one":          {map[string]string{"takt.toml": "exclude = [\n"}, "takt.toml"},
		"broken without one":                  {map[string]string{"takt.yaml": "{image: x, prepare: [exclusive, include: a\n", "apps/takt.yml": "image: [\n# exclude: prod.json\n", "apps/takt.toml": "image = [\n"}, ""},
		"broken, with a command's option":     {map[string]string{"apps/takt.yml": "{image: x, prepare: [rsync, --exclude=dist, --exclude, tmp]\n"}, ""},
		"in .Takt.yaml":                       {map[string]string{".Takt.yaml": "jobs: {t: {exlude: prod.json}}\n"}, "Takt reads takt.yml only"},
		"takt.yaml without one":               {map[string]string{"takt.yaml": "image: x\nexclusive: true\n"}, ""},
		"a folder without a list":             {map[string]string{"apps/web/takt.yml": "prepare: echo excluded\n"}, ""},
		"a folder kept back":                  {map[string]string{"takt.yml": "exclude: third_party/\n", "third_party/x/takt.yml": "exclude: y\n"}, ""},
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

// utf16LE is s as PowerShell writes it to a file.
func utf16LE(s string) string {
	out := "\xff\xfe"
	for _, u := range utf16.Encode([]rune(s)) {
		out += string([]byte{byte(u), byte(u >> 8)})
	}
	return out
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

// A submodule has the lists around it wherever it is checked out, and
// whatever state the repository around it is in.
func TestExcludesFromASubmoduleGitCannotPlace(t *testing.T) {
	// submodule is a project that keeps vendor/lib/keys/, with its submodule.
	submodule := func(t *testing.T) (app, lib string) {
		base := realDir(t)
		app, src := filepath.Join(base, "webapp"), filepath.Join(base, "src")
		excludeRepo(t, src, map[string]string{"lib.c": "x\n", "keys/dev.pem": "secret\n"})
		excludeRepo(t, app, map[string]string{"takt.yml": "exclude: vendor/lib/keys/\n"})
		excludeGit(t, app, "submodule", "-q", "add", src, "vendor/lib")
		excludeGit(t, app, "commit", "-qm", "two")
		return app, filepath.Join(app, "vendor", "lib")
	}
	keeps := func(t *testing.T, dir string) {
		t.Helper()
		ex, err := Excludes(dir)
		if err != nil {
			t.Fatal(err)
		}
		if hit, _, err := ex.Match([]string{"keys/dev.pem", "lib.c"}); err != nil || !reflect.DeepEqual(hit, map[string]bool{"keys/dev.pem": true}) {
			t.Errorf("%+v: %v %v", ex, hit, err)
		}
	}
	linked := func(t *testing.T, lib string) string {
		dir := filepath.Join(realDir(t), "linked")
		excludeGit(t, lib, "worktree", "add", "-q", dir)
		return dir
	}
	t.Run("a linked worktree", func(t *testing.T) {
		_, lib := submodule(t)
		keeps(t, linked(t, lib))
	})
	t.Run("a linked worktree, the submodule is not checked out", func(t *testing.T) {
		app, lib := submodule(t)
		dir := linked(t, lib)
		excludeGit(t, app, "submodule", "-q", "deinit", "-f", "vendor/lib")
		keeps(t, dir)
	})
	t.Run("a linked worktree in a worktree of the project", func(t *testing.T) {
		app, _ := submodule(t)
		tree := filepath.Join(realDir(t), "tree")
		excludeGit(t, app, "worktree", "add", "-q", tree)
		excludeGit(t, tree, "submodule", "-q", "update", "--init")
		keeps(t, linked(t, filepath.Join(tree, "vendor", "lib")))
	})
	t.Run("a broken index around it", func(t *testing.T) {
		app, lib := submodule(t)
		if err := os.WriteFile(filepath.Join(app, ".git", "index"), []byte("broken"), 0o644); err != nil {
			t.Fatal(err)
		}
		keeps(t, lib)
	})
	t.Run("a broken index around one with its own .git", func(t *testing.T) {
		app, lib := submodule(t)
		if err := os.Remove(filepath.Join(lib, ".git")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(app, ".git", "modules", "vendor", "lib"), filepath.Join(lib, ".git")); err != nil {
			t.Fatal(err)
		}
		excludeGit(t, filepath.Dir(app), "config", "--file", filepath.Join(lib, ".git", "config"), "--unset", "core.worktree")
		keeps(t, lib)
		if err := os.WriteFile(filepath.Join(app, ".git", "index"), []byte("broken"), 0o644); err != nil {
			t.Fatal(err)
		}
		keeps(t, lib)
		if err := os.Remove(filepath.Join(app, ".gitmodules")); err != nil {
			t.Fatal(err)
		}
		if ex, err := Excludes(lib); err == nil {
			t.Errorf("nobody knows whether it is a submodule, and it would be sent under %+v", ex)
		}
	})
	t.Run("the project is gone", func(t *testing.T) {
		app, lib := submodule(t)
		dir := linked(t, lib)
		moved := filepath.Join(filepath.Dir(app), "moved.git")
		if err := os.Rename(filepath.Join(app, ".git"), moved); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+filepath.ToSlash(filepath.Join(moved, "modules", "vendor", "lib", "worktrees", "linked"))+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if ex, err := Excludes(dir); err == nil || !strings.Contains(err.Error(), "is a submodule") {
			t.Errorf("%+v %v", ex, err)
		}
	})
	t.Run("a repository of its own inside another", func(t *testing.T) {
		app, _ := submodule(t)
		dir := filepath.Join(app, "nested")
		excludeRepo(t, dir, map[string]string{"a": "a\n"})
		if ex, err := Excludes(dir); err != nil || len(ex) > 0 {
			t.Errorf("%+v %v", ex, err)
		}
	})
}

// Base is the default branch as it was before the lists were read: what a
// git fetch brings while they are is a list too many, never a commit too many.
func TestTakeReadsTheDefaultBranchBeforeTheLists(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a shell script stands in for git")
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := realDir(t)
	excludeRepo(t, dir, map[string]string{"a.txt": "a\n"})
	excludeGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	was, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	excludeGit(t, dir, "commit", "-q", "--allow-empty", "-m", "two")
	excludeGit(t, dir, "branch", "-q", "fetched")
	excludeGit(t, dir, "reset", "-q", "--hard", "HEAD~1")
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *for-each-ref*) \"" + real + "\" \"$@\"; exec \"" + real + "\" -C \"" + dir + "\" update-ref refs/remotes/origin/main fetched;; esac\nexec \"" + real + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var lists Lists
	_, snap, err := lists.Take(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.TrimSpace(string(was)); snap.Base != want || snap.BaseBranch != "main" {
		t.Errorf("%s of %q would be sent, want %s", snap.Base, snap.BaseBranch, want)
	}
	if _, now := gitship.DefaultBranch(dir); now == strings.TrimSpace(string(was)) {
		t.Error("origin/main never moved, so this tested nothing")
	}
}
