package sched

import (
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// wslPC is a 32 GB PC whose WSL VM has left 7987 MB free, and a native job
// that asks for 8 GB and has waited longer than ClampAfter.
func wslPC(now time.Time) (model.Machine, model.Job) {
	m := model.Machine{Name: "win-pc", OS: "windows", Arch: "amd64", Online: true, Cores: 16, MemTotalMB: 32691, MemAvailMB: 7987,
		Features: []string{"windows", "amd64", "git", "powershell", "docker"}, Docker: &model.DockerEngine{Platform: "linux/amd64", CPUs: 16, MemMB: 16345, Compose: true}}
	j := model.Job{ID: "render", Kind: "render", Priority: model.PriorityCheck, State: model.StateQueued, CreatedAt: now.Add(-3 * time.Minute), SnapshotRef: "refs/takt/snap-1",
		Needs: model.Needs{Cores: 2, MemMB: 8192, Features: []string{"windows"}}}
	return m, j
}

// waitsUnclamped says that j, planned, neither starts nor is clamped on m.
func waitsUnclamped(t *testing.T, now time.Time, m model.Machine, running []model.Job, j model.Job) {
	t.Helper()
	for _, a := range Plan(Snapshot{Now: now, Machines: []model.Machine{m}, Running: running, Queued: []model.Job{j}}) {
		if a.Kind == ActionStart {
			t.Errorf("it starts with %d MB: %s", a.ClampMemMB, a.ClampNote)
		}
	}
	if n, note := ClampNeeds([]model.Machine{m}, UsageOf([]model.Machine{m}, running, nil, now), j, EffectiveNeeds(j, nil), now); n.MemMB != 8192 || note != "" {
		t.Errorf("clamped to %d MB: %s", n.MemMB, note)
	}
}

// A container job on a PC runs in Takt's own WSL VM, whose memory comes back
// after it: a native job waits for that, and isn't started with less than it
// asked for. A Mac's Docker VM may be the person's, and counts for nothing.
func TestAContainerJobsMemoryInWSLComesBack(t *testing.T) {
	now := time.Now()
	m, j := wslPC(now)
	running := model.Job{ID: "web", Kind: "web", State: model.StateRunning, Machine: m.Name, StartedAt: now.Add(-time.Minute),
		Container: &model.Container{Image: "webapp"}, Needs: model.Needs{Cores: 2, MemMB: 4096}}
	waitsUnclamped(t, now, m, []model.Job{running}, j)

	m.MemAvailMB = 20000 // and starts whole once there is room
	acts := Plan(Snapshot{Now: now, Machines: []model.Machine{m}, Running: []model.Job{running}, Queued: []model.Job{j}})
	if len(acts) != 1 || acts[0].Kind != ActionStart || acts[0].ClampMemMB != 0 {
		t.Errorf("with 20000 MB free: %+v", acts)
	}

	mac := model.Machine{Name: "mac", OS: "darwin", Online: true, LinuxVMUp: true, Cores: 10, MemTotalMB: 16384, MemAvailMB: 6389, Docker: &model.DockerEngine{CPUs: 6, MemMB: 8192}}
	if got := MemCeilingMB(mac, Usage{MemMB: 4096, VMMemMB: 4096}, model.Job{}); got != 6389-819 {
		t.Errorf("a Mac's ceiling is %d", got)
	}
}

// The VM holds its memory for a while after its last job, also while the
// machine measures what its native jobs use.
func TestALinuxVMStillUpHoldsMemoryThatComesBack(t *testing.T) {
	now := time.Now()
	for name, measured := range map[string]bool{"native jobs measured": true, "not measured": false} {
		t.Run(name, func(t *testing.T) {
			m, j := wslPC(now)
			m.NativeMemMeasured = measured
			if got := nativeMemoryReady(m, Usage{}, j); got != measured {
				t.Fatalf("judged by measurement: %v, this shows nothing", got)
			}
			m.LinuxVMUp = true
			waitsUnclamped(t, now, m, nil, j)
			m.LinuxVMUp = false // other programs hold it
			if n, _ := ClampNeeds([]model.Machine{m}, nil, j, EffectiveNeeds(j, nil), now); n.MemMB != 6144 {
				t.Errorf("with the VM stopped it gets %d MB", n.MemMB)
			}
		})
	}
}

// A VM that is never idle for long gives no memory back, and what isn't free
// may be other programs' anyway. A job waits for it for VMMemoryWait, and then
// gets what the machine has without it.
func TestAJobDoesntWaitForAVMsMemoryForever(t *testing.T) {
	now := time.Now()
	m, j := wslPC(now)
	m.LinuxVMUp = true
	snap := Snapshot{Now: now, Machines: []model.Machine{m}, Queued: []model.Job{j}}
	if MemShort(snap)["render"] || !MemShortWithoutVM(snap)["render"] {
		t.Fatalf("short %v, without the VM %v", MemShort(snap), MemShortWithoutVM(snap))
	}
	j.MemShortSince, j.VMMemorySince = now, now.Add(-VMMemoryWait+time.Second)
	waitsUnclamped(t, now, m, nil, j)
	snap.Queued[0].MemShortSince, snap.Queued[0].VMMemorySince = now, now.Add(-VMMemoryWait)
	if acts := Plan(snap); len(acts) != 1 || acts[0].Kind != ActionStart || acts[0].ClampMemMB != 6144 {
		t.Errorf("after %s: %+v", VMMemoryWait, acts)
	}
	snap.Machines[0].MemAvailMB = 20000
	if len(MemShortWithoutVM(snap)) != 0 {
		t.Error("20000 MB free is short")
	}
}

// Too little memory to run in at all is short of memory too: a machine that
// swings around that doesn't have a job wait afresh each time.
func TestNoMemoryAtAllIsNoBreakInAShortage(t *testing.T) {
	now := time.Now()
	m, j := wslPC(now)
	for _, free := range []int{2000, 1500, 1} { // the last two less than admission keeps free
		m.MemAvailMB = free
		if snap := (Snapshot{Now: now, Machines: []model.Machine{m}, Queued: []model.Job{j}}); !MemShort(snap)["render"] || !MemShortWithoutVM(snap)["render"] {
			t.Errorf("%d MB free is enough for 8 GB", free)
		}
	}
	m.Online = false
	if snap := (Snapshot{Now: now, Machines: []model.Machine{m}, Queued: []model.Job{j}}); MemShort(snap)["render"] {
		t.Error("short of memory with no machine there")
	}
}
