//go:build !windows

package simfleet

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// testMachine makes this process's home the one of a machine in a folder.
func testMachine(t *testing.T, m Machine) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "TAKT_STATE_DIR", "TAKT_CACHE_DIR"} {
		t.Setenv(k, "")
	}
	if err := writeMachine(dir, m); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSimWorkerReportsItsMachineAsItIsNow(t *testing.T) {
	m := WinPC()
	dir := testMachine(t, m)
	probe := simCalls(dir, m, nil)["probe"]
	ask := func() model.Machine {
		t.Helper()
		got, err := probe(context.Background(), nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got.(model.Machine)
	}
	p := ask()
	if p.Name != "win-pc" || p.OS != "windows" || !p.Online || p.PubKey == "" || p.Version != model.BuildVersion || p.LastProbeAt.IsZero() || p.WorkDisk.At.IsZero() {
		t.Fatalf("%+v", p)
	}
	if !p.GPUQuiet || !p.NativeMemMeasured || len(p.VMDisks) != 1 || p.VMDisks[0].At.IsZero() || p.Storage == nil || p.Storage.At.IsZero() {
		t.Fatalf("a Windows worker reports these too: %+v", p)
	}
	m.Probe.GPUs[0].TempC, m.Probe.Version = 83, "0.1.0"
	if err := writeMachine(dir, m); err != nil {
		t.Fatal(err)
	}
	if p = ask(); p.GPUs[0].TempC != 83 || p.Version != "0.1.0" {
		t.Fatalf("after a change: %d degrees, version %s", p.GPUs[0].TempC, p.Version)
	}
}

// What would change this computer is answered, not done, and an older
// worker's missing calls are missing.
func TestSimWorkerLeavesThisComputerAlone(t *testing.T) {
	m := Laptop()
	m.Lacks = []string{"mirror-haves"}
	slept := make(chan bool, 1)
	calls := simCalls(testMachine(t, m), m, func() { slept <- true })
	for _, c := range []struct {
		name string
		args []string
		err  string
	}{
		{"sleep", nil, ""}, {"stay-awake", nil, ""}, {"windows-image-retry", nil, ""},
		{"send-wake", []string{"02:00:00:00:00:01", "127.0.0.1"}, ""},
		{"capabilities", []string{"linux_vm=on"}, ""}, {"interactive", []string{"on"}, ""},
		{"windows-vm", []string{"start"}, "not simulated"}, {"fetch-canary", []string{"1"}, "not simulated"},
	} {
		_, err := calls[c.name](context.Background(), c.args, nil, nil)
		if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.err)
		}
	}
	if !<-slept {
		t.Error("the fleet wasn't told it sleeps")
	}
	if calls["mirror-haves"] != nil || calls["attach"] == nil {
		t.Error("it knows a call it lacks, or lacks one it knows")
	}
	// The stand-ins replace calls a worker has: a renamed one would run.
	for name := range calls {
		if worker.Calls("x")[name] == nil {
			t.Errorf("a worker has no call %q any more", name)
		}
	}
}

func TestSimWorkerRefusesAnotherHome(t *testing.T) {
	dir := testMachine(t, Laptop())
	t.Setenv("HOME", t.TempDir())
	if err := ServeWorker(context.Background(), dir, nil); err == nil || !strings.Contains(err.Error(), "isn't the simulated machine's") {
		t.Fatalf("it served from another home: %v", err)
	}
}

func TestContainerJobBecomesAHostJob(t *testing.T) {
	req := onThisHost(worker.ExecRequest{SnapshotRef: "r", Container: &model.Container{}, Features: []string{"cuda"}})
	if req.Container != nil || slices.Contains(req.Features, "cuda") {
		t.Fatalf("%+v", req)
	}
	if onThisHost(worker.ExecRequest{}).NativeMac {
		t.Fatal("a job in place became a shipped one")
	}
}
