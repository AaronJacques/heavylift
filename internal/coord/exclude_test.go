package coord

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/container"
	"takt.now/takt/internal/gitship"
	"takt.now/takt/internal/model"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "-c", "protocol.file.allow=always"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// holding says where below dir each needle is: every file as it is, and
// every object of every git repository there, reachable or not, packed or
// not, borrowed ones included. A file it can't look into counts as found.
func holding(t *testing.T, dir string, needles []string) (found map[string]string, objects int) {
	t.Helper()
	found = map[string]string{}
	look := func(where string, b []byte) {
		for _, n := range needles {
			if bytes.Contains(b, []byte(n)) {
				found[n] = where
			}
		}
	}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if st, err := os.Stat(filepath.Join(p, "objects")); err == nil && st.IsDir() {
				out, err := exec.Command("git", "-c", "safe.directory=*", "--git-dir", p, "cat-file", "--batch-all-objects", "--batch", "--unordered").Output()
				if err != nil {
					t.Fatalf("read every object of %s: %v", p, err)
				}
				objects += bytes.Count(out, []byte(" blob "))
				look("an object in "+p, out)
			}
			return nil
		}
		if d.Type().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			b, closed := unpacked(p, b)
			look(p, b)
			if closed {
				found["a pack or bundle left over"] = p
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found, objects
}

// unpacked is b, the file p, as the search can read it: what is in a gzipped
// tar too. closed says it can't be, a pack or a bundle: git reads the objects
// of the packs it knows, and any other is left over from a transfer.
func unpacked(p string, b []byte) (text []byte, closed bool) {
	if bytes.HasPrefix(b, []byte{0x1f, 0x8b}) {
		gz, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return b, true
		}
		all, err := io.ReadAll(gz)
		return append(all, b...), err != nil
	}
	known, _ := filepath.Match("pack-*.pack", filepath.Base(p))
	known = known && filepath.Base(filepath.Dir(p)) == "pack"
	return b, bytes.HasPrefix(b, []byte("PACK")) && !known || bytes.HasPrefix(b, []byte("# v2 git bundle")) || bytes.HasPrefix(b, []byte("# v3 git bundle"))
}

func TestTheSearchLooksIntoWhatIsLeftOver(t *testing.T) {
	repo := gitRepo(t, map[string]string{"prod.json": "MARK\n"})
	gitIn(t, repo, "gc", "-q")
	packs, _ := filepath.Glob(filepath.Join(repo, ".git", "objects", "pack", "*.pack"))
	if len(packs) != 1 {
		t.Fatal(packs)
	}
	pack, err := os.ReadFile(packs[0])
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "b")
	gitIn(t, repo, "bundle", "create", "-q", bundle, "HEAD")
	bundled, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"artifacts/j.tar.gz":                         string(artifactsTar(t, map[string]string{"a/prod.json": "MARK\n"})),
		"repos/upload-1.bundle":                      string(bundled),
		"repos/w.git/objects/pack/tmp_pack_x1":       string(pack),
		"repos/w.git/objects/pack/tmp_x/pack-1.pack": string(pack),
	} {
		dir := t.TempDir()
		gitIn(t, dir, "init", "-q", "--bare", "repos/w.git")
		write(t, dir, map[string]string{name: body})
		if found, _ := holding(t, dir, []string{"MARK"}); len(found) == 0 {
			t.Errorf("nothing found in %s", name)
		}
	}
}

// The promise of exclude: once a job is shipped, neither the coordinator
// nor the worker holds the content of a file it names: not today's, not an
// uncommitted edit's, not an old commit's, not a deleted file's, and not
// that of a submodule or a --with repository.
func TestExcludedContentReachesNoOtherMachine(t *testing.T) {
	t.Setenv("GIT_CONFIG_PARAMETERS", "'gc.auto=0' 'maintenance.auto=false'")
	cache := t.TempDir()
	t.Setenv("TAKT_CACHE_DIR", cache)
	c, cfg := remoteFleet(t)
	linkWorker(t, c, "w1", false)
	cl := NewRemoteClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	base := t.TempDir()
	app, lib, tools := filepath.Join(base, "webapp"), filepath.Join(base, "libsrc"), filepath.Join(base, "tools")
	like := strings.Repeat("\"key\": \"a value both files share\"\n", 400) // so git packs prod.json and dev.json as deltas of one another
	for _, d := range []string{app, lib, tools} {
		_ = os.MkdirAll(d, 0o755)
		gitIn(t, d, "init", "-q", "-b", "main")
	}
	write(t, lib, map[string]string{"lib.c": "int x;\n", "keys/dev.pem": "MARK-lib-old\n"})
	gitIn(t, lib, "add", "-A")
	gitIn(t, lib, "commit", "-qm", "one")
	write(t, lib, map[string]string{"keys/dev.pem": "MARK-lib-new\n"})
	gitIn(t, lib, "commit", "-qam", "two")

	write(t, tools, map[string]string{"tool.sh": "true\n", "token.txt": "MARK-tools\n", "takt.yml": "exclude: token.txt\n"})
	gitIn(t, tools, "add", "-A")
	gitIn(t, tools, "commit", "-qm", "one")

	write(t, app, map[string]string{"prod.json": like + "MARK-old\n", "dev.json": like + "dev\n", "gone.p12": "MARK-gone\n", "Dockerfile": "FROM scratch\nCOPY . .\n"})
	gitIn(t, app, "add", "-A")
	gitIn(t, app, "commit", "-qm", "one")
	gitIn(t, app, "rm", "-q", "gone.p12")
	write(t, app, map[string]string{"prod.json": like + "MARK-new\n"})
	gitIn(t, app, "submodule", "-q", "add", lib, "vendor/lib")
	write(t, app, map[string]string{"takt.yml": "exclude: [prod.json, '*.p12', vendor/lib/keys/]\nwith: ../tools\n"})
	gitIn(t, app, "add", "-A")
	gitIn(t, app, "commit", "-qm", "two")
	gitIn(t, app, "update-ref", "refs/remotes/origin/main", "HEAD") // the default branch, which ships with a job otherwise
	gitIn(t, app, "gc", "-q", "--aggressive", "--prune=now")
	write(t, app, map[string]string{"prod.json": like + "MARK-uncommitted\n", "config/PROD.json": "MARK-untracked\n"})

	marks := []string{"MARK-old", "MARK-new", "MARK-gone", "MARK-uncommitted", "MARK-untracked", "MARK-lib-old", "MARK-lib-new", "MARK-tools"}
	ship := func(id string) model.Job {
		t.Helper()
		nctx, notes := WithNotes(ctx)
		j := model.Job{ID: id, Command: "true", WorkDir: app}
		if _, err := ShipProject(nctx, cl, nil, &j); err != nil {
			t.Fatal(err)
		}
		t.Logf("notes: %q", notes.Lines())
		if err := c.shipBundle(ctx, model.Machine{Name: "w1"}, j); err != nil {
			t.Fatal(err)
		}
		for i, r := range append([]model.WithRepo{{RepoID: j.RepoID, SnapshotRef: j.SnapshotRef}}, j.With...) {
			job := id + string(rune('a'+i))
			if _, _, err := gitship.WorkerClone("", r.RepoID, "", r.SnapshotRef, job); err != nil {
				t.Fatal(err)
			}
			if _, err := gitship.WorkerCheckout("", r.RepoID, "", r.SnapshotRef, job+"-native"); err != nil {
				t.Fatal(err)
			}
		}
		return j
	}
	check := func() {
		t.Helper()
		for _, dir := range []string{c.stateDir, cache} {
			found, objects := holding(t, dir, marks)
			for mark, where := range found {
				t.Errorf("%s: %s", mark, where)
			}
			if objects == 0 {
				t.Errorf("no object found below %s: the search looks in the wrong place", dir)
			}
		}
	}
	j := ship("j1")
	check()
	if j.Excluded != 4 || j.BaseRef != "" {
		t.Errorf("%d files excluded, base %q; want 4 and none", j.Excluded, j.BaseRef)
	}
	if found, _ := holding(t, cache, []string{"dev\n"}); len(found) == 0 {
		t.Error("the files exclude doesn't name are missing too")
	}
	// Again after an edit: what is new goes on top of the last snapshot.
	write(t, app, map[string]string{"dev.json": like + "dev two\n"})
	ship("j2")
	check()

	// The same search finds every one of them where they do belong.
	if found, _ := holding(t, base, marks); len(found) != len(marks) {
		t.Errorf("the search finds only %v in the source", found)
	}
}

// A machine that got the project whole before keeps that in the old store;
// the new one starts clean, and nothing goes into the old one any more.
// That holds for a laptop's snapshots over HTTPS and for those made on the
// coordinator's own machine.
func TestExcludeStartsAStoreOfItsOwn(t *testing.T) {
	t.Setenv("GIT_CONFIG_PARAMETERS", "'gc.auto=0' 'maintenance.auto=false'")
	t.Run("over HTTPS", func(t *testing.T) {
		c, cfg := remoteFleet(t)
		storeOfItsOwn(t, NewRemoteClient(cfg), c)
	})
	t.Run("on the coordinator", func(t *testing.T) {
		c, err := New(Config{StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		storeOfItsOwn(t, NewClient(c.stateDir), c)
	})
}

func storeOfItsOwn(t *testing.T, cl *Client, c *Coordinator) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	app := gitRepo(t, map[string]string{"prod.json": "MARK-prod\n", "a.txt": "a\n", "Dockerfile": "FROM scratch\n"})
	ship := func() (model.Job, error) {
		j := model.Job{ID: "j", Command: "true", WorkDir: app}
		_, err := ShipProject(ctx, cl, nil, &j)
		return j, err
	}
	repos := filepath.Join(c.stateDir, "repos")
	whole, err := ship()
	if err != nil {
		t.Fatal(err)
	}
	if found, _ := holding(t, filepath.Join(repos, whole.RepoID+".git"), []string{"MARK-prod"}); len(found) == 0 {
		t.Fatal("without exclude the store should hold the file")
	}
	write(t, app, map[string]string{"takt.yml": "exclude: prod.json\n"})
	part, err := ship()
	if err != nil {
		t.Fatal(err)
	}
	if part.RepoID == whole.RepoID {
		t.Fatalf("both went to %s", part.RepoID)
	}
	if found, n := holding(t, filepath.Join(repos, part.RepoID+".git"), []string{"MARK-prod"}); len(found) > 0 || n == 0 {
		t.Fatalf("the new store holds %v of %d objects", found, n)
	}
	// A branch without exclude, or a takt that doesn't know it.
	if err := os.Remove(filepath.Join(app, "takt.yml")); err != nil {
		t.Fatal(err)
	}
	write(t, app, map[string]string{"b.txt": "later\n"})
	if _, err := ship(); err == nil || !strings.Contains(err.Error(), "exclude") {
		t.Fatalf("a snapshot without exclude was taken: %v", err)
	}
	if found, _ := holding(t, repos, []string{"later"}); len(found) > 0 {
		t.Fatalf("something was sent before the refusal: %v", found)
	}
	// The refusal outlives the stores, which go when no job uses them.
	c.collectStores(time.Now().Add(2 * StoreMaxAge))
	if left, _ := filepath.Glob(filepath.Join(repos, "*.git")); len(left) > 0 {
		t.Fatalf("stores left: %v", left)
	}
	if _, err := ship(); err == nil || !strings.Contains(err.Error(), "exclude") {
		t.Fatalf("a snapshot without exclude was taken after the stores went: %v", err)
	}
}

// Asking for a store that only a list would have, or sending it something
// that is no snapshot, doesn't shut the project's own snapshots out.
func TestOnlyASnapshotUnderExcludeShutsOutTheOthers(t *testing.T) {
	c, cfg := remoteFleet(t)
	cl := NewRemoteClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	app := gitRepo(t, map[string]string{"a.txt": "a\n", "Dockerfile": "FROM scratch\n"})
	root, err := gitship.RepoRoot(app)
	if err != nil {
		t.Fatal(err)
	}
	id, sha := gitship.RepoID(root), gitIn(t, app, "rev-parse", "HEAD")
	under := id + "-x00000000"
	var haves []string
	if err := cl.doJSON(ctx, "GET", "/repos/"+under+"/haves", nil, &haves); err != nil {
		t.Fatal(err)
	}
	if err := cl.doJSON(ctx, "POST", "/repos/"+under+"/refs", map[string]string{"ref": "refs/takt/x", "sha": sha}, nil); err == nil {
		t.Error("a ref to nothing was taken")
	}
	req, err := cl.newRequest(ctx, "POST", "/repos/"+under+"/bundle", strings.NewReader("no bundle"))
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := cl.do(req); err != nil || resp.StatusCode < 400 {
		t.Errorf("no bundle, and it was taken: %v %v", resp, err)
	} else {
		resp.Body.Close()
	}
	if err := cl.PushSnapshot(ctx, app, id, "refs/takt/snap-1", sha); err != nil {
		t.Errorf("the project can't send its own: %v", err)
	}
	if err := cl.PushSnapshot(ctx, app, under, "refs/takt/snap-1", sha); err != nil {
		t.Fatal(err)
	}
	if err := cl.PushSnapshot(ctx, app, id, "refs/takt/snap-2", sha); err == nil || !strings.Contains(err.Error(), "exclude") {
		t.Errorf("after one under a list: %v", err)
	}
	// So does one that the coordinator has already, sent as a ref alone.
	if err := os.Remove(filepath.Join(c.stateDir, "repos", id+".exclude")); err != nil {
		t.Fatal(err)
	}
	if err := cl.PushSnapshot(ctx, app, id, "refs/takt/snap-3", sha); err != nil {
		t.Errorf("with the mark deleted: %v", err)
	}
	if err := cl.PushSnapshot(ctx, app, under, "refs/takt/snap-4", sha); err != nil {
		t.Fatal(err)
	}
	if err := cl.PushSnapshot(ctx, app, id, "refs/takt/snap-5", sha); err == nil || !strings.Contains(err.Error(), "exclude") {
		t.Errorf("after the same one under a list again: %v", err)
	}
}

// A list Takt can't read or apply sends nothing, of any of the job's
// repositories: the coordinator has no store afterwards.
func TestNothingIsSentWhenExcludeCannotBeApplied(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"no list":                       {"takt.yml": "exclude:\n"},
		"not a list":                    {"takt.yml": "exclude: {prod.json: true}\n"},
		"broken yaml":                   {"takt.yml": "exclude: [prod.json\n"},
		"empty entry":                   {"takt.yml": "exclude: ['']\n"},
		"outside":                       {"takt.yml": "exclude: ../prod.json\n"},
		"backslash":                     {"takt.yml": "exclude: 'config\\prod.json'\n"},
		"below the top":                 {"sub/takt.yml": "exclude: prod.json\n"},
		"in a folder":                   {"apps/takt.yml": "exclude: prod.json\n"},
		"in a folder, no } at the end":  {"apps/takt.yml": "{image: x, exclude: [prod.json]\n"},
		"in takt.yaml, no } at the end": {"takt.yaml": "{image: x, exclude: [prod.json]\n"},
		"in a folder's takt.toml":       {"apps/takt.toml": "windows = { exclude = [\"prod.json\"] }\n"},
		"misspelled":                    {"takt.yml": "excludes: prod.json\n"},
		"under a job":                   {"takt.yml": "jobs:\n  test:\n    run: x\n    exclude: prod.json\n"},
		"in takt.toml":                  {"takt.toml": "exclude = [\"prod.json\"]\n"},
		"a copy":                        {"takt.yml": "exclude: prod.json\n", "copy.json": "secret\n"},
		"no dashes":                     {"takt.yml": "exclude:\n  prod.json\n  sub/\n"},
		"commas":                        {"takt.yml": "exclude: prod.json, sub/\n"},
		"commas, no space":              {"takt.yml": "exclude: [Dockerfile2, 'prod.json,sub/']\n"},
		"a comma beside a match":        {"takt.yml": "exclude: [prod.json, 'sub/, x']\n"},
		"folded":                        {"takt.yml": "exclude: >\n  prod.json\n  sub/\n"},
		"no match at all":               {"takt.yml": "exclude: [prdo.json, '*.p12']\n"},
		"no match, several in one":      {"takt.yml": "exclude: 'sub/*.p12, prod.json'\n", ".gitignore": "sub/*.p12*\n"},
		"no match, one known":           {"takt.yml": "exclude: [.env, prdo.json]\n", ".gitignore": ".env\n", ".env": "x\n"},
		"the --with's matches nothing":  {"takt.yml": "with: ../tools\n", "../tools/takt.yml": "exclude: prdo.json\n"},
		"in the --with":                 {"takt.yml": "with: ../tools\n", "../tools/takt.yml": "exclude: [\n"},
		"the --with's":                  {"takt.yml": "with: ../tools\n", "../tools/takt.toml": "exclude = [\"x\"]\n"},
		"needs the image":               {"takt.yml": "exclude: Dockerfile\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			app, tools, state := filepath.Join(base, "app"), filepath.Join(base, "tools"), filepath.Join(base, "state")
			for _, d := range []string{app, tools} {
				_ = os.MkdirAll(d, 0o755)
				gitIn(t, d, "init", "-q")
			}
			write(t, app, map[string]string{"prod.json": "secret\n", "Dockerfile": "FROM scratch\n", "sub/x": "x\n"})
			write(t, app, files)
			j := model.Job{ID: "j", Command: "true", WorkDir: filepath.Join(app, "sub")}
			_, err := ShipProject(context.Background(), NewClient(state), nil, &j)
			if err == nil {
				t.Fatal("it shipped")
			}
			t.Log(err)
			if stores, _ := filepath.Glob(filepath.Join(state, "repos", "*")); len(stores) > 0 {
				t.Fatalf("sent %v", stores)
			}
		})
	}
}

// What is left out is said as the job is sent, and so is a pattern that
// names nothing, most likely a typo: in the notes, which takt run (the
// agents' hook too) prints and the MCP server puts in its tool result.
func TestExcludeSaysWhatStaysAndWhatMatchesNothing(t *testing.T) {
	base := t.TempDir()
	app, lib := filepath.Join(base, "webapp"), filepath.Join(base, "libsrc")
	for _, d := range []string{app, lib} {
		_ = os.MkdirAll(d, 0o755)
		gitIn(t, d, "init", "-q")
	}
	write(t, lib, map[string]string{"keys/dev.pem": "a\n"})
	gitIn(t, lib, "add", "-A")
	gitIn(t, lib, "commit", "-qm", "one")
	write(t, app, map[string]string{"prod.json": "b\n", "Dockerfile": "FROM scratch\n"})
	gitIn(t, app, "submodule", "-q", "add", lib, "vendor/lib")
	gitIn(t, app, "add", "-A")
	gitIn(t, app, "commit", "-qm", "one")
	ship := func(list string) (model.Job, string) {
		t.Helper()
		write(t, app, map[string]string{"takt.yml": "exclude: " + list + "\n"})
		ctx, notes := WithNotes(context.Background())
		j := model.Job{ID: "j", Command: "true", WorkDir: app}
		if _, err := ShipProject(ctx, NewClient(t.TempDir()), nil, &j); err != nil {
			t.Fatal(err)
		}
		return j, strings.Join(notes.Lines(), "\n")
	}
	// vendor/lib/keys/ names files of the submodule only: no typo.
	j, said := ship("[prod.json, vendor/lib/keys/, '!dev.json']")
	if j.Excluded != 2 || !strings.Contains(said, "2 files stay on this machine") || strings.Contains(said, "warning") {
		t.Errorf("%d files: %s", j.Excluded, said)
	}
	j, said = ship("[prod.json, prdo.json]")
	if j.Excluded != 1 || !strings.Contains(said, "1 file stays on this machine") || !strings.Contains(said, `warning: exclude "prdo.json" in `+filepath.Join("webapp", "takt.yml")+" matches no file") {
		t.Errorf("%d files: %s", j.Excluded, said)
	}
	// A list that names files of another branch or an earlier commit only is
	// no typo: it warns, and still sends no history.
	gitIn(t, app, "checkout", "-qb", "side")
	write(t, app, map[string]string{"config/side.json": "c\n"})
	gitIn(t, app, "add", "config")
	gitIn(t, app, "commit", "-qm", "side")
	gitIn(t, app, "rm", "-q", "config/side.json")
	gitIn(t, app, "commit", "-qm", "gone")
	gitIn(t, app, "checkout", "-q", "-")
	j, said = ship("Side.json")
	if j.Excluded != 0 || !strings.Contains(said, "warning") || j.RepoID == gitship.RepoID(app) {
		t.Errorf("%d files, store %s: %s", j.Excluded, j.RepoID, said)
	}
	// So is one for a file git ignores, or a submodule that isn't checked out.
	write(t, app, map[string]string{".gitignore": ".env\n", ".env": "d\n"})
	if _, said = ship(".env"); !strings.Contains(said, "warning") {
		t.Errorf("%s", said)
	}
	gitIn(t, app, "submodule", "-q", "deinit", "-f", "vendor/lib")
	if _, said = ship("vendor/lib/keys/"); !strings.Contains(said, "warning") {
		t.Errorf("%s", said)
	}
}

// The same list holds in every checkout of a project, also where the files
// it names are missing: git ignores them, a branch dropped them, or they are
// still to come. That warns, and the job runs.
func TestAListWithoutAMatchThatMayBeRight(t *testing.T) {
	project := func(t *testing.T, files map[string]string) string {
		t.Helper()
		t.Parallel()
		files["Dockerfile"] = "FROM scratch\n"
		return gitRepo(t, files)
	}
	warns := func(t *testing.T, dir string) {
		t.Helper()
		ctx, notes := WithNotes(context.Background())
		j := model.Job{ID: "j", Command: "true", WorkDir: dir}
		if _, err := ShipProject(ctx, NewClient(t.TempDir()), nil, &j); err != nil {
			t.Error(err)
		} else if said := strings.Join(notes.Lines(), "\n"); !strings.Contains(said, "matches no file") || !gitship.Filtered(j.RepoID) {
			t.Errorf("to %s: %s", j.RepoID, said)
		}
	}
	t.Run("ignored, in a new worktree", func(t *testing.T) {
		app := project(t, map[string]string{"takt.yml": "exclude: .env.production\n", ".gitignore": ".env*\n"})
		tree := filepath.Join(t.TempDir(), "tree")
		gitIn(t, app, "worktree", "add", "-q", tree)
		warns(t, tree)
	})
	t.Run("ignored in a folder", func(t *testing.T) {
		warns(t, project(t, map[string]string{"takt.yml": "exclude: [.env.production, web/keys/]\n", "web/.gitignore": ".env.production\nkeys/\n"}))
	})
	t.Run("wildcards, to be safe", func(t *testing.T) {
		warns(t, project(t, map[string]string{"takt.yml": "exclude: ['*.p12', '*.pem']\n"}))
	})
	t.Run("a shallow clone of a branch without the file", func(t *testing.T) {
		app := project(t, map[string]string{"takt.yml": "exclude: prod.json\n", "prod.json": "secret\n"})
		gitIn(t, app, "rm", "-q", "prod.json")
		gitIn(t, app, "commit", "-qm", "gone")
		clone := filepath.Join(t.TempDir(), "clone")
		gitIn(t, app, "clone", "-q", "--depth", "1", "file://"+filepath.ToSlash(app), clone)
		warns(t, clone)
		// And what it can't know, it says.
		pre, err := PreviewExclude(clone, nil, nil)
		if err != nil || !slices.ContainsFunc(pre.Unread, func(w string) bool {
			return strings.Contains(w, clone+" is a shallow clone") && strings.Contains(w, "git fetch --unshallow")
		}) {
			t.Errorf("takt doctor: %q %v", pre.Unread, err)
		}
	})
	t.Run("a space in a name that this branch dropped", func(t *testing.T) {
		app := project(t, map[string]string{"takt.yml": "exclude: 'Client Data/'\n", "Client Data/x": "secret\n"})
		gitIn(t, app, "rm", "-rq", "Client Data")
		gitIn(t, app, "commit", "-qm", "gone")
		warns(t, app)
	})
}

// An image built before exclude can hold the files (COPY . .): the list is
// part of its name, and a file that stays here is no part of its inputs.
func TestExcludeNamesAnotherImage(t *testing.T) {
	app := gitRepo(t, map[string]string{"prod.json": "secret\n", "Dockerfile": "FROM scratch\nCOPY . .\n"})
	ship := func() (*model.Container, []string) {
		ctx, notes := WithNotes(context.Background())
		j := model.Job{ID: "j", Command: "true", WorkDir: app}
		if _, err := ShipProject(ctx, NewClient(t.TempDir()), nil, &j); err != nil {
			t.Fatal(err)
		}
		return j.Container, notes.Lines()
	}
	before, _ := ship()
	write(t, app, map[string]string{"takt.yml": "exclude: prod.json\n"})
	after, _ := ship()
	if before.ImageHash == after.ImageHash || container.CacheKey(before) == container.CacheKey(after) {
		t.Fatalf("the image from before exclude is used again: %s", after.ImageHash)
	}
	write(t, app, map[string]string{"Dockerfile": "FROM scratch\nCOPY . .\nCOPY Prod.json /\n", "Prod.json": "secret\n"})
	after, notes := ship()
	if !strings.Contains(strings.Join(notes, "\n"), "needs Prod.json") {
		t.Errorf("no word that the build misses Prod.json: %q", notes)
	}
	// The worker, whose checkout lacks the file, comes to the same name.
	_ = os.Remove(filepath.Join(app, "Prod.json"))
	_ = os.Remove(filepath.Join(app, "prod.json"))
	if got := container.ImageHash(app, after); got != after.ImageHash {
		t.Errorf("the worker names it %s, the client %s", got, after.ImageHash)
	}
}

// The job's log says how much stayed behind, never which files, and where
// the coordinator has the project from before the list.
func TestExcludeInTheJobsLog(t *testing.T) {
	state := t.TempDir()
	whole := "webapp-0123abcd"
	id := gitship.Excludes{{Patterns: []string{"prod.json"}}}.StoreID(whole)
	lines := func(j model.Job) string { return strings.Join(excludeLines(state, j), "\n") }
	if err := os.MkdirAll(filepath.Join(state, "repos", whole+".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := lines(model.Job{RepoID: whole, With: []model.WithRepo{{RepoID: whole}}}); got != "" {
		t.Errorf("without a list: %s", got)
	}
	old := filepath.Join(state, "repos", whole+".git")
	got := lines(model.Job{RepoID: id, Excluded: 4, With: []model.WithRepo{{RepoID: id}}})
	if !strings.HasPrefix(got, "4 files stayed on the submitting machine (exclude in takt.yml), and so did the git history\n") ||
		strings.Count(got, "the coordinator still holds this project") != 1 || !strings.Contains(got, "'"+old+"'") {
		t.Errorf("%s", got)
	}
	// Only a repository beside the job's own has a list: its history stayed, this one's didn't.
	got = lines(model.Job{RepoID: "other-0123abcd", Excluded: 1, ExcludeUnused: 2, With: []model.WithRepo{{RepoID: "lib-0123abcd-x01234567"}}})
	if !strings.HasPrefix(got, "1 file stayed on the submitting machine (exclude in takt.yml)\n") || !strings.Contains(got, "warning: 2 of the exclude patterns") {
		t.Errorf("%s", got)
	}
}
