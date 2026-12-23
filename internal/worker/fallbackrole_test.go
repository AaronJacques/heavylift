//go:build unix

package worker

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// fakeTool puts a shell script called name first on PATH.
func fakeTool(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
	}
}

// A Mac in service holds idle sleep off for good. As a fallback machine,
// someone's laptop, it does so only while a job runs there.
func TestAFallbackMacStaysAwakeOnlyForJobs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("TAKT_CACHE_DIR", "")
	pidFile := filepath.Join(home, "holding")
	fakeTool(t, "caffeinate", `echo $$ > `+pidFile+`; exec sleep 300`)
	defer func(d time.Duration) { keepAwakeEvery = d }(keepAwakeEvery)
	keepAwakeEvery = 20 * time.Millisecond
	holds := func() bool {
		raw, err := os.ReadFile(pidFile)
		pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil && pid > 0 && syscall.Kill(pid, 0) == nil
	}
	role := func(name string) {
		t.Helper()
		if _, err := Calls("laptop")["role"](context.Background(), []string{name}, nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { holdMacAwake(ctx); close(ended) }()
	defer func() { cancel(); <-ended }()
	within(t, "a regular Mac to stay awake", holds)
	role("fallback")
	within(t, "an idle fallback Mac to let go", func() bool { return !holds() })

	// A job's runner, alive.
	runner := exec.Command("sleep", "300")
	if err := runner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runner.Process.Kill(); _ = runner.Wait() }()
	dir := JobRuntimeDir("20261223-120000-0a1b2c3d", 0)
	if !strings.HasPrefix(dir, home) {
		t.Fatalf("the test would write to %s", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	req, _ := json.Marshal(ExecRequest{JobID: "20261223-120000-0a1b2c3d"})
	for name, data := range map[string]string{"req.json": string(req), "pid": strconv.Itoa(runner.Process.Pid)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	within(t, "it to stay awake for the job", holds)
	if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	within(t, "it to let go once the job ended", func() bool { return !holds() })
	role("regular")
	within(t, "a regular Mac to stay awake again", holds)

	if _, err := Calls("laptop")["role"](context.Background(), []string{"boss"}, nil, nil); err == nil {
		t.Fatal("an unknown role was taken")
	}
}

// Container jobs on a Mac run in Takt's Linux VM, never in Docker Desktop:
// its engine, with its CPUs and memory, is nothing Takt can offer.
func TestAMacNeverReportsDockerDesktop(t *testing.T) {
	desktop := &model.DockerEngine{Platform: "linux/arm64", CPUs: 4, MemMB: 8192}
	vm := &model.DockerEngine{Platform: "linux/arm64", CPUs: 8, MemMB: 18432}
	yes, no := func() bool { return true }, func() bool { return false }
	engine := func(e *model.DockerEngine) func() *model.DockerEngine {
		return func() *model.DockerEngine { return e }
	}
	for _, c := range []struct {
		goos   string
		host   *model.DockerEngine
		vm     func() bool
		want   *model.DockerEngine
		fromVM bool
	}{
		{"darwin", desktop, no, nil, false},
		{"darwin", desktop, yes, vm, true},
		{"darwin", nil, yes, vm, true},
		{"linux", desktop, no, desktop, false},
		{"linux", nil, no, nil, false},
		{"windows", nil, yes, vm, true},
	} {
		if got, fromVM := offeredDocker(c.goos, engine(c.host), c.vm, engine(vm)); got != c.want || fromVM != c.fromVM {
			t.Errorf("%s, Docker %v, VM %v: offers %+v (from the VM: %v)", c.goos, c.host != nil, c.vm(), got, fromVM)
		}
	}
	if runtime.GOOS != "darwin" {
		return
	}
	// The whole reading, with a Docker that answers and no Linux VM.
	home := t.TempDir()
	t.Setenv("HOME", home)
	fakeTool(t, "docker", `echo 'linux/arm64 4 8589934592 cgroupfs [] {}'`)
	if ProbeDocker() == nil {
		t.Fatal("the fake Docker doesn't answer")
	}
	if p := computeStaticProbe(); p.Docker != nil {
		t.Fatalf("the Mac reports Docker Desktop: %+v", p.Docker)
	}
}
