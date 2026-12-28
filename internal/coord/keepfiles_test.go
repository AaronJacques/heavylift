package coord

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// A job makes a stand-in for a file exclude keeps here, and brings a folder
// back that has it: the real one, which may be committed nowhere, stays.
// Whoever writes: a coordinator that runs as the person, or the client.
func TestArtifactsNeverReplaceAnExcludedFile(t *testing.T) {
	read := func(t *testing.T, dir, name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			t.Error(err)
		}
		return string(b)
	}
	project := func(t *testing.T) string {
		t.Helper()
		app, err := filepath.EvalSymlinks(gitRepo(t, map[string]string{"takt.yml": "exclude: [prod.json, '*.pem']\n", "config/a.txt": "a\n"}))
		if err != nil {
			t.Fatal(err)
		}
		write(t, app, map[string]string{"config/prod.json": "the real one\n"})
		return app
	}
	// check writes files into dir, and wants stay left out and the rest there.
	check := func(t *testing.T, dir string, files map[string]string, stay ...string) {
		t.Helper()
		written, err := writeArtifacts(dir, artifactsTar(t, files))
		var kept keptFiles
		if !errors.As(err, &kept) {
			t.Fatalf("wrote %q, %v", written, err)
		}
		if !slices.Equal(kept, stay) || len(written)+len(kept) != len(files) {
			t.Errorf("wrote %q and kept %q, want %q kept", written, kept, stay)
		}
		for _, name := range written {
			if got := read(t, dir, name); got != files[filepath.ToSlash(name)] {
				t.Errorf("%s is %q", name, got)
			}
		}
	}

	t.Run("in a folder", func(t *testing.T) {
		app := project(t)
		check(t, app, map[string]string{"config/Prod.json": "{}", "config/a.txt": "new", "out/b.txt": "b", "out/new.pem": "{}"}, filepath.FromSlash("config/Prod.json"), filepath.FromSlash("out/new.pem"))
		if got := read(t, app, "config/prod.json"); got != "the real one\n" {
			t.Errorf("it is %q now", got)
		}
	})
	t.Run("from a subdirectory", func(t *testing.T) {
		app := project(t)
		check(t, filepath.Join(app, "config"), map[string]string{"prod.json": "{}", "b.txt": "b"}, "prod.json")
	})
	t.Run("through links", func(t *testing.T) {
		app := project(t)
		_ = os.MkdirAll(filepath.Join(app, "out"), 0o755)
		if err := os.Symlink("config", filepath.Join(app, "conf")); err != nil {
			t.Skip(err)
		}
		_ = os.Symlink("../config/prod.json", filepath.Join(app, "out", "result"))
		_ = os.Symlink("../config/new.pem", filepath.Join(app, "out", "later"))
		check(t, app, map[string]string{"conf/prod.json": "{}", "out/result": "{}", "out/later": "{}", "out/b.txt": "b"}, filepath.FromSlash("conf/prod.json"), filepath.FromSlash("out/later"), filepath.FromSlash("out/result"))
		if got := read(t, app, "config/prod.json"); got != "the real one\n" {
			t.Errorf("it is %q now", got)
		}
	})
	t.Run("beside a hard link to one", func(t *testing.T) {
		app := project(t)
		_ = os.MkdirAll(filepath.Join(app, "out"), 0o755)
		if err := os.Link(filepath.Join(app, "config", "prod.json"), filepath.Join(app, "out", "x")); err != nil {
			t.Skip(err)
		}
		write(t, app, map[string]string{"run.sh": "old\n", "real.txt": "old\n"})
		_ = os.Chmod(filepath.Join(app, "run.sh"), 0o755)
		noLink := os.Symlink("real.txt", filepath.Join(app, "link.txt")) // Windows wants a right for it
		check(t, app, map[string]string{"out/x": "{}", "config/prod.json": "{}", "run.sh": "new", "link.txt": "new"}, filepath.FromSlash("config/prod.json"))
		if got := read(t, app, "config/prod.json"); got != "the real one\n" {
			t.Errorf("it is %q now", got)
		}
		if st, err := os.Stat(filepath.Join(app, "run.sh")); err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0o755 {
			t.Errorf("run.sh: %v %v", st.Mode(), err)
		}
		if got := read(t, app, "real.txt"); noLink == nil && got != "new" {
			t.Errorf("the link was replaced: real.txt is %q", got)
		}
	})
	t.Run("they wait on the checkout's disk", func(t *testing.T) {
		app := filepath.Join(t.TempDir(), "we[b]app")
		if err := os.Rename(project(t), app); err != nil {
			t.Fatal(err)
		}
		app, err := filepath.EvalSymlinks(app)
		if err != nil {
			t.Fatal(err)
		}
		stale := filepath.Join(app, ".git", "takt-artifacts-stale")
		_ = os.Mkdir(stale, 0o755)
		_ = os.Chtimes(stale, time.Now(), time.Now().Add(-48*time.Hour))
		g := &guard{root: app}
		if there, err := g.write("a.txt", strings.NewReader("a")); there || err != nil {
			t.Fatal(there, err)
		}
		if filepath.Dir(g.tmp) != filepath.Join(app, ".git") {
			t.Errorf("they wait in %s", g.tmp)
		}
		if written, _, err := g.finish(); err != nil || !slices.Equal(written, []string{"a.txt"}) {
			t.Errorf("wrote %q, %v", written, err)
		}
		g.close()
		entries, err := os.ReadDir(filepath.Join(app, ".git"))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "takt-artifacts-") {
				t.Errorf("left %q", e.Name())
			}
		}
	})
	t.Run("over what is no file, or read-only", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs /dev/null and permissions that hold")
		}
		app := project(t)
		if err := os.Symlink(os.DevNull, filepath.Join(app, "build.log")); err != nil {
			t.Skip(err)
		}
		if written, err := writeArtifacts(app, artifactsTar(t, map[string]string{"build.log": "log", "a.txt": "a"})); err != nil || len(written) != 2 {
			t.Errorf("wrote %q, %v", written, err)
		}
		if to, err := os.Readlink(filepath.Join(app, "build.log")); err != nil || to != os.DevNull {
			t.Errorf("build.log leads to %q now, %v", to, err)
		}
		write(t, app, map[string]string{"mine.txt": "mine"})
		_ = os.Chmod(filepath.Join(app, "mine.txt"), 0o444)
		if written, err := writeArtifacts(app, artifactsTar(t, map[string]string{"mine.txt": "new"})); !errors.Is(err, os.ErrPermission) || len(written) > 0 {
			t.Errorf("wrote %q, %v", written, err)
		}
		if got := read(t, app, "mine.txt"); got != "mine" {
			t.Errorf("mine.txt is %q", got)
		}
	})
	t.Run("from another disk", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("a folder nothing can be moved out of stands in for one")
		}
		app, away := project(t), t.TempDir()
		write(t, away, map[string]string{"0": "new"})
		_ = os.Chmod(away, 0o555)
		defer os.Chmod(away, 0o755)
		if err := os.Link(filepath.Join(app, "config", "prod.json"), filepath.Join(app, "x")); err != nil {
			t.Skip(err)
		}
		if err := moveArtifact(app, "x", filepath.Join(away, "0")); err != nil {
			t.Fatal(err)
		}
		if got := read(t, app, "x") + read(t, app, "config/prod.json"); got != "newthe real one\n" {
			t.Errorf("%q", got)
		}
		if left, _ := filepath.Glob(filepath.Join(app, ".takt-artifact-*")); len(left) > 0 {
			t.Errorf("left %q", left)
		}
	})
	t.Run("in a submodule with a list of its own", func(t *testing.T) {
		app := project(t)
		lib := gitRepo(t, map[string]string{"takt.yml": "exclude: own.txt\n", "own.txt": "real\n"})
		gitIn(t, app, "submodule", "-q", "add", lib, "vendor/lib")
		check(t, app, map[string]string{"vendor/lib/own.txt": "{}", "vendor/lib/x.pem": "{}", "own.txt": "b"}, filepath.FromSlash("vendor/lib/own.txt"), filepath.FromSlash("vendor/lib/x.pem"))
	})
	t.Run("the checkout is on a branch without the list now", func(t *testing.T) {
		app := project(t)
		gitIn(t, app, "checkout", "-q", "--orphan", "other")
		_ = os.Remove(filepath.Join(app, "takt.yml"))
		check(t, app, map[string]string{"config/prod.json": "{}"}, filepath.FromSlash("config/prod.json"))
	})
	t.Run("takt.yml is broken, and has no list", func(t *testing.T) {
		app := gitRepo(t, map[string]string{"takt.yml": "image: [\n"})
		if written, err := writeArtifacts(app, artifactsTar(t, map[string]string{"out.txt": "new"})); err != nil || !slices.Equal(written, []string{"out.txt"}) {
			t.Errorf("wrote %q, %v", written, err)
		}
	})
	t.Run("by the coordinator and by the client", func(t *testing.T) {
		stateDir := socketDir(t)
		c, err := New(Config{StateDir: stateDir})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { _ = c.ServeUnix(ctx) }()
		time.Sleep(100 * time.Millisecond)

		app := project(t)
		j := model.Job{ID: "20261201-190411-d0c5fd09", WorkDir: app, Artifacts: []string{"config/"}}
		data := artifactsTar(t, map[string]string{"config/prod.json": "{}", "config/a.txt": "new"})
		files, kept, err := c.putArtifacts(j, data)
		if err == nil || !strings.Contains(err.Error(), "prod.json") || kept || !slices.Equal(files, []string{filepath.FromSlash("config/a.txt")}) {
			t.Errorf("the coordinator: %q %v %v", files, kept, err)
		}
		if _, err := os.Stat(c.artifactPath(j.ID)); err == nil {
			t.Error("the stand-in waits to be written again")
		}
		// A list that can't be read: nothing is written, and all of it waits.
		write(t, app, map[string]string{"takt.yml": "exclude: [\n", "config/a.txt": "old"})
		if files, _, err := c.putArtifacts(j, data); err == nil || len(files) > 0 || !strings.Contains(err.Error(), "takt artifacts "+j.ID) {
			t.Errorf("under a broken list: %q %v", files, err)
		}
		cl := NewClient(stateDir)
		if files, err := cl.DeliverArtifacts(ctx, j); err == nil || len(files) > 0 {
			t.Errorf("the client under a broken list: %q %v", files, err)
		}
		if got := read(t, app, "config/a.txt"); got != "old" {
			t.Errorf("config/a.txt is %q", got)
		}
		write(t, app, map[string]string{"takt.yml": "exclude: prod.json\n"})
		files, err = cl.DeliverArtifacts(ctx, j)
		if err == nil || !strings.Contains(err.Error(), "prod.json") || !slices.Equal(files, []string{filepath.FromSlash("config/a.txt")}) {
			t.Errorf("the client: %q %v", files, err)
		}
		if got := read(t, app, "config/prod.json") + read(t, app, "config/a.txt"); got != "the real one\nnew" {
			t.Errorf("%q", got)
		}
		// Delivered once, or each takt wait would write the others again.
		if files, err := cl.DeliverArtifacts(ctx, j); err != nil || len(files) > 0 {
			t.Errorf("again: %q %v", files, err)
		}
	})
	if runtime.GOOS == "darwin" {
		t.Run("in another Unicode form", func(t *testing.T) {
			app := project(t)
			write(t, app, map[string]string{"takt.yml": "exclude: schl\u00fcssel.json\n", "schl\u00fcssel.json": "the real one\n"})
			check(t, app, map[string]string{"SCHLU\u0308SSEL.json": "{}"}, "SCHLU\u0308SSEL.json")
		})
	}
}
