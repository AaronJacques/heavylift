//go:build !windows

package worker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
)

// vmMirror is a bare repository with app/main.txt, "hi", as refs/takt/snap-1.
func vmMirror(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(src, "init", "-q")
	_ = os.MkdirAll(filepath.Join(src, "app"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "app", "main.txt"), []byte("hi"), 0o644)
	git(src, "add", ".")
	git(src, "commit", "-qm", "one")
	sha := git(src, "rev-parse", "HEAD")
	mirror := filepath.Join(t.TempDir(), "repo.git")
	git(src, "init", "-q", "--bare", mirror)
	git(src, "push", "-q", mirror, sha+":refs/takt/snap-1")
	return mirror
}

// In a Windows machine's WSL distro the job is checked out on the
// distro's disk from the Windows mirror (seen through /mnt/c), runs in its
// subfolder, its artifacts go back in a pack in the attempt's runtime
// directory on Windows, and the distro keeps no checkout.
func TestVMJobChecksOutFromTheHostsMirrorAndCopiesArtifactsBack(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	mirror := vmMirror(t)
	artifacts := filepath.Join(t.TempDir(), artifactsPack)
	var ranIn, root string
	old := runInContainerFn
	runInContainerFn = func(_ context.Context, req ExecRequest, repoRoot string, _ io.Writer) ExecResult {
		ranIn, root = req.WorkDir, repoRoot
		if b, err := os.ReadFile(filepath.Join(req.WorkDir, "main.txt")); err != nil || string(b) != "hi" {
			t.Errorf("checkout: %q %v", b, err)
		}
		_ = os.WriteFile(filepath.Join(repoRoot, "app", "out.txt"), []byte("built"), 0o644)
		return ExecResult{ExitCode: 0}
	}
	defer func() { runInContainerFn = old }()
	var log bytes.Buffer
	res := runVMJob(context.Background(), vmJobRequest{
		Request:     ExecRequest{JobID: "j1", RepoID: "r1", SnapshotRef: "refs/takt/snap-1", WorkSubdir: "app", Artifacts: []string{"app/*.txt"}, Container: &model.Container{}},
		Mirror:      mirror,
		ArtifactsTo: artifacts,
	}, &log)
	if res.ExitCode != 0 || res.InfraError != "" {
		t.Fatalf("%+v %s", res, log.String())
	}
	if ranIn != filepath.Join(root, "app") {
		t.Errorf("ran in %q, checkout %q", ranIn, root)
	}
	if f, err := os.Open(artifacts); err != nil {
		t.Errorf("no artifacts: %v; log %s", err, log.String())
	} else {
		defer f.Close()
		if _, got := packed(t, f); got["app/out.txt"] != "built" {
			t.Errorf("artifacts %q; log %s", got, log.String())
		}
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("the checkout stayed: %v", err)
	}
	// A snapshot the mirror lacks fails as Takt's problem, not the job's.
	res = runVMJob(context.Background(), vmJobRequest{Request: ExecRequest{JobID: "j2", RepoID: "r1", SnapshotRef: "refs/takt/none"}, Mirror: mirror}, &log)
	if res.ExitCode == 0 || !strings.HasPrefix(res.InfraError, "git checkout in the Linux VM: ") {
		t.Errorf("%+v", res)
	}
}

// vmJobMaking runs a job in the Linux VM whose container does work in the
// checkout, and says where its artifacts go on the host.
func vmJobMaking(ctx context.Context, t *testing.T, mirror, id string, patterns []string, work func(checkout string)) (pack, log string) {
	t.Helper()
	old := runInContainerFn
	runInContainerFn = func(_ context.Context, _ ExecRequest, repoRoot string, _ io.Writer) ExecResult {
		work(repoRoot)
		return ExecResult{}
	}
	defer func() { runInContainerFn = old }()
	run := runtimeDirOf(t, id, 0)
	pack = filepath.Join(run, artifactsPack)
	var out bytes.Buffer
	res := runVMJob(ctx, vmJobRequest{
		Request:     ExecRequest{JobID: id, RepoID: "r1", SnapshotRef: "refs/takt/snap-1", Artifacts: patterns, Container: &model.Container{}},
		Mirror:      mirror,
		ArtifactsTo: pack,
	}, &out)
	if res.ExitCode != 0 || res.InfraError != "" {
		t.Fatalf("%+v %s", res, out.String())
	}
	return pack, out.String()
}

// runtimeDirOf makes the runtime directory of a job's attempt.
func runtimeDirOf(t *testing.T, id string, attempt int) string {
	t.Helper()
	dir := JobRuntimeDir(id, attempt)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// A job in a container of a Windows machine brought back no folder: only the
// files its patterns named themselves were copied out of the distro. It gets
// what a job natively on any machine gets.
func TestAVMJobsArtifactsAreThoseOfANativeJob(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	mirror := vmMirror(t)
	files := map[string]string{"out/m.txt": "m", "out/tb/train/events.1": "e", "out/with space/16:00.txt": "x", "other/n.txt": "n"}
	work := func(checkout string) {
		writeTree(t, checkout, files)
		if err := os.MkdirAll(filepath.Join(checkout, "empty"), 0o755); err != nil {
			t.Error(err)
		}
	}
	const native = "20991231-000000-0000a17f"
	work(filepath.Join(os.Getenv("TAKT_CACHE_DIR"), "worktrees", "r1", native))
	collect := func(id string, patterns []string) string {
		t.Helper()
		var out bytes.Buffer
		if err := collectArtifacts("r1", id, "", patterns, &out); err != nil {
			t.Fatal(err)
		}
		names, got := packed(t, &out)
		for _, n := range names {
			if got[n] != files[n] {
				t.Errorf("%s is %q, want %q", n, got[n], files[n])
			}
		}
		return strings.Join(names, ", ")
	}
	for i, c := range []struct{ patterns, want string }{
		{"out/m.txt", "out/m.txt"},
		{"out/tb/", "out/tb/train/events.1"},
		{"out/tb", "out/tb/train/events.1"},
		{"out/with space", "out/with space/16:00.txt"},
		{"out/**", "out/m.txt, out/tb/train/events.1, out/with space/16:00.txt"},
		{"out/*|out/m.txt|other", "out/m.txt, out/tb/train/events.1, out/with space/16:00.txt, other/n.txt"},
		{"**/events.1", ""},
		{"empty", ""},
		{"../*", ""},
	} {
		patterns := strings.Split(c.patterns, "|")
		id := "20991231-000000-0000a18" + strconv.Itoa(i)
		_, log := vmJobMaking(context.Background(), t, mirror, id, patterns, work)
		if got := collect(id, patterns); got != c.want {
			t.Errorf("%s from the VM: %q, want %q", c.patterns, got, c.want)
		}
		if got := collect(native, patterns); got != c.want {
			t.Errorf("%s natively: %q, want %q", c.patterns, got, c.want)
		}
		n := len(strings.Split(c.want, ", "))
		if said := strings.Contains(log, "takt: copied "+strconv.Itoa(n)+" artifact file(s) out of the Linux VM"); said != (c.want != "") {
			t.Errorf("%s: the log says %q", c.patterns, log)
		}
	}
}

// The checkout in the VM is a clone: everything in it, asked for as "*",
// brought its .git too, which replaced the submitter's.
func TestAVMJobsArtifactsLeaveGitOut(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	mirror := vmMirror(t)
	for i, pattern := range []string{"*", ".", ".git"} {
		pack, log := vmJobMaking(context.Background(), t, mirror, "20991231-000000-0000a1a"+strconv.Itoa(i), []string{pattern}, func(checkout string) {
			if _, err := os.Stat(filepath.Join(checkout, ".git", "HEAD")); err != nil {
				t.Errorf("the checkout is no clone: %v", err)
			}
			writeTree(t, checkout, map[string]string{"result.txt": "made"})
		})
		f, err := os.Open(pack)
		if err != nil {
			t.Fatalf("%s: %v; the log says %s", pattern, err, log)
		}
		names, got := packed(t, f)
		f.Close()
		if !slices.Contains(names, ".git/") || slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, ".git/") && n != ".git/" }) {
			t.Errorf("%s: packed %q", pattern, names)
		}
		if pattern != ".git" && got["result.txt"] != "made" {
			t.Errorf("%s: the result isn't among %q", pattern, names)
		}
	}
}

// A job that was stopped or ran out of its time has no artifacts collected,
// so its VM spends no time on them.
func TestAStoppedVMJobPacksNoArtifacts(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	pack, log := vmJobMaking(ctx, t, vmMirror(t), "20991231-000000-0000a190", []string{"out/*"}, func(checkout string) {
		writeTree(t, checkout, map[string]string{"out/m.txt": "m"})
		cancel()
	})
	if left, _ := os.ReadDir(filepath.Dir(pack)); len(left) > 0 || strings.Contains(log, "artifact") {
		t.Errorf("it left %v and said %q", left, log)
	}
}

// Artifacts that can't all be read come back as none, as they do natively,
// and both the log and the answer to the coordinator say why.
func TestAHalfPackIsNoArtifact(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	const id = "20991231-000000-0000a191"
	pack, log := vmJobMaking(context.Background(), t, vmMirror(t), id, []string{"out"}, func(checkout string) {
		writeTree(t, checkout, map[string]string{"out/a.txt": "a", "out/b.txt": "b"})
		if err := os.Chmod(filepath.Join(checkout, "out", "b.txt"), 0); err != nil {
			t.Error(err)
		}
	})
	if left, _ := os.ReadDir(filepath.Dir(pack)); len(left) != 1 || left[0].Name() != artifactsPack+packFailedSuffix || !strings.Contains(log, "takt: copying artifacts out of the Linux VM: ") || !strings.Contains(log, "b.txt") {
		t.Errorf("it left %v and said %q", left, log)
	}
	var out bytes.Buffer
	if err := collectArtifacts("r1", id, "", []string{"out"}, &out); !errors.Is(err, errNotPacked) || !strings.Contains(err.Error(), "b.txt") || out.Len() > 0 {
		t.Errorf("%d bytes came back: %v", out.Len(), err)
	}
	// On a full disk even the reason may not fit.
	if err := os.WriteFile(pack+packFailedSuffix, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := collectArtifacts("r1", id, "", []string{"out"}, &out); !errors.Is(err, errNotPacked) || out.Len() > 0 {
		t.Errorf("without a reason %d bytes came back: %v", out.Len(), err)
	}
}

// What an earlier attempt packed is never the result of a later one.
func TestALaterAttemptHidesAnOldPack(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	const id = "20991231-000000-0000a192"
	vmJobMaking(context.Background(), t, vmMirror(t), id, []string{"out"}, func(checkout string) {
		writeTree(t, checkout, map[string]string{"out/a.txt": "the first attempt's"})
	})
	collected := func() int {
		t.Helper()
		var out bytes.Buffer
		if err := collectArtifacts("r1", id, "", []string{"out"}, &out); err != nil {
			t.Fatal(err)
		}
		return out.Len()
	}
	if collected() == 0 {
		t.Fatal("nothing came back from the first attempt")
	}
	runtimeDirOf(t, id, 1)
	if n := collected(); n > 0 {
		t.Errorf("%d bytes came back from the first attempt after the second", n)
	}
}

func TestProvisionScriptMountsTheCacheAtTheMacsPath(t *testing.T) {
	s := provisionScript("/Users/dev/Library/Caches/takt", "192.168.50.136 workstation.local # takt", "0.1.0+x")
	for _, want := range []string{
		"mount -t virtiofs com.apple.virtio-fs.automount /mnt/takt-share",
		"sudo mkdir -p '/Users/dev/Library/Caches'",
		"sudo ln -sfn '/mnt/takt-share/takt' '/Users/dev/Library/Caches/takt'",
		"'192.168.50.136 workstation.local # takt'",
		"docker.io",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
}

func TestAMarkerOfAJobThatIsGoneDoesNotKeepTheVMUp(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "old")
	_ = os.WriteFile(stale, nil, 0o644) // written before markers named a process
	if markerAlive(stale) {
		t.Fatal("an empty marker kept the VM up")
	}
	gone := filepath.Join(dir, "gone")
	_ = os.WriteFile(gone, []byte("999999999"), 0o644)
	if markerAlive(gone) {
		t.Fatal("a marker of a dead process kept the VM up")
	}
	live := filepath.Join(dir, "live")
	_ = os.WriteFile(live, []byte(strconv.Itoa(os.Getpid())), 0o644)
	if !markerAlive(live) {
		t.Fatal("a running job's marker was ignored")
	}
}
