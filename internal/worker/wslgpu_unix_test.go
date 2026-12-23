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
