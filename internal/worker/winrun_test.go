package worker

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"takt.now/takt/internal/gitship"
)

// takt worker windows-run makes a snapshot of its own, for a VM: the files
// exclude names stay out of it, old versions and the default branch included.
func TestWindowsRunLeavesExcludedFilesOut(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	put := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	put("prod.json", "MARK old\n")
	put("a.txt", "kept\n")
	git("add", "-A")
	git("commit", "-qm", "one")
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	put("prod.json", "MARK new\n")

	ship := func() (ExecRequest, []byte) {
		t.Helper()
		req := ExecRequest{RemoteGitURL: filepath.Join(t.TempDir(), "repo.git")}
		if err := shipWindowsRun(dir, &req); err != nil {
			t.Fatal(err)
		}
		all, err := exec.Command("git", "--git-dir", req.RemoteGitURL, "cat-file", "--batch-all-objects", "--batch").Output()
		if err != nil {
			t.Fatal(err)
		}
		return req, all
	}
	whole, all := ship()
	if !bytes.Contains(all, []byte("MARK old")) || !bytes.Contains(all, []byte("MARK new")) || whole.BaseBranch != "main" || whole.RepoID != "windows-run" {
		t.Fatalf("without exclude: %+v", whole)
	}
	put("takt.yml", "exclude: prod.json\n")
	req, all := ship()
	if bytes.Contains(all, []byte("MARK")) || !bytes.Contains(all, []byte("kept")) {
		t.Errorf("the VM is given:\n%s", all)
	}
	if req.BaseRef != "" || !gitship.ValidRepoID.MatchString(req.RepoID) || req.RepoID == whole.RepoID {
		t.Errorf("%+v", req)
	}
	for _, yml := range []string{"exclude:\n", "exclude: prdo.json\n"} {
		put("takt.yml", yml)
		if err := shipWindowsRun(dir, &ExecRequest{RemoteGitURL: filepath.Join(t.TempDir(), "repo.git")}); err == nil {
			t.Errorf("%q names nothing and was taken", yml)
		}
	}
}
