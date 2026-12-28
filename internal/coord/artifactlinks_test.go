package coord

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/testlink"
)

// linkAt makes a link at name in dir that names to, or skips the test: Windows
// lets only some people make one to a file.
func linkAt(t *testing.T, dir, name, to string) {
	t.Helper()
	if err := tryLinkAt(t, dir, name, to); err != nil {
		t.Skip(err)
	}
}

func tryLinkAt(t *testing.T, dir, name, to string) error {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	return testlink.Make(filepath.FromSlash(to), p)
}

// contents are the files in dir by their path from it, with what is in them.
func contents(t *testing.T, dir string, names ...string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(n)))
		if err != nil {
			t.Error(err)
		}
		got[n] = string(b)
	}
	return got
}

// The submitter's checkout has a link into .git already. An artifact of that
// name replaced the repository's config or put a hook there, and in a
// worktree, where .git is a file, none was written at all.
func TestNoArtifactGoesThroughALinkToGit(t *testing.T) {
	elsewhere := func(t *testing.T, app string) string { // .git is a link itself
		store := filepath.Join(t.TempDir(), "store")
		if err := os.Rename(filepath.Join(app, ".git"), store); err != nil {
			t.Fatal(err)
		}
		linkAt(t, app, ".git", store)
		return app
	}
	worktree := func(t *testing.T, app string) string {
		tree := filepath.Join(t.TempDir(), "tree")
		gitIn(t, app, "worktree", "add", "-q", "-b", "side", tree)
		return tree
	}
	for name, c := range map[string]struct {
		place    func(t *testing.T, app string) string
		in       string // the folder it was submitted from
		link, to string // to: what the link names, from the checkout when it is absolute
		absolute bool
		artifact string
		list     bool // takt.yml has a list, so that files wait
	}{
		"to a file":                  {link: "cfg", to: ".git/config", artifact: "cfg"},
		"to a file, under a list":    {link: "cfg", to: ".git/config", artifact: "cfg", list: true},
		"to a folder":                {link: "hooks", to: ".git/hooks", artifact: "hooks/pre-commit"},
		"to one that isn't there":    {link: "made", to: ".git/new/made", artifact: "made/x"},
		"to .git by another name":    {link: "cfg", to: ".GIT/config", artifact: "cfg"},
		"by its whole path":          {link: "cfg", to: ".git/config", absolute: true, artifact: "cfg"},
		"from a subfolder":           {in: "app", link: "app/cfg", to: "../.git/config", artifact: "cfg"},
		"in a worktree":              {place: worktree, link: "cfg", to: ".git/config", artifact: "cfg"},
		"to .git that is one itself": {place: elsewhere, link: "cfg", to: ".git/config", artifact: "cfg"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{"app/a.txt": "a\n"}
			if c.list {
				files["takt.yml"] = "exclude: prod.json\n"
			}
			app := gitRepo(t, files)
			if c.place != nil {
				app = c.place(t, app)
			}
			to := c.to
			if c.absolute {
				to = filepath.Join(app, to)
			}
			linkAt(t, app, c.link, to)
			state := func() string {
				hooks, _ := filepath.Glob(filepath.Join(app, ".git", "hooks", "pre-commit"))
				made, _ := filepath.Glob(filepath.Join(app, ".git", "new"))
				return gitIn(t, app, "config", "--local", "--list") + strings.Join(append(hooks, made...), " ")
			}
			before := state()

			data := artifactsTar(t, map[string]string{c.artifact: "[core]\n\tpager = touch run-by-the-job\n", "result.txt": "made"})
			_, co, _, j := passedRunOf(t, newFakeWorker(), time.Hour, func(j *model.Job) {
				j.Submitter, j.WorkDir, j.Artifacts = "", filepath.Join(app, c.in), []string{"*"}
			}, func(context.Context, int) ([]byte, error) { return data, nil })
			if done := jobIn(t, co, j.ID, model.StateDone, 20*time.Second); done.ArtifactsMissing != "" {
				t.Errorf("missing %q", done.ArtifactsMissing)
			}
			if got := contents(t, j.WorkDir, "result.txt")["result.txt"]; got != "made" {
				t.Errorf("the result is %q", got)
			}
			if after := state(); after != before {
				t.Errorf("the repository was\n%s\nand is\n%s", before, after)
			}
			log, err := os.ReadFile(j.LogPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"left out " + c.artifact + ": a link in the checkout leads from there to git's own files", "collected 1 artifact(s): result.txt"} {
				if !strings.Contains(string(log), want) {
					t.Errorf("the log says %s, without %q", log, want)
				}
			}
		})
	}
}

// Git for Windows checks a link out as a file with its target's name in it.
// Brought back by --artifact '*', that name replaced what the target held, or,
// for a link to a folder, no artifact was written.
func TestALinkThatCameBackAsAFileIsLeftOut(t *testing.T) {
	for name, list := range map[string]string{"no list": "image: alpine\n", "a list": "exclude: prod.json\n"} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{"AGENTS.md": "how to work here\n", "docs/a.md": "a\n", "b.txt": "b\n", "takt.yml": list}
			app := gitRepo(t, files)
			write(t, app, map[string]string{"AGENTS.md": "how to work here, edited\n"})
			linkAt(t, app, "CLAUDE.md", "AGENTS.md")
			linkAt(t, app, "app/manual", "../docs")
			linkAt(t, app, "gone", "nowhere")
			linkAt(t, app, "made.txt", "b.txt")
			linkAt(t, app, "longer.txt", "docs/a.md")
			// The job wrote the last two itself: they go where the links lead.
			data := artifactsTar(t, map[string]string{"CLAUDE.md": "AGENTS.md", "app/manual": "../docs", "gone": "nowhere",
				"made.txt": "c.txt", "longer.txt": "docs/a.md and more", "result.txt": "made"})
			_, co, _, j := passedRunOf(t, newFakeWorker(), time.Hour, func(j *model.Job) {
				j.Submitter, j.WorkDir, j.Artifacts = "", app, []string{"*"}
			}, func(context.Context, int) ([]byte, error) { return data, nil })
			if done := jobIn(t, co, j.ID, model.StateDone, 20*time.Second); done.ArtifactsMissing != "" {
				t.Errorf("missing %q", done.ArtifactsMissing)
			}
			for n, want := range map[string]string{"AGENTS.md": "how to work here, edited\n", "b.txt": "c.txt", "docs/a.md": "docs/a.md and more", "result.txt": "made"} {
				if got := contents(t, app, n)[n]; got != want {
					t.Errorf("%s is %q now, want %q", n, got, want)
				}
			}
			if _, err := os.Stat(filepath.Join(app, "nowhere")); err == nil {
				t.Error("the target of gone was made")
			}
			log, err := os.ReadFile(j.LogPath)
			if err != nil {
				t.Fatal(err)
			}
			line := ""
			for l := range strings.SplitSeq(string(log), "\n") {
				if strings.Contains(l, "left out ") {
					line += l
				}
			}
			for _, n := range []string{"CLAUDE.md", "app/manual", "gone", "a link in the checkout, which came back as a file"} {
				if !strings.Contains(line, n) {
					t.Errorf("the log says %q, without %s", line, n)
				}
			}
			if strings.Contains(line, "made.txt") {
				t.Errorf("the log says %q", line)
			}
		})
	}
}

// Whoever keeps out on another disk has a link there, and the artifacts go
// where it leads.
func TestArtifactsFollowTheSubmittersOwnLinks(t *testing.T) {
	for name, list := range map[string]string{"no list": "image: alpine\n", "a list": "exclude: prod.json\n"} {
		t.Run(name, func(t *testing.T) {
			app, disk := gitRepo(t, map[string]string{"takt.yml": list, ".gitignore": "out\n"}), t.TempDir()
			linkAt(t, app, "out", disk)
			names := []string{"latest.txt", "out/a.txt", "out/new/b.txt"}
			real := "real.txt"
			if err := tryLinkAt(t, app, "latest.txt", real); err != nil {
				t.Log(err)
				real = "latest.txt"
			}
			written, err := writeArtifacts(app, artifactsTar(t, map[string]string{"latest.txt": "l", "out/a.txt": "a", "out/new/b.txt": "b"}))
			for i := range written {
				written[i] = filepath.ToSlash(written[i])
			}
			slices.Sort(written)
			if err != nil || !slices.Equal(written, names) {
				t.Fatalf("wrote %q, %v", written, err)
			}
			if got := contents(t, disk, "a.txt", "new/b.txt"); got["a.txt"] != "a" || got["new/b.txt"] != "b" {
				t.Errorf("the other disk has %q", got)
			}
			if got := contents(t, app, real)[real]; got != "l" {
				t.Errorf("%s is %q", real, got)
			}
			if to, err := os.Readlink(filepath.Join(app, "out")); err != nil || to != disk {
				t.Errorf("out leads to %q now, %v", to, err)
			}
		})
	}
}

// Files that must stay as they are here are no reason for a job that shared a
// run to get one of its own, which would leave them out again.
func TestAJobTakesAResultWithFilesLeftOut(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	app := gitRepo(t, map[string]string{"takt.yml": "exclude: prod.json\n"})
	orig, aj := renderJob(t.TempDir()), renderJob(app)
	orig.ID, orig.Machine, orig.State = jobA, "win-pc", model.StateDone
	aj.ID, aj.AttachedTo, aj.State, aj.Submitter = jobB, jobA, model.StateRunning, ""
	queueUp(t, c, orig, aj)
	if _, err := c.keepArtifacts(jobA, artifactsTar(t, map[string]string{"prod.json": "{}", "a.png": "pixels"})); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	took := c.takeResultLocked(aj, orig)
	c.mu.Unlock()
	if got := contents(t, app, "a.png")["a.png"]; !took || got != "pixels" {
		t.Errorf("took it: %v, a.png is %q", took, got)
	}
	if err := c.shareArtifacts(aj, artifactsTar(t, map[string]string{"prod.json": "{}"})); !errors.As(err, new(keptFiles)) {
		t.Errorf("nothing says that prod.json was left out: %v", err)
	}
}
