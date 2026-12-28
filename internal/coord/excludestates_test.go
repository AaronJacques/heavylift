package coord

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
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

// linkOut leaves nothing of the clone's list but a branch, linked, where
// takt.yml is a link to target. dir is the main checkout.
func linkOut(t *testing.T, dir, target string) {
	t.Helper()
	gitIn(t, dir, "checkout", "-qfB", "linked", "old")
	_ = os.Remove(filepath.Join(dir, "takt.yml"))
	if err := os.Symlink(filepath.FromSlash(target), filepath.Join(dir, "takt.yml")); err != nil {
		t.Skip(err)
	}
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-qm", "link")
	gitIn(t, dir, "checkout", "-q", "--detach", "HEAD~1")
	gitIn(t, dir, "branch", "-qfD", "main")
}

func shipFrom(dir, state string, with ...string) (model.Job, error) {
	j := model.Job{ID: "j", Command: "true", WorkDir: dir, WithDirs: with}
	_, err := ShipProject(context.Background(), NewClient(state), nil, &j)
	return j, err
}

// refused wants dir's job refused with each of say, and nothing sent. No message
// speaks of an entry that lets a file go: whoever acts on it would send that.
// Nor of an empty line, unless say has it.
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
	if strings.Contains(err.Error(), `"!`) {
		t.Errorf("it offers an entry: %v", err)
	}
	const line = "an empty line is enough"
	if strings.Contains(err.Error(), line) && !strings.Contains(strings.Join(say, "\n"), line) {
		t.Errorf("it offers an empty line: %v", err)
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
		refused(t, old, state, nil, "keys/live.pem", `Add "keys/live.pem" to exclude in `+filepath.Join(old, "takt.yml"))
	})
	t.Run("a ! that is wider than the other list's", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"keys/dev.pem": "dev\n", "takt.yml": "exclude: [prod.json, '*.pem', '!keys/*.pem']\n"})
		write(t, main, map[string]string{"takt.yml": "exclude: [prod.json, '*.pem', '!keys/dev.pem']\n"})
		gitIn(t, main, "commit", "-q", "--amend", "-am", "list")
		refused(t, old, state, nil, "keys/live.pem would", "may be older than that list", `Take that entry out, or write "/keys/live.pem" after it`)
	})
	t.Run("a ! for another file", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: [prod.json, '!keys/live.pem']\n"})
		refused(t, old, state, nil, "keys/live.pem", `"keys/"`)
	})
	t.Run("only !, and one takes nothing back", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: ['!prod.json', '!keys']\n"})
		refused(t, old, state, nil, "keys/live.pem", `exclude "keys/" in`, `Add "keys/" to exclude in `+filepath.Join(old, "takt.yml"))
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
	t.Run("a link out of the repository, in the commit", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		linkOut(t, main, "../shared.yml")
		write(t, filepath.Dir(main), map[string]string{"shared.yml": "exclude: [prod.json, keys/]\n"})
		refused(t, old, state, nil, "takt.yml of the branch linked")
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
	t.Run("git replace hides the history that has the file", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		gitIn(t, old, "rm", "-rq", "prod.json", "keys")
		gitIn(t, old, "commit", "-qm", "gone")
		gitIn(t, old, "replace", "--graft", "HEAD")
		if log := gitIn(t, old, "log", "--format=%s"); log != "gone" {
			t.Fatalf("git still shows %q", log)
		}
		refused(t, old, state, nil, "in the git history")
	})
	t.Run("git replace shows another folder in place of the one with the file", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, main, map[string]string{"empty/a": "a\n"})
		gitIn(t, main, "add", "empty")
		gitIn(t, main, "commit", "-qm", "empty")
		gitIn(t, old, "rm", "-q", "prod.json")
		gitIn(t, old, "commit", "-qm", "keys only")
		gitIn(t, old, "replace", "HEAD:keys", "main:empty")
		refused(t, old, state, nil, "keys/live.pem")
	})
	// moved has prod.json in config/prod/ on main, which keeps that folder.
	moved := func(t *testing.T, list string) (main, old, state string) {
		main, old, state = cloneWithAnOldBranch(t)
		_ = os.MkdirAll(filepath.Join(main, "config", "prod"), 0o755)
		gitIn(t, main, "mv", "prod.json", "config/prod/prod.json")
		write(t, main, map[string]string{"takt.yml": "exclude: [config/prod/]\n"})
		gitIn(t, main, "add", "-A")
		gitIn(t, main, "commit", "-q", "--amend", "-m", "list")
		if list != "" {
			write(t, old, map[string]string{"takt.yml": "exclude: " + list + "\n"})
		}
		return main, old, state
	}
	for name, list := range map[string]string{"no list": "", "a shorter list": "keys/", "main's list": "config/prod/"} {
		t.Run("the file has its old name here, "+name, func(t *testing.T) {
			_, old, state := moved(t, list)
			want := []string{"prod.json has the content of config/prod/prod.json", `exclude "config/prod/" in`}
			if name == "main's list" {
				want = []string{"prod.json has the content that config/prod/prod.json had in another commit", filepath.Join(old, "takt.yml"), "change something in prod.json, an empty line is enough"}
			}
			refused(t, old, state, nil, append(want, "take it out of prod.json, move prod.json out of this checkout, or give it a name that exclude keeps here")...)
		})
	}
	t.Run("the file had its old name in the history", func(t *testing.T) {
		_, old, state := moved(t, "")
		gitIn(t, old, "rm", "-q", "prod.json")
		gitIn(t, old, "commit", "-qm", "gone")
		refused(t, old, state, nil, "prod.json in the git history has the content of", "Bring that exclude into "+filepath.Join(old, "takt.yml"))
	})
	// main has *.orig on its list, and a README.md.orig like the README.md here.
	t.Run("a harmless copy, until the list lets it go", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, main, map[string]string{"README.md": "hello\n", "README.md.orig": "hello\n", "takt.yml": "exclude: ['*.orig']\n"})
		gitIn(t, main, "add", "-A")
		gitIn(t, main, "commit", "-q", "--amend", "-m", "list")
		write(t, old, map[string]string{"README.md": "hello\n"})
		refused(t, old, state, nil, "README.md has the content of README.md.orig", "take it out of README.md")
		write(t, old, map[string]string{"takt.yml": "exclude: ['*.orig']\n"})
		_, err := shipFrom(old, state)
		if err == nil || !strings.Contains(err.Error(), "README.md has the content that README.md.orig had") || strings.Contains(err.Error(), `"README.md"`) || strings.Contains(err.Error(), "!README.md\"") {
			t.Errorf("%v", err)
		}
		// As the project's owner may decide, by the manual.
		write(t, old, map[string]string{"takt.yml": "exclude: ['!*.orig', '*.orig', '!/README.md.orig']\n", "b.orig": "stays\n"})
		if j, err := shipFrom(old, state); err != nil || j.Excluded != 1 {
			t.Errorf("%+v %v", j, err)
		}
	})
	// The other branch has the file itself here too, with a newer content.
	t.Run("a harmless copy of what a file of this checkout had", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, main, map[string]string{"example.txt": "changeme\n", "keys/live.pem": "changeme\n", "takt.yml": "exclude: [prod.json, keys/]\n"})
		gitIn(t, main, "add", "-A")
		gitIn(t, main, "commit", "-q", "--amend", "-m", "list")
		write(t, old, map[string]string{"example.txt": "changeme\n", "takt.yml": "exclude: [prod.json, '*.pem']\n"})
		refused(t, old, state, nil, "example.txt has the content that keys/live.pem had in another commit", "change something in example.txt, an empty line is enough")
	})
	t.Run("beside one that can't be read", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, main, map[string]string{"takt.yml": "<<<<<<< HEAD\nexclude: [prod.json]\n=======\n"})
		refused(t, old, state, nil, "must stay on this machine", "takt.yml of the branch main")
	})
	t.Run("beside one whose server can't be reached", func(t *testing.T) {
		_, clone, state := cloneWithoutItsServer(t)
		gitIn(t, clone, "checkout", "-qb", "mine")
		write(t, clone, map[string]string{"takt.yml": "exclude: a.txt\n"})
		gitIn(t, clone, "add", "takt.yml")
		gitIn(t, clone, "commit", "-qm", "mine")
		gitIn(t, clone, "checkout", "-q", "old")
		// Git comes to it after origin's, which are missing.
		gitIn(t, clone, "update-ref", "refs/remotes/zz/mine", "mine")
		gitIn(t, clone, "branch", "-qD", "mine")
		refused(t, clone, state, nil, "a.txt", "takt.yml of the branch zz/mine")
	})
	t.Run("one without its dashes", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		gitIn(t, main, "checkout", "-q", "--detach", "HEAD~1")
		gitIn(t, main, "branch", "-qD", "main")
		write(t, main, map[string]string{"takt.yml": "exclude:\n  prod.json\n  keys/\n"})
		refused(t, old, state, nil, "must stay on this machine", `exclude "prod.json keys/" in`, "one a line")
	})
}

// Someone does what each message says, one after the other, and the file that
// exclude names is here all the time: what it holds never leaves.
func TestDoingAsTheMessagesSayKeepsAnExcludedFileHere(t *testing.T) {
	main, _, state := cloneWithAnOldBranch(t)
	const list = "exclude: [prod.json, keys/]\n"
	write(t, main, map[string]string{"prod.json": "changeme\n", "prod.example.json": "changeme\n", "takt.yml": list})
	gitIn(t, main, "add", "-A")
	gitIn(t, main, "commit", "-qm", "example")
	write(t, main, map[string]string{"prod.json": "MARK-real\n"})
	entries := regexp.MustCompile(`"!?/?prod\.json"`)
	holdsNone := func(when string) {
		t.Helper()
		_ = os.MkdirAll(state, 0o755)
		if found, _ := holding(t, state, []string{"MARK-real"}); len(found) > 0 {
			t.Errorf("%s: %v", when, found)
		}
	}
	// The placeholder is no secret, and the message still has no entry for it.
	refused(t, main, state, nil, "prod.example.json has the content that prod.json had in the last commit", "change something in prod.example.json, an empty line is enough")
	// One that has an entry all the same, from an older message.
	write(t, main, map[string]string{"takt.yml": "exclude: [prod.json, keys/, '!/prod.json']\n"})
	_, err := shipFrom(main, state)
	if err == nil || !strings.Contains(err.Error(), "prod.json would be sent") || !strings.Contains(err.Error(), `Take that entry out, or write "/prod.json" after it`) {
		t.Fatalf("%v", err)
	}
	holdsNone("with the entry")
	after := entries.FindAllString(err.Error()[strings.Index(err.Error(), "Take that entry out"):], 1)
	write(t, main, map[string]string{"takt.yml": "exclude: [prod.json, keys/, '!/prod.json', " + after[0] + "]\n"})
	_, err = shipFrom(main, state)
	if err == nil || !strings.Contains(err.Error(), "prod.example.json has the content") || strings.Contains(err.Error(), `"!`) {
		t.Fatalf("%v", err)
	}
	write(t, main, map[string]string{"prod.example.json": "changeme\n\n"})
	gitIn(t, main, "commit", "-qam", "as the messages say")
	if j, err := shipFrom(main, state); err != nil || j.Excluded != 2 {
		t.Errorf("%d stayed, %v", j.Excluded, err)
	}
	if found, n := holding(t, state, []string{"changeme"}); len(found) == 0 || n == 0 {
		t.Error("nothing was sent")
	}
	holdsNone("at the end")

	// Nor does a list go unnoticed that everyone has with such an entry.
	write(t, main, map[string]string{"takt.yml": list})
	gitIn(t, main, "commit", "-qam", "list")
	write(t, main, map[string]string{"takt.yml": "exclude: [prod.json, keys/, '!/prod.json']\n"})
	pre, err := PreviewExclude(main, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "prod.json would be sent") {
		t.Errorf("%+v %v", pre, err)
	}
	gitIn(t, main, "commit", "-qam", "everywhere")
	if pre, err = PreviewExclude(main, nil, nil); err != nil || !slices.Equal(pre.Let, []string{`prod.json ("!/prod.json")`}) {
		t.Errorf("takt doctor: %q %v", pre.Let, err)
	}
	ctx, notes := WithNotes(context.Background())
	j := model.Job{ID: "j", Command: "true", WorkDir: main}
	if _, err := ShipProject(ctx, NewClient(t.TempDir()), nil, &j); err != nil {
		t.Fatal(err)
	}
	if said := strings.Join(notes.Lines(), "\n"); !strings.Contains(said, `so they are sent: prod.json ("!/prod.json")`) {
		t.Errorf("takt run: %s", said)
	}
}

// The file is on main only, and what a message says on another branch sends it
// neither there nor from main once the two are merged.
func TestDoingAsAMessageSaysOnABranchWithoutTheFileKeepsItHere(t *testing.T) {
	for name, list := range map[string]string{"with the list": "exclude: [prod.json, keys/]\n", "with a shorter one": "exclude: keys/\n"} {
		t.Run(name, func(t *testing.T) {
			main, old, state := cloneWithAnOldBranch(t)
			// old had what prod.json held first, under another name.
			gitIn(t, old, "rm", "-rq", "--cached", "prod.json", "keys")
			gitIn(t, old, "clean", "-fdq")
			write(t, old, map[string]string{"example.json": "secret\n", "takt.yml": list})
			gitIn(t, old, "add", "-A")
			gitIn(t, old, "commit", "-qm", "example")
			say, does := "change something in example.json, an empty line is enough", "secret\n\n"
			if name == "with a shorter one" { // by main's list, whose prod.json holds that now
				say, does = "take it out of example.json", "changeme\n"
			}
			refused(t, old, state, nil, "example.json has the content", say)

			write(t, old, map[string]string{"example.json": does})
			gitIn(t, old, "commit", "-qam", "as the message says")
			if _, err := shipFrom(old, state); err != nil {
				t.Fatal(err)
			}
			write(t, main, map[string]string{"prod.json": "MARK-real\n"})
			gitIn(t, main, "commit", "-qam", "real")
			gitIn(t, main, "merge", "-q", "-s", "ours", "-m", "merge", "old")
			gitIn(t, main, "checkout", "-q", "old", "--", "example.json")
			if j, err := shipFrom(main, state); err != nil || j.Excluded != 2 {
				t.Errorf("%d stayed, %v", j.Excluded, err)
			}
			if found, n := holding(t, state, []string{"MARK-real"}); len(found) > 0 || n == 0 {
				t.Errorf("%v in %d", found, n)
			}
		})
	}
}

// cloneWithoutItsServer is a clone of cloneWithAnOldBranch's main, on old,
// with the files of old only, and what it was cloned from is gone.
func cloneWithoutItsServer(t *testing.T) (main, clone, state string) {
	t.Helper()
	main, old, state := cloneWithAnOldBranch(t)
	gitIn(t, main, "config", "uploadpack.allowFilter", "true")
	gitIn(t, main, "checkout", "-qb", "next")
	gitIn(t, main, "commit", "-q", "--allow-empty", "-m", "next")
	gitIn(t, main, "checkout", "-q", "main")
	clone = filepath.Join(filepath.Dir(old), "clone")
	gitIn(t, filepath.Dir(old), "clone", "-q", "--filter=blob:none", "-b", "old", "file://"+filepath.ToSlash(main), clone)
	if err := os.Rename(main, main+".off"); err != nil {
		t.Fatal(err)
	}
	return main, clone, state
}

// A project without a list that anyone can read is never stopped, whatever
// another branch or worktree looks like: takt run and takt doctor say so.
func TestWhatCannotBeReadElsewhereStopsNothing(t *testing.T) {
	warned := func(t *testing.T, dir, state string, say ...string) {
		t.Helper()
		ctx, notes := WithNotes(context.Background())
		j := model.Job{ID: "j", Command: "true", WorkDir: dir}
		if _, err := ShipProject(ctx, NewClient(state), nil, &j); err != nil {
			t.Error(err)
		}
		pre, err := PreviewExclude(dir, nil, nil)
		if err != nil || pre.Applies {
			t.Errorf("takt doctor: %+v %v", pre, err)
		}
		for _, said := range []string{strings.Join(notes.Lines(), "\n"), strings.Join(pre.Unread, "\n")} {
			for _, s := range say {
				if !strings.Contains(said, s) {
					t.Errorf("%q isn't in: %s", s, said)
				}
			}
			if len(say) == 0 && (strings.Contains(said, "exclude") || strings.Contains(said, "worktree")) {
				t.Errorf("said: %s", said)
			}
		}
	}
	// noList leaves nothing of the list but what yml says, in main's folder.
	noList := func(t *testing.T, yml string) (main, old, state string) {
		main, old, state = cloneWithAnOldBranch(t)
		gitIn(t, main, "checkout", "-q", "--detach", "HEAD~1")
		gitIn(t, main, "branch", "-qD", "main")
		write(t, main, map[string]string{"takt.yml": yml})
		return main, old, state
	}
	t.Run("the server can't be reached", func(t *testing.T) {
		_, clone, state := cloneWithoutItsServer(t)
		warned(t, clone, state, "takt.yml of the branch origin/", "(and 2 more) can't be read") // HEAD, main and next
	})
	t.Run("a merge conflict", func(t *testing.T) {
		main, old, state := noList(t, "<<<<<<< HEAD\nexclude: [prod.json]\n=======\n")
		warned(t, old, state, "takt.yml of "+main, "What only that list names is sent")
	})
	for name, yml := range map[string]string{
		"no } at the end":   "{image: x, exclude: [prod.json]\n",
		"a BOM, broken":     "\ufeffexclude: [prod.json]\nimage: [\n",
		"a table, broken":   "windows = { exclude = [\"prod.json\"] }\nimage: [\n",
		"no colon after it": "image: x\nexclude\n  - prod.json\n",
	} {
		t.Run(name, func(t *testing.T) {
			main, old, state := noList(t, yml)
			warned(t, old, state, "takt.yml of "+main, "What only that list names is sent")
		})
	}
	t.Run("a misspelled key", func(t *testing.T) {
		main, old, state := noList(t, "excludes: [prod.json]\n")
		warned(t, old, state, "takt.yml of "+main, "excludes")
	})
	t.Run("broken, and the word is in a command", func(t *testing.T) {
		_, old, state := noList(t, "image: [\nprepare: rsync --exclude node_modules --exclude=dist a b\n")
		warned(t, old, state)
	})
	t.Run("a folder's broken one, and the word is in a command", func(t *testing.T) {
		_, old, state := noList(t, "image: x\n")
		write(t, old, map[string]string{"apps/takt.yml": "image: [\nprepare: rsync --exclude node_modules a b\n"})
		warned(t, old, state)
	})
	for _, to := range []string{"../shared.yml", "ci/ignored.yml", "/dev/null"} {
		t.Run("a link to a file that isn't here, "+to, func(t *testing.T) {
			main, old, state := cloneWithAnOldBranch(t)
			linkOut(t, main, to)
			warned(t, old, state, "takt.yml of the branch linked", "can't be read: it is a link", "that one doesn't hold")
		})
	}
	t.Run("a link to a file without a list", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		linkOut(t, main, "../shared.yml")
		write(t, filepath.Dir(main), map[string]string{"shared.yml": "image: x\n"})
		warned(t, old, state)
	})
	t.Run("a worktree that isn't there", func(t *testing.T) {
		main, old, state := noList(t, "exclude: prod.json\n")
		away := main + ".away"
		if err := os.Rename(old, away); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(main, "takt.yml"))
		warned(t, main, state) // no list anywhere: nothing to miss
		gitIn(t, main, "checkout", "-qb", "listed")
		write(t, main, map[string]string{"takt.yml": "exclude: other.json\n"})
		gitIn(t, main, "add", "takt.yml")
		gitIn(t, main, "commit", "-qm", "list")
		gitIn(t, main, "checkout", "-q", "--detach", "HEAD~1")
		warned(t, main, state, "the worktree "+old+" isn't there", "git worktree prune")
		gitIn(t, main, "worktree", "lock", old)
		warned(t, main, state)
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
	// The branch with the list is gone, for good or from this clone only.
	// The job goes, as every file is meant to, and without the history.
	idle := func(t *testing.T, dir, state string, say ...string) {
		t.Helper()
		ctx, notes := WithNotes(context.Background())
		j := model.Job{ID: "j", Command: "true", WorkDir: dir}
		if _, err := ShipProject(ctx, NewClient(state), nil, &j); err != nil {
			t.Fatal(err)
		}
		if !gitship.Filtered(j.RepoID) || j.Excluded != 0 || len(j.ExcludeBack) > 0 {
			t.Errorf("%d files stayed, %q taken back, sent to %s", j.Excluded, j.ExcludeBack, j.RepoID)
		}
		pre, err := PreviewExclude(dir, nil, nil)
		if err != nil {
			t.Errorf("takt doctor: %v", err)
		}
		for where, said := range map[string]string{"takt run": strings.Join(notes.Lines(), "\n"), "takt doctor": strings.Join(pre.Unread, "\n")} {
			for _, s := range say {
				if !strings.Contains(said, s) {
					t.Errorf("%s: %q isn't in: %s", where, s, said)
				}
			}
		}
	}
	t.Run("ended, and the branch with the list was deleted", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: ['!prod.json', '!keys/', '!Client Data/']\n"})
		gitIn(t, main, "checkout", "-q", "--detach", "HEAD~1")
		gitIn(t, main, "branch", "-qD", "main")
		idle(t, old, state, "nothing stays on this machine: remove exclude from it", filepath.Join(old, "takt.yml"))
	})
	t.Run("ended, in a clone of one branch", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: ['!prod.json', '!keys/']\n"})
		gitIn(t, old, "add", "-A")
		gitIn(t, old, "commit", "-qm", "ended")
		clone := filepath.Join(filepath.Dir(old), "clone")
		gitIn(t, old, "clone", "-q", "--single-branch", "-b", "old", "file://"+filepath.ToSlash(old), clone)
		idle(t, clone, state, "remove exclude from it")
	})
	t.Run("ended, and one entry has nothing left to take back", func(t *testing.T) {
		_, old, state := cloneWithAnOldBranch(t)
		write(t, old, map[string]string{"takt.yml": "exclude: ['!prod.json', '!keys/', '!old.json']\n"})
		ctx, notes := WithNotes(context.Background())
		j := model.Job{ID: "j", Command: "true", WorkDir: old}
		if _, err := ShipProject(ctx, NewClient(state), nil, &j); err != nil {
			t.Fatal(err)
		}
		if said := strings.Join(notes.Lines(), "\n"); !strings.Contains(said, `takes back ["!old.json"], which no other`) || len(j.ExcludeBack) != 2 {
			t.Errorf("taken back %q: %s", j.ExcludeBack, said)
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
	t.Run("a file that was moved, taken back or listed by its old name", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		_ = os.MkdirAll(filepath.Join(main, "config", "prod"), 0o755)
		gitIn(t, main, "mv", "prod.json", "config/prod/prod.json")
		write(t, main, map[string]string{"config/prod/empty.json": "{}\n", "takt.yml": "exclude: [config/prod/]\n"})
		gitIn(t, main, "add", "-A")
		gitIn(t, main, "commit", "-q", "--amend", "-m", "list")
		write(t, old, map[string]string{"other.json": "{}\n", "takt.yml": "exclude: ['!config/prod/']\n"})
		if j := sent(t, old, state); !slices.Equal(j.ExcludeBack, []string{"prod.json"}) {
			t.Errorf("taken back %q", j.ExcludeBack)
		}
		write(t, old, map[string]string{"takt.yml": "exclude: [config/prod/, prod.json]\n"})
		sent(t, old, state)
	})
	t.Run("a space in a name", func(t *testing.T) {
		main, old, state := cloneWithAnOldBranch(t)
		write(t, main, map[string]string{"Client Data/x": "a client\n", "takt.yml": "exclude: ['Client Data/', 'my notes/', .gitignore]\n", ".gitignore": "my notes/\n", "my notes/a": "x\n"})
		gitIn(t, main, "add", "-A")
		gitIn(t, main, "commit", "-q", "--amend", "-m", "list")
		write(t, old, map[string]string{"src/Data/x.go": "x\n", "notes/a": "a\n"})
		sent(t, old, state)
		gitIn(t, main, "rm", "-rq", "Client Data") // an earlier commit had it
		gitIn(t, main, "commit", "-qm", "gone")
		sent(t, old, state)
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

// The default branch goes along as it was when the lists were held against
// it, not as a git fetch leaves it while the snapshot is on its way.
func TestTheDefaultBranchGoesAsItWasChecked(t *testing.T) {
	t.Setenv("GIT_CONFIG_PARAMETERS", "'gc.auto=0' 'maintenance.auto=false'")
	c, cfg := remoteFleet(t)
	app := gitRepo(t, map[string]string{"a.txt": "a\n", "Dockerfile": "FROM scratch\n"})
	checked := gitIn(t, app, "rev-parse", "HEAD")
	gitIn(t, app, "update-ref", "refs/remotes/origin/main", checked)
	gitIn(t, app, "checkout", "-qb", "next")
	write(t, app, map[string]string{"takt.yml": "exclude: prod.json\n", "prod.json": "MARK\n"})
	gitIn(t, app, "add", "-A")
	gitIn(t, app, "commit", "-qm", "list")
	fetched := gitIn(t, app, "rev-parse", "HEAD")
	gitIn(t, app, "checkout", "-q", "-")
	gitIn(t, app, "branch", "-qD", "next")

	orig := writeBundle
	writeBundle = func(repoRoot, ref, sha string, known []string, w io.Writer) error {
		gitIn(t, app, "update-ref", "refs/remotes/origin/main", fetched)
		return orig(repoRoot, ref, sha, known, w)
	}
	t.Cleanup(func() { writeBundle = orig })
	j := model.Job{ID: "j", Command: "true", WorkDir: app}
	if _, err := ShipProject(context.Background(), NewRemoteClient(cfg), nil, &j); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(c.stateDir, "repos", j.RepoID+".git")
	if got := gitIn(t, store, "rev-parse", j.BaseRef); j.BaseBranch != "main" || got != checked {
		t.Errorf("%s of %s was sent, want %s", got, j.BaseBranch, checked)
	}
	if found, n := holding(t, c.stateDir, []string{"MARK"}); len(found) > 0 || n == 0 {
		t.Errorf("found %v in %d objects", found, n)
	}
}
