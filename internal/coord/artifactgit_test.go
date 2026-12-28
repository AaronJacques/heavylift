package coord

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/worker"
)

// wholeTree is what a worker from before it left .git out sends for "*".
func wholeTree(t *testing.T, dir string) []byte {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		files[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return artifactsTar(t, files)
}

// A job's checkout is a clone of its own, with other commits and no remotes.
// Brought back by --artifact '*', its .git replaced the submitter's, whose
// HEAD then named a commit it didn't have. In a worktree, where .git is a
// file, no artifact came at all. An older worker still sends it.
func TestArtifactsNeverReplaceTheRepository(t *testing.T) {
	for _, in := range []string{"", "app"} {
		for _, place := range []string{"repository", "worktree"} {
			for _, from := range []string{"this worker", "an older worker"} {
				name := place + " from " + from
				if in != "" {
					name += " in a subfolder"
				}
				t.Run(name, func(t *testing.T) {
					app := gitRepo(t, map[string]string{"a.txt": "a\n", "app/b.txt": "b\n"})
					// Git for Windows would give the worktree and the clone other line endings.
					gitIn(t, app, "config", "core.autocrlf", "false")
					gitIn(t, app, "remote", "add", "origin", "https://example.com/app.git")
					if place == "worktree" {
						tree := filepath.Join(t.TempDir(), "tree")
						gitIn(t, app, "worktree", "add", "-q", "-b", "side", tree)
						app = tree
					}
					// A submodule's folder: its .git is a file too.
					write(t, app, map[string]string{"app/lib/.git": "gitdir: elsewhere\n", ".gitignore": "lib/\n"})
					state := func() string {
						return gitIn(t, app, "status", "--porcelain", "--", ".", ":!result.txt", ":!app/result.txt") +
							gitIn(t, app, "log", "--oneline", "--all") + gitIn(t, app, "symbolic-ref", "HEAD") + gitIn(t, app, "config", "--local", "--list")
					}
					before := state()

					_, co, _, j := passedRunOf(t, newFakeWorker(), time.Hour, func(j *model.Job) {
						j.Submitter, j.WorkDir, j.WorkSubdir, j.Artifacts = "", filepath.Join(app, in), in, []string{"*"}
						checkout := filepath.Join(paths.CacheDir(), "worktrees", j.RepoID, j.ID)
						_ = os.RemoveAll(checkout)
						t.Cleanup(func() { _ = os.RemoveAll(checkout) })
						gitIn(t, t.TempDir(), "clone", "-q", "--no-hardlinks", "-c", "core.autocrlf=false", app, checkout)
						gitIn(t, checkout, "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "the job's own")
						gitIn(t, checkout, "config", "core.pager", "touch run-by-the-job")
						write(t, checkout, map[string]string{"result.txt": "made", "app/result.txt": "made", "app/lib/.git/config": "the job's"})
					}, func(ctx context.Context, _ int) ([]byte, error) {
						checkout := filepath.Join(paths.CacheDir(), "worktrees", "app-1", "20261201-190411-d0c5fd09")
						if from == "an older worker" {
							return wholeTree(t, checkout), nil
						}
						pattern := "*"
						if in != "" {
							pattern = in + "/*"
						}
						var out bytes.Buffer
						_, err := worker.Calls("win-pc")["collect-artifacts"](ctx, []string{"app-1", "20261201-190411-d0c5fd09", "", pattern}, nil, &out)
						return out.Bytes(), err
					})
					done := jobIn(t, co, j.ID, model.StateDone, 20*time.Second)
					if done.ArtifactsMissing != "" || len(done.FailHints) > 0 {
						t.Errorf("missing %q, hints %q", done.ArtifactsMissing, done.FailHints)
					}
					if b, err := os.ReadFile(filepath.Join(app, in, "result.txt")); string(b) != "made" {
						t.Errorf("the result is %q: %v", b, err)
					}
					if after := state(); after != before {
						t.Errorf("the repository was\n%s\nand is\n%s", before, after)
					}
					if b, _ := os.ReadFile(filepath.Join(app, "app", "lib", ".git")); string(b) != "gitdir: elsewhere\n" {
						t.Errorf("the submodule's .git is %q", b)
					}
					log, err := os.ReadFile(j.LogPath)
					if err != nil {
						t.Fatal(err)
					}
					want := []string{".git", "app/lib/.git"}
					if in != "" {
						want = []string{"lib/.git"}
					}
					line := ""
					for l := range strings.SplitSeq(string(log), "\n") {
						if strings.HasPrefix(l, "takt: left out ") {
							line += l
						}
					}
					for _, w := range want {
						if !strings.Contains(line, " "+w+",") && !strings.Contains(line, " "+w+":") {
							t.Errorf("the log says %q, without %s", line, w)
						}
					}
				})
			}
		}
	}
}

// Many of them are one line that stays short.
func TestManyLeftOutFoldersAreCounted(t *testing.T) {
	if got := someOf([]string{"a", "b"}); got != "a, b" {
		t.Error(got)
	}
	if got := someOf(strings.Split("a b c d e f g", " ")); got != "a, b, c, d, e and 2 more" {
		t.Error(got)
	}
}
