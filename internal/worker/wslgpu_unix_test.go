//go:build !windows

package worker

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
)

// fakeDockerCLI puts a docker in PATH that runs script, with $log the file
// its calls go to, a line each; calls reads them.
func fakeDockerCLI(t *testing.T, script string) (calls func() string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	body := "#!/bin/sh\nlog=" + shellQuote(log) + "\necho \"$*\" >> \"$log\"\n" + script
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	return func() string {
		b, _ := os.ReadFile(log)
		return string(b)
	}
}

func setWSLGPURoot(t *testing.T, root string) {
	old := wslGPURoot
	wslGPURoot = root
	t.Cleanup(func() { wslGPURoot = old })
}

// Only a job from a Windows machine is told its Docker runs in WSL: a
// Mac's Linux VM has no such GPU, and its jobs run as before.
func TestVMJobTellsItsContainerAboutWSL(t *testing.T) {
	oldDisk, oldRun := vmDockerDisk, runInContainerFn
	t.Cleanup(func() { vmDockerDisk, runInContainerFn = oldDisk, oldRun })
	vmDockerDisk = func(context.Context) (uint64, uint64, bool) { return 0, 0, false }
	for _, wsl := range []bool{true, false} {
		var got ExecRequest
		runInContainerFn = func(_ context.Context, req ExecRequest, _ string, _ io.Writer) ExecResult {
			got = req
			return ExecResult{}
		}
		runVMJob(context.Background(), vmJobRequest{WSL: wsl, Request: ExecRequest{JobID: "j"}, RepoRoot: t.TempDir()}, io.Discard)
		if got.JobID != "j" || got.wslGPU != wsl {
			t.Errorf("WSL %v: the container got %v", wsl, got.wslGPU)
		}
	}
}

// Without the GPU it asked for, a job goes back to the queue before
// anything is built, rather than compute without it.
func TestAGPUJobWithoutWSLsGPUGoesBackToTheQueue(t *testing.T) {
	calls := fakeDockerCLI(t, "exit 1\n")
	setWSLGPURoot(t, fakeWSLGPU(t, wslGPUDevice))
	for _, req := range []ExecRequest{
		{JobID: "a", Features: []string{"cuda"}, Container: &model.Container{Image: "img"}},
		{JobID: "b", Container: &model.Container{Image: "img", GPU: true}},
	} {
		req.wslGPU = true
		res := runInContainer(context.Background(), req, t.TempDir(), io.Discard)
		if !strings.HasPrefix(res.InfraError, wslGPULost) || !strings.Contains(res.InfraError, "/dev/dxg is missing") {
			t.Errorf("%s: %+v", req.JobID, res)
		}
	}
	if got := calls(); got != "" {
		t.Errorf("Docker was asked first:\n%s", got)
	}
}

// The container of a job that asked for cuda in WSL is created with WSL's
// GPU, over what its image says about libraries; one that didn't ask gets
// none of it.
func TestWSLJobsContainerGetsTheGPUOnlyWhenAsked(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	setWSLGPURoot(t, fakeWSLGPU(t))
	for _, tc := range []struct {
		name     string
		features []string
		env      []string
		lib      string
	}{
		{"image's path", []string{"cuda"}, nil, "/usr/lib/wsl/lib:/opt/img/lib"},
		{"job's path", []string{"cuda"}, []string{"LD_LIBRARY_PATH=/job/lib"}, "/usr/lib/wsl/lib:/job/lib"},
		{"no GPU asked", nil, nil, ""},
	} {
		calls := fakeDockerCLI(t, `case "$1 $*" in
"image "*.Config.Env*) echo '["LD_LIBRARY_PATH=/opt/img/lib"]' ;;
"create "*) echo "lib=$LD_LIBRARY_PATH" >> "$log"; echo cid ;;
"inspect "*) echo "0 false" ;;
esac
exit 0
`)
		req := ExecRequest{JobID: "j", Command: "true", Features: tc.features, Env: tc.env, wslGPU: true,
			Container: &model.Container{Image: "img", User: "root"}}
		res := runInContainer(context.Background(), req, t.TempDir(), io.Discard)
		got := calls()
		if res.InfraError != "" || res.FailReason != "" {
			t.Fatalf("%s: %+v\n%s", tc.name, res, got)
		}
		if strings.Contains(got, "--gpus") || strings.Contains(got, "--privileged") {
			t.Errorf("%s:\n%s", tc.name, got)
		}
		if asked := tc.lib != ""; strings.Contains(got, "--device /dev/dxg") != asked || !strings.Contains(got, "\nlib="+tc.lib+"\n") {
			t.Errorf("%s: want library path %q:\n%s", tc.name, tc.lib, got)
		}
	}
}

// fakeCUDACheck is a docker that has the check image and answers its run
// with out and code.
func fakeCUDACheck(t *testing.T, out string, code string) func() string {
	t.Helper()
	return fakeDockerCLI(t, `case "$1" in run) printf '%b' `+shellQuote(out)+`; exit `+code+` ;; esac
exit 0
`)
}

const smiLine = `GPU 0: NVIDIA GeForce RTX 4070 (UUID: GPU-00000000-0000-0000-0000-000000000000)\n`

// Only a container that computed proves the GPU: nvidia-smi listing the
// card doesn't, nor does an exit code alone.
func TestVMGPUCheckPassesOnlyWhenCudaComputed(t *testing.T) {
	root := fakeWSLGPU(t)
	for _, tc := range []struct {
		name, out, code string
		ok, full        bool
		err, fix        string
	}{
		{"computed", smiLine + `[Vector addition of 50000 elements]\nTest PASSED\n`, "0", true, false, "", ""},
		{"exit 0 without it", smiLine + `hello\n`, "0", false, false, "hello", ""},
		{"nvidia-smi alone", smiLine, "0", false, false, `ended without "Test PASSED"`, ""},
		{"said so, then failed", smiLine + `Test PASSED\n`, "1", false, false, "Test PASSED", ""},
		{"nothing printed", "", "139", false, false, "exit status 139", ""},
		{"blocked", `GPU access blocked by the operating system\n`, "1", false, false, "Windows blocks the GPU in WSL", "update Windows, WSL and the NVIDIA driver"},
		{"card in use", smiLine + `Failed to allocate device vector A (error code out of memory)!\n`, "1", false, true, "", ""},
	} {
		fakeCUDACheck(t, tc.out, tc.code)
		got := vmGPUCheck(context.Background(), root)
		if (len(got.Caps) == 1 && got.Caps[0] == "cuda") != tc.ok || got.Full != tc.full || (tc.ok && got.Error != "") {
			t.Errorf("%s: %+v", tc.name, got)
		}
		if !strings.Contains(got.Error, tc.err) || got.Fix != tc.fix || (tc.err == "") != (got.Error == "") {
			t.Errorf("%s: error %q (fix %q), want %q (%q)", tc.name, got.Error, got.Fix, tc.err, tc.fix)
		}
		if tc.ok && got.Card != "NVIDIA GeForce RTX 4070" {
			t.Errorf("%s: card %q", tc.name, got.Card)
		}
		if strings.Contains(got.Error, "UUID") {
			t.Errorf("%s: the card's id went out: %q", tc.name, got.Error)
		}
	}
	// What WSL doesn't show is said without asking Docker.
	calls := fakeCUDACheck(t, "", "0")
	if got := vmGPUCheck(context.Background(), fakeWSLGPU(t, wslGPUDevice)); !strings.Contains(got.Error, "/dev/dxg is missing") || calls() != "" {
		t.Errorf("no device: %+v, Docker got %q", got, calls())
	}
}

// The check runs as a job does: its user, its GPU options; and as little
// else as it can: no network, no more rights, the very image Takt names.
func TestVMGPUCheckRunsAsAJobWould(t *testing.T) {
	root := fakeWSLGPU(t)
	calls := fakeCUDACheck(t, `Test PASSED\n`, "0")
	if got := vmGPUCheck(context.Background(), root); got.Error != "" {
		t.Fatalf("%+v", got)
	}
	run := ""
	for _, l := range strings.Split(calls(), "\n") {
		if strings.HasPrefix(l, "run ") {
			run = l
		}
	}
	for _, want := range []string{"--rm", "--name takt-gpu-check", "--network none", "--user 1000:1000", "-e LD_LIBRARY_PATH",
		strings.Join(wslGPURun(root, "").Args, " "), "--entrypoint sh nvcr.io/nvidia/k8s/cuda-sample@sha256:", "exec /cuda-samples/sample"} {
		if !strings.Contains(run, want) {
			t.Errorf("no %q in %q", want, run)
		}
	}
	for _, not := range []string{"--privileged", "--gpus", "--cap-add"} {
		if strings.Contains(run, not) {
			t.Errorf("%q in %q", not, run)
		}
	}
}

func TestVMGPUCheckPullsOnce(t *testing.T) {
	root := fakeWSLGPU(t)
	calls := fakeCUDACheck(t, `Test PASSED\n`, "0")
	vmGPUCheck(context.Background(), root)
	if strings.Contains(calls(), "pull ") {
		t.Errorf("pulled an image that is there:\n%s", calls())
	}
	calls = fakeDockerCLI(t, `case "$1" in image) exit 1 ;; pull) echo "error getting credentials" >&2; echo "dial tcp: lookup nvcr.io: no such host" >&2; exit 1 ;; esac
exit 0
`)
	got := vmGPUCheck(context.Background(), root)
	if got.Error != wslGPUPullFailed+"dial tcp: lookup nvcr.io: no such host" || got.Caps != nil {
		t.Errorf("%+v", got)
	}
	if c := calls(); strings.Count(c, "pull ") != 1 || strings.Contains(c, "\nrun ") {
		t.Errorf("after a pull that failed:\n%s", c)
	}
}
