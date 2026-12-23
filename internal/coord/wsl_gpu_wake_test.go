package coord

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// sleepyWindowsGPU is a Windows machine that sleeps when idle, with an
// NVIDIA card that no container has proven to use yet: what its worker says
// about that is note, "" for a worker from before the check.
func sleepyWindowsGPU(note string) model.Machine {
	on := true
	m := model.Machine{Name: "win-pc", OS: "windows", Arch: "amd64", Online: true, Cores: 8, MemTotalMB: 32768, MemAvailMB: 24000,
		LinuxVM: &on, LinuxVMHost: &model.HostCheck{}, Power: ready(), AutoSleep: true,
		Features: []string{"windows", "amd64", "git", "linux-vm", "linux", "docker", "cuda"},
		GPUs:     []model.GPU{{Vendor: "nvidia", Driver: "nvidia", Model: "NVIDIA GeForce RTX 4070", MemMB: 12288, Caps: []string{"cuda"}}},
		Docker:   &model.DockerEngine{Platform: "linux/amd64", CPUs: 8, MemMB: 16384}}
	if note != "" {
		m.Readiness = []model.ReadyItem{{What: model.ContainerGPUWhat, Detail: note}}
	}
	return m
}

func cudaContainerJob() model.Job {
	return model.Job{ID: "train", State: model.StateQueued, Command: "true", SnapshotRef: "x", WorkDir: "/w", CreatedAt: time.Now(),
		Container: &model.Container{Image: "img"}, Needs: model.Needs{Cores: 2, MemMB: 2048, Features: []string{"cuda"}}}
}

// Whether containers reach a Windows machine's GPU is found out by its
// worker, awake: while that is open, a job that needs it wakes the machine
// and keeps it awake. A check that failed is an answer, and doesn't.
func TestAnOpenGPUCheckWakesAndKeepsAWindowsMachineAwake(t *testing.T) {
	for _, tc := range []struct {
		name, note string
		worth      bool
		why, short string // while it is asleep and nobody wakes it
	}{
		{"checking", "checking with NVIDIA's sample image that a container computes with CUDA (once, a few minutes)", true,
			"needs cuda; waits for win-pc: asleep, and its Linux VM (WSL 2) gives containers no GPU yet: checking with NVIDIA's sample image that a container computes with CUDA (once, a few minutes)",
			"Waits for win-pc to wake"},
		{"older worker", "", true,
			"needs cuda; waits for win-pc: asleep, and its Linux VM (WSL 2) gives containers no GPU: its worker is older than the coordinator and can't check it",
			"Waits for win-pc to wake"},
		{"failed", model.ContainerGPUFailed + "Windows blocks the GPU in WSL; Takt checks again in 50 min, or when takt doctor runs", false,
			"needs cuda; waits for win-pc: asleep, and its Linux VM (WSL 2) gives containers no GPU: Windows blocks the GPU in WSL",
			"Waits for win-pc"},
	} {
		now := time.Now()
		job := cudaContainerJob()
		m := sleepyWindowsGPU(tc.note)

		c, slept, woke := powerCoord(t)
		c.mu.Lock()
		c.lastBusy = map[string]time.Time{"win-pc": now.Add(-2 * AutoSleepAfter)}
		c.powerTickLocked([]model.Machine{m}, nil, []model.Job{job}, nil, now)
		c.mu.Unlock()
		if n := got(slept); (n == "") != tc.worth {
			t.Errorf("%s: went to sleep: %q", tc.name, n)
		}

		m.Online, m.AsleepSince = false, now.Add(-time.Hour)
		c.mu.Lock()
		c.powerTickLocked([]model.Machine{m}, nil, []model.Job{job}, nil, now)
		c.mu.Unlock()
		if n := got(woke); (n == "win-pc") != tc.worth {
			t.Errorf("%s: woke %q", tc.name, n)
		}
		acts := sched.Plan(sched.Snapshot{Now: now, Machines: []model.Machine{m}, Queued: []model.Job{job}})
		if waking := len(acts) == 1 && acts[0].Kind == sched.ActionWait && acts[0].Machine == "win-pc"; waking != tc.worth {
			t.Errorf("%s: %+v", tc.name, acts)
		}
		w := waitWordsFor(job, []model.MachineStatus{{Machine: m}}, map[string]sched.Usage{}, "", nil, false, now)
		if w.why != tc.why || w.short != tc.short || w.person == tc.worth {
			t.Errorf("%s:\n %q\n %q (person %v), want\n %q\n %q", tc.name, w.why, w.short, w.person, tc.why, tc.short)
		}
	}
}

// A machine that is awake and proved it, or one that is away but could run
// the job, comes before one whose containers' GPU is open.
func TestAnOpenGPUCheckHoldsNoJobAnotherMachineRuns(t *testing.T) {
	now := time.Now()
	asleep := sleepyWindowsGPU("checking")
	asleep.Online, asleep.AsleepSince, asleep.Cores = false, now.Add(-time.Hour), 32
	proved := sleepyWindowsGPU("")
	proved.Name, proved.Docker.GPUCaps, proved.Cores = "win-two", []string{"cuda"}, 4
	job := cudaContainerJob()
	job.Needs.Cores = 6 // more than win-two has
	acts := sched.Plan(sched.Snapshot{Now: now, Machines: []model.Machine{asleep, proved}, Queued: []model.Job{job}})
	if len(acts) != 1 || acts[0].Kind != sched.ActionStart || acts[0].Machine != "win-two" {
		t.Errorf("%+v", acts)
	}
	proved.Online = false
	w := waitWordsFor(job, []model.MachineStatus{{Machine: asleep}, {Machine: proved}}, map[string]sched.Usage{}, "", nil, false, now)
	if strings.Contains(w.why, "gives containers no GPU") {
		t.Errorf("%q", w.why)
	}
}
