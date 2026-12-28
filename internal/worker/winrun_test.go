package worker

import (
	"bytes"
	"crypto/rand"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
	// What goes though a list elsewhere keeps it is said, as takt run says it.
	git("checkout", "-qb", "listed")
	git("add", "-A")
	git("commit", "-qm", "list")
	git("checkout", "-q", "--detach", "HEAD~1")
	// So is what the list itself lets go.
	for list, want := range map[string]struct{ said, sent string }{
		"['!prod.json']":                 {"so this is sent: prod.json", "MARK"},
		"[prod.json, '*.txt', '!a.txt']": {`so they are sent: a.txt ("!a.txt")`, "kept"},
	} {
		put("takt.yml", "exclude: "+list+"\n")
		said, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
		if err != nil {
			t.Fatal(err)
		}
		stderr := os.Stderr
		os.Stderr = said
		_, all = ship()
		os.Stderr = stderr
		said.Close()
		if text, err := os.ReadFile(said.Name()); err != nil || !bytes.Contains(text, []byte(want.said)) || !bytes.Contains(all, []byte(want.sent)) {
			t.Errorf("%s: said %q (%v), and the VM is given:\n%s", list, text, err, all)
		}
	}
	for _, yml := range []string{"exclude:\n", "exclude: prdo.json\n"} {
		put("takt.yml", yml)
		if err := shipWindowsRun(dir, &ExecRequest{RemoteGitURL: filepath.Join(t.TempDir(), "repo.git")}); err == nil {
			t.Errorf("%q names nothing and was taken", yml)
		}
	}
}

// The VM gets the default branch as it was when the lists were held against
// it: a git fetch right after that brings nothing nobody looked at.
func TestWindowsRunSendsTheDefaultBranchThatWasChecked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a shell script stands in for git")
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(real, append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	put := func(dir, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	put(dir, "a.txt", "a\n")
	git("add", "-A")
	git("commit", "-qm", "one")
	checked := git("rev-parse", "HEAD")
	git("update-ref", "refs/remotes/origin/main", checked)
	put(dir, "prod.json", "MARK\n")
	put(dir, "takt.yml", "exclude: prod.json\n")
	git("add", "-A")
	git("commit", "-qm", "list")
	fetched := git("rev-parse", "HEAD")
	git("reset", "-q", "--hard", checked)
	// Git, and right after Takt listed the branches, the fetch.
	bin := t.TempDir()
	put(bin, "git", "#!/bin/sh\ncase \"$*\" in *for-each-ref*) \""+real+"\" \"$@\"; exec \""+real+"\" -C \""+dir+"\" update-ref refs/remotes/origin/main "+fetched+";; esac\nexec \""+real+"\" \"$@\"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	req := ExecRequest{RemoteGitURL: filepath.Join(t.TempDir(), "repo.git")}
	if err := shipWindowsRun(dir, &req); err != nil {
		t.Fatal(err)
	}
	if now := git("rev-parse", "refs/remotes/origin/main"); now != fetched {
		t.Fatalf("origin/main is %s: no fetch came between", now)
	}
	all, err := exec.Command(real, "--git-dir", req.RemoteGitURL, "cat-file", "--batch-all-objects", "--batch").Output()
	if err != nil || bytes.Contains(all, []byte("MARK")) || req.BaseBranch != "main" {
		t.Errorf("%v, base %q, the VM is given:\n%s", err, req.BaseBranch, all)
	}
}

// Nor does a private key in a new file go to the VM.
func TestWindowsRunRefusesAPrivateKey(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	body := make([]byte, 96)
	_, _ = rand.Read(body)
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: body}), 0o600); err != nil {
		t.Fatal(err)
	}
	req := ExecRequest{RemoteGitURL: filepath.Join(t.TempDir(), "repo.git")}
	if err := shipWindowsRun(dir, &req); err == nil || !strings.Contains(err.Error(), "a private key is in notes.txt") {
		t.Errorf("sent: %v", err)
	}
	if _, err := os.Stat(req.RemoteGitURL); !os.IsNotExist(err) {
		t.Errorf("the VM's repository is there: %v", err)
	}
}
