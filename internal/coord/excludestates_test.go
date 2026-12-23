package coord

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
)

// cloneWithAnOldBranch is a project whose branch main keeps prod.json and
// keys/ here, and a worktree of it on the branch old, from before there was
// a list. The tests with one share nothing, so they run side by side.
func cloneWithAnOldBranch(t *testing.T) (main, old, state string) {
	t.Helper()
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main, old, state = filepath.Join(base, "webapp"), filepath.Join(base, "old"), filepath.Join(base, "state")
	_ = os.MkdirAll(main, 0o755)
	gitIn(t, main, "init", "-q", "-b", "main")
	write(t, main, map[string]string{"prod.json": "secret\n", "keys/live.pem": "key\n", "a.txt": "a\n", "Dockerfile": "FROM scratch\n"})
	gitIn(t, main, "add", "-A")
	gitIn(t, main, "commit", "-qm", "one")
	gitIn(t, main, "worktree", "add", "-q", "-b", "old", old)
	write(t, main, map[string]string{"takt.yml": "exclude: [prod.json, keys/]\n"})
	gitIn(t, main, "add", "-A")
	gitIn(t, main, "commit", "-qm", "list")
	return main, old, state
}

func shipFrom(dir, state string, with ...string) (model.Job, error) {
	j := model.Job{ID: "j", Command: "true", WorkDir: dir, WithDirs: with}
	_, err := ShipProject(context.Background(), NewClient(state), nil, &j)
	return j, err
}

// refused wants dir's job refused with each of say, and nothing sent.
func refused(t *testing.T, dir, state string, with []string, say ...string) {
	t.Helper()
	_, err := shipFrom(dir, state, with...)
	if err == nil {
		t.Error("it was sent")
		return
	}
	for _, s := range say {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("%q isn't in: %v", s, err)
		}
	}
	if stores, _ := filepath.Glob(filepath.Join(state, "repos", "*")); len(stores) > 0 {
		t.Errorf("sent %v", stores)
	}
}

// A file that any state of the clone keeps here isn't sent from another one:
// not under a shorter list, nor without one, before the first job too, when
// the coordinator knows of no list.
func TestAListElsewhereInTheCloneStopsTheJob(t *testing.T) {
	t.Run("a shorter list", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: prod.json\n"})
		refused(t, old, state, nil, "keys/live.pem", `"keys/"`, "Add", filepath.Join(old, "takt.yml"))
	})
	t.Run("a ! from before the entry", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, main, map[string]string{"takt.yml": "exclude: [prod.json, '*.pem', '!keys/*.pem', keys/live.pem]\n"})
		write(t, old, map[string]string{"takt.yml": "exclude: [prod.json, '*.pem', '!keys/*.pem']\n"})
		refused(t, old, state, nil, "keys/live.pem", `write "!keys/live.pem" as the first entry`)
	})
	t.Run("a ! that is wider than the other list's", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"keys/dev.pem": "dev\n", "takt.yml": "exclude: [prod.json, '*.pem', '!keys/*.pem']\n"})
		write(t, main, map[string]string{"takt.yml": "exclude: [prod.json, '*.pem', '!keys/dev.pem']\n"})
		gitIn(t, main, "commit", "-q", "--amend", "-am", "list")
		refused(t, old, state, nil, "keys/live.pem would", "may be older than that list", `"!*.pem"`)
	})
	t.Run("a ! for another file", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: [prod.json, '!keys/live.pem']\n"})
		refused(t, old, state, nil, "keys/live.pem", `"keys/"`)
	})
	t.Run("only !, and one takes nothing back", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: ['!prod.json', '!keys']\n"})
		refused(t, old, state, nil, "only takes files back with !", `"keys"`)
	})
	t.Run("only !, and not all of the other list", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: '!prod.json'\n"})
		refused(t, old, state, nil, "keys/live.pem", `"keys/"`)
	})
	t.Run("no list", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		refused(t, old, state, nil, "and 1 more", "takt.yml of "+main, "Bring that exclude into "+filepath.Join(old, "takt.yml"))
	})
	t.Run("not committed", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		gitIn(t, main, "reset", "-q", "--soft", "HEAD~1")
		refused(t, old, state, nil, main)
	})
	t.Run("only a branch has it", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		gitIn(t, main, "checkout", "-q", "--detach", "HEAD~1")
		refused(t, old, state, nil, "takt.yml of the branch main")
	})
	t.Run("only a remote's branch has it", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		gitIn(t, main, "update-ref", "refs/remotes/origin/main", "main")
		gitIn(t, main, "checkout", "-q", "--detach", "HEAD~1")
		gitIn(t, main, "branch", "-qD", "main")
		refused(t, old, state, nil, "takt.yml of the branch origin/main")
	})
	t.Run("only the last commit has it", func(t *testing.T) {
		main, _, state := cloneWithAnOldBranch(t)
		gitIn(t, main, "checkout", "-q", "--detach")
		gitIn(t, main, "branch", "-qD", "main")
		_ = os.Remove(filepath.Join(main, "takt.yml"))
		refused(t, main, state, nil, "takt.yml of the last commit in "+main)
	})
	t.Run("a link in the commit", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, main, map[string]string{"ci/takt.txt": "exclude: [prod.json, keys/]\n"})
		_ = os.Remove(filepath.Join(main, "takt.yml"))
		if err := os.Symlink("ci/takt.txt", filepath.Join(main, "takt.yml")); err != nil {
			t.Skip(err)
		}
		gitIn(t, main, "add", "-A")
		gitIn(t, main, "commit", "-qm", "link")
		gitIn(t, main, "checkout", "-q", "--detach", "HEAD~2")
		refused(t, old, state, nil, "takt.yml of the branch main")
	})
	t.Run("the clone was renamed", func(t *testing.T) { // another RepoID: the coordinator's mark doesn't hold
		main, old, state := cloneWithAnOldBranch(t)
		if _, err := shipFrom(main, state); err != nil {
			t.Fatal(err)
		}
		moved := main + "2"
		if err := os.Rename(main, moved); err != nil {
			t.Fatal(err)
		}
		gitIn(t, moved, "worktree", "repair", old)
		if _, err := shipFrom(old, state); err == nil || !strings.Contains(err.Error(), "must stay on this machine") {
			t.Errorf("%v", err)
		}
	})
	t.Run("beside a worktree that has it", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		refused(t, old, state, []string{main}, "must stay on this machine")
	})
	t.Run("as a --with repository", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		app := filepath.Join(filepath.Dir(old), "app")
		gitRepoAt(t, app, map[string]string{"a.txt": "a\n", "Dockerfile": "FROM scratch\n"})
		refused(t, app, state, []string{old}, "snapshot --with", "must stay on this machine")
	})
	t.Run("of the project around a submodule", func(t *testing.T) {
		main, _, state := cloneWithAnOldBranch(t)
		lib := filepath.Join(filepath.Dir(main), "lib")
		gitRepoAt(t, lib, map[string]string{"keys2/dev.pem": "dev\n", "lib.c": "x\n"})
		gitIn(t, main, "submodule", "-q", "add", lib, "vendor/lib")
		gitIn(t, main, "commit", "-qm", "lib")
		gitIn(t, main, "checkout", "-qb", "more")
		write(t, main, map[string]string{"takt.yml": "exclude: [prod.json, keys/, vendor/lib/keys2/]\n"})
		gitIn(t, main, "commit", "-qam", "more")
		gitIn(t, main, "checkout", "-q", "main")
		refused(t, main, state, nil, "submodule vendor/lib", "keys2/dev.pem", "takt.yml of the branch more")
	})
	t.Run("the file is in the history only", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		gitIn(t, old, "rm", "-rq", "prod.json", "keys")
		gitIn(t, old, "commit", "-qm", "gone")
		refused(t, old, state, nil, "in the git history")
	})
	t.Run("one that can't be read", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, main, map[string]string{"takt.yml": "<<<<<<< HEAD\nexclude: [prod.json]\n=======\n"})
		refused(t, old, state, nil, "is unknown", main)
	})
	t.Run("a misspelled one", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		gitIn(t, main, "checkout", "-q", "--detach", "HEAD~1")
		gitIn(t, main, "branch", "-qD", "main")
		write(t, main, map[string]string{"takt.yml": "excludes: [prod.json]\n"})
		refused(t, old, state, nil, "is unknown", "excludes")
	})
	t.Run("one without its dashes", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		gitIn(t, main, "checkout", "-q", "--detach", "HEAD~1")
		gitIn(t, main, "branch", "-qD", "main")
		write(t, main, map[string]string{"takt.yml": "exclude:\n  prod.json\n  keys/\n"})
		refused(t, old, state, nil, "must stay on this machine")
	})
}

// Lists elsewhere stop only what they name, and one taken back with ! goes.
func TestAListElsewhereThatStopsNothing(t *testing.T) {
	sent := func(t *testing.T, dir, state string) model.Job {
		t.Helper()
		j, err := shipFrom(dir, state)
		if err != nil {
			t.Error(err)
		}
		return j
	}
	t.Run("a longer list here", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: [keys/, prod.json, '*.p12']\n"})
		sent(t, old, state)
	})
	t.Run("other patterns for the same files", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: ['*.pem', /prod.json]\n"})
		sent(t, old, state)
	})
	t.Run("taken back", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: [prod.json, '!keys/']\n"})
		if j := sent(t, old, state); j.Excluded != 1 || !slices.Equal(j.ExcludeBack, []string{"keys/live.pem"}) {
			t.Errorf("%d files stayed, taken back %q", j.Excluded, j.ExcludeBack)
		}
	})
	t.Run("taken back, but for one", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, main, map[string]string{"takt.yml": "exclude: [prod.json, '*.pem']\n"})
		write(t, old, map[string]string{"keys/dev.pem": "dev\n", "takt.yml": "exclude: ['!*.pem', '!keys/', prod.json, '*.pem', '!dev.pem']\n"})
		if j := sent(t, old, state); j.Excluded != 2 || !slices.Equal(j.ExcludeBack, []string{"keys/dev.pem"}) {
			t.Errorf("%d files stayed, taken back %q", j.Excluded, j.ExcludeBack)
		}
	})
	t.Run("ended, with a list left on a branch nobody can change", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: ['!prod.json', '!keys/']\n"})
		ctx, notes := WithNotes(context.Background())
		j := model.Job{ID: "j", Command: "true", WorkDir: old}
		if _, err := ShipProject(ctx, NewClient(state), nil, &j); err != nil {
			t.Fatal(err)
		}
		// What goes is named as the job is sent, and in its log.
		for where, said := range map[string]string{"takt run": strings.Join(notes.Lines(), "\n"), "the log": strings.Join(excludeLines(state, j), "\n")} {
			if !strings.Contains(said, "is sent: keys/live.pem, prod.json") {
				t.Errorf("%s: %s", where, said)
			}
		}
		if !gitship.Filtered(j.RepoID) {
			t.Errorf("with its history, to %s", j.RepoID)
		}
	})
	t.Run("the list says the same, ! included", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		for _, dir := range []string{main, old} {
			write(t, dir, map[string]string{"takt.yml": "exclude: [prod.json, '*.pem', '!keys/live.pem']\n"})
		}
		gitIn(t, main, "commit", "-q", "--amend", "-am", "list")
		if j := sent(t, old, state); len(j.ExcludeBack) > 0 {
			t.Errorf("taken back %q", j.ExcludeBack)
		}
	})
	t.Run("files this branch never had", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, main, map[string]string{"takt.yml": "exclude: new.json\n"})
		gitIn(t, main, "commit", "-q", "--amend", "-am", "list")
		sent(t, old, state)
	})
	t.Run("a broken takt.yml without a list", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, main, map[string]string{"takt.yml": "image: [\n"})
		gitIn(t, main, "commit", "-q", "--amend", "-am", "broken")
		sent(t, old, state)
	})
}
