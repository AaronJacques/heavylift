package worker

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// TestWSLGPULive checks for real that a container in this machine's distro
// computes with CUDA: with the worker's own check, then with a container job
// the way the worker hands one to the distro, from its checkout to its
// result. It runs only when asked (TAKT_WSL_GPU_LIVE=1), and doesn't set
// the distro up or start it: the distro must run already, with this build's
// takt in it, so run a container job on this machine first. It downloads
// NVIDIA's check image, about 90 MB, when the distro doesn't have it.
//
// The distro belongs to the account the worker runs as. On an install for
// one person that is theirs, and the test runs in their own window. On a
// whole-machine install it is Takt's account, whose distros nobody else's
// wsl.exe sees: run the test as a job there, which runs as that account.
// From this repository, on any machine of a fleet where this is the one
// Windows machine (the job gets the file with the checkout, untracked as it
// is):
//
//	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c -o wslgpu.exe ./internal/worker
//	takt run --feature windows-native --env TAKT_WSL_GPU_LIVE=1 -- wslgpu.exe -test.run TestWSLGPULive -test.v
func TestWSLGPULive(t *testing.T) {
	if os.Getenv("TAKT_WSL_GPU_LIVE") == "" {
		t.Skip("set TAKT_WSL_GPU_LIVE=1 to check this machine's GPU in WSL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	if ok, err := wslDockerAnswers(ctx); err != nil {
		t.Fatal(err)
	} else if !ok {
		if _, whole := paths.SystemInstall(); whole {
			t.Fatalf("Docker doesn't answer in this account's WSL distro %s. Takt is installed for the whole machine, so the distro is its account's: run this test as a job (see its comment), after a container job here", LinuxVMName)
		}
		t.Fatalf("Docker doesn't answer in this account's WSL distro %s: run a container job here first", LinuxVMName)
	}
	// It counts as a job, so the worker's idle check leaves the distro up.
	jobs := filepath.Join(linuxVMStateDir(), "jobs")
	must(t, os.MkdirAll(jobs, 0o755))
	mark := filepath.Join(jobs, "gpu-live-test")
	must(t, os.WriteFile(mark, []byte(strconv.Itoa(os.Getpid())), 0o644))
	defer os.Remove(mark)

	cards := nvidiaCards(probeHostGPUs())
	if len(cards) == 0 {
		t.Fatal("nvidia-smi lists no card on Windows")
	}
	version := readWSLHost().Version
	t.Logf("driver %s, WSL %q, card %s with %d of %d MB in use", cards[0].DriverVersion, version, cards[0].Model, cards[0].MemUsedMB, cards[0].MemMB)
	if version == "" {
		t.Error("WSL's version wasn't read")
	}

	res := checkWSLGPU(ctx)
	t.Logf("%+v", res)
	if !slices.Equal(res.Caps, []string{"cuda"}) || res.Error != "" || res.Card == "" {
		t.Errorf("a container didn't compute with CUDA: %+v", res)
	}

	vr, err := wslJobRequest(ExecRequest{
		JobID: "wsl-gpu-live-" + strconv.FormatInt(time.Now().Unix(), 10), RepoID: "wsl-gpu-live",
		RemoteGitURL: liveMirror(t), SnapshotRef: "refs/takt/live", Features: []string{"cuda"}, Cores: 1, MemMB: 2048, TimeoutSec: 600,
		Container: &model.Container{Image: wslGPUCheckImage}, Command: "cat checked-out && nvidia-smi -L && exec /cuda-samples/sample",
	})
	must(t, err)
	var log bytes.Buffer
	job, _ := runWSLJob(ctx, "/usr/local/bin/takt", vr, io.MultiWriter(&log, os.Stderr))
	if job.InfraError != "" || job.FailReason != "" || job.ExitCode != 0 ||
		!strings.Contains(log.String(), "from the mirror") || !strings.Contains(log.String(), wslGPUCheckPassed) {
		t.Errorf("a container job didn't compute with CUDA: %+v\n%s", job, log.String())
	}
}

// liveMirror is a bare repository with one commit at refs/takt/live, as the
// coordinator ships a job's.
func liveMirror(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src, mirror := filepath.Join(dir, "src"), filepath.Join(dir, "live.git")
	must(t, os.MkdirAll(src, 0o755))
	must(t, os.WriteFile(filepath.Join(src, "checked-out"), []byte("from the mirror\n"), 0o644))
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "."},
		{"-c", "user.name=takt", "-c", "user.email=takt@example.com", "commit", "-q", "-m", "live"},
		{"update-ref", "refs/takt/live", "HEAD"},
		{"init", "-q", "--bare", mirror},
		{"push", "-q", mirror, "refs/takt/live"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return mirror
}
