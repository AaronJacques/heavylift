package coord

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/worker"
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
			"needs cuda; waits for win-pc: asleep since SINCE, and its Linux VM (WSL 2) gives containers no GPU yet: checking with NVIDIA's sample image that a container computes with CUDA (once, a few minutes)",
			"Waits for win-pc to wake"},
		{"older worker", "", true,
			"needs cuda; waits for win-pc: asleep since SINCE, and its Linux VM (WSL 2) gives containers no GPU: its worker is older than the coordinator and can't check it",
			"Waits for win-pc to wake"},
		{"failed", model.ContainerGPUFailed + "Windows blocks the GPU in WSL; Takt checks again in 50 min, or when takt doctor runs", false,
			"needs cuda; waits for win-pc: asleep since SINCE, and its Linux VM (WSL 2) gives containers no GPU: Windows blocks the GPU in WSL",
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
		tc.why = strings.ReplaceAll(tc.why, "SINCE", sched.SinceClock(m.AsleepSince, now))
		if w.why != tc.why || w.short != tc.short || w.person == tc.worth {
			t.Errorf("%s:\n %q\n %q (person %v), want\n %q\n %q", tc.name, w.why, w.short, w.person, tc.why, tc.short)
		}
	}
}

// With one GPU machine in the fleet, a job doesn't stay behind when the
// check failed for something that passes: it wakes the machine for the next
// try, once an hour at most, and lets it sleep in between. A failure that
// someone must fix first neither wakes it nor keeps it awake.
func TestAWaitingJobWakesAWindowsMachineForEachGPUCheck(t *testing.T) {
	const step, day = 30 * time.Second, 24 * time.Hour
	for _, tc := range []struct {
		name          string
		asleep, fix   bool // asleep when the job comes; the failure needs a person
		pinned        bool
		passes        time.Duration // when the cause is gone, 0 for never
		fewest, wakes int
	}{
		{name: "awake at first", fewest: 18, wakes: 24},
		{name: "asleep at first", asleep: true, fewest: 18, wakes: 24},
		{name: "a job for that machine alone", pinned: true, fewest: 18, wakes: 24},
		{name: "passes after five hours", passes: 5 * time.Hour, fewest: 4, wakes: 6},
		{name: "needs a person", fix: true},
		{name: "asleep, needs a person", asleep: true, fix: true, fewest: 1, wakes: 1},
	} {
		c, slept, woke := powerCoord(t)
		begin := time.Now()
		job := cudaContainerJob()
		m := sleepyWindowsGPU("checking")
		if tc.pinned {
			m.Features = append(m.Features, "on:win-pc")
			job.Needs.Features = append(job.Needs.Features, "on:win-pc")
		}
		m.LastProbeAt = begin
		if tc.asleep {
			m.Online, m.AsleepSince = false, begin
		}
		var failedAt, checkedFrom, lastWake time.Time // of the worker's last check, of the one that runs, and Takt's last wake
		if !tc.asleep {
			checkedFrom = begin
		}
		wakes, started, up := 0, time.Duration(0), time.Duration(0)
		for at := time.Duration(0); at < day; at += step {
			now := begin.Add(at)
			if m.Online { // its worker, which checks for a minute
				up += step
				if checkedFrom.IsZero() && !tc.fix && now.Sub(failedAt) >= model.ContainerGPURetry {
					checkedFrom = now
				}
				note := model.ReadyItem{What: model.ContainerGPUWhat, Detail: "checking"}
				switch {
				case checkedFrom.IsZero() || now.Sub(checkedFrom) >= time.Minute:
					if !checkedFrom.IsZero() {
						failedAt, checkedFrom = now, time.Time{}
						if tc.passes > 0 && at >= tc.passes {
							m.Docker.GPUCaps = []string{"cuda"}
						}
					}
					note.Detail = model.ContainerGPUFailed + "exit status 1"
					if !tc.fix {
						note.RetryInSec = int((model.ContainerGPURetry - now.Sub(failedAt)) / time.Second)
					}
				}
				m.Readiness, m.LastProbeAt = []model.ReadyItem{note}, now
			}
			acts := sched.Plan(sched.Snapshot{Now: now, Machines: []model.Machine{m}, Queued: []model.Job{job}})
			if len(acts) == 1 && acts[0].Kind == sched.ActionStart {
				started = at
				break
			}
			c.mu.Lock()
			c.powerTickLocked([]model.Machine{m}, nil, []model.Job{job}, nil, now)
			woken, toSleep := c.wokeAt["win-pc"].Equal(now), m.Online && at > 0 && c.lastBusy["win-pc"].Equal(now)
			c.mu.Unlock()
			switch {
			case woken:
				if got(woke) != "win-pc" {
					t.Fatalf("%s: not woken", tc.name)
				}
				if wakes++; !lastWake.IsZero() && now.Sub(lastWake) < model.ContainerGPURetry {
					t.Errorf("%s: woken again after %s", tc.name, now.Sub(lastWake))
				}
				lastWake = now
				m.Online, m.AsleepSince = true, time.Time{}
				if failedAt.IsZero() {
					checkedFrom = now
				}
				c.mu.Lock()
				c.noteConnectedLocked("win-pc", true, now)
				c.mu.Unlock()
			case toSleep:
				if got(slept) != "win-pc" {
					t.Fatalf("%s: not put to sleep", tc.name)
				}
				m.Online, m.AsleepSince = false, now
			}
		}
		if wakes < tc.fewest || wakes > tc.wakes {
			t.Errorf("%s: woken %d times, want %d to %d", tc.name, wakes, tc.fewest, tc.wakes)
		}
		if (tc.passes > 0) != (started > 0) || started > tc.passes+2*time.Hour {
			t.Errorf("%s: started after %s", tc.name, started)
		}
		if up > day/4 {
			t.Errorf("%s: awake for %s of a day", tc.name, up)
		}
	}
}

// A job whose machine checks again by itself waits for that, not for a
// person: an agent's takt run doesn't give up on it.
func TestAGPUCheckThatRunsAgainNeedsNoPerson(t *testing.T) {
	now := time.Now()
	m := sleepyWindowsGPU(model.ContainerGPUFailed + "exit status 1; Takt checks again in 50 min, or when takt doctor runs")
	m.Readiness[0].RetryInSec, m.LastProbeAt = 3000, now
	words := func() waitWords {
		return waitWordsFor(cudaContainerJob(), []model.MachineStatus{{Machine: m}}, map[string]sched.Usage{}, "", nil, false, now)
	}
	if w := words(); w.person || w.short != "Waits for win-pc to check its containers' GPU" || !strings.HasSuffix(w.why, "gives containers no GPU yet: exit status 1; Takt checks again in 50 min, or when takt doctor runs") {
		t.Errorf("awake: %+v", w)
	}
	m.Online, m.AsleepSince = false, now
	if w := words(); w.person || w.short != "Waits for win-pc to wake" || !strings.HasSuffix(w.why, "asleep since "+sched.SinceClock(now, now)+", and its Linux VM (WSL 2) gives containers no GPU yet: exit status 1") {
		t.Errorf("asleep: %+v", w)
	}
}

// A worker from before the check that can't update to this coordinator's
// build, or never does, won't answer: no job wakes its machine or keeps it
// awake for that, not even one Takt just woke it for, and the job says why.
func TestAWorkerThatCantUpdateIsNotKeptAwakeForItsGPU(t *testing.T) {
	const blocked = "this machine, on the release 0.4.0, doesn't move to a pre-release on its own"
	for _, tc := range []struct {
		name, version, noteFor string
		worth                  bool
		why                    string
	}{
		{"can't update", "0.4.0", model.BuildVersion, false, ", nor update itself: " + blocked},
		{"couldn't to another build", "0.4.0", "0.0.1", true, ""},
		{"updates", "0.4.0", "", true, ""},
		{"a development build", "dev-1234567", "", false, ", nor update itself: it is the development build dev-1234567"},
	} {
		now := time.Now()
		job := cudaContainerJob()
		m := sleepyWindowsGPU("")
		m.Version = tc.version
		if tc.noteFor != "" {
			m.Readiness = []model.ReadyItem{{What: model.UpdateNoteWhat + tc.noteFor, Detail: blocked, Fix: "Run Takt's installer here."}}
		}
		c, slept, woke := powerCoord(t)
		c.mu.Lock()
		c.lastBusy = map[string]time.Time{"win-pc": now.Add(-2 * AutoSleepAfter)}
		c.wokeFor = map[string]map[string]time.Time{"win-pc": {job.ID: now.Add(-2 * AutoSleepAfter)}}
		c.powerTickLocked([]model.Machine{m}, nil, []model.Job{job}, nil, now)
		c.mu.Unlock()
		if n := got(slept); (n == "") != tc.worth {
			t.Errorf("%s: went to sleep: %q", tc.name, n)
		}
		wait := func() waitWords {
			return waitWordsFor(job, []model.MachineStatus{{Machine: m}}, map[string]sched.Usage{}, "", nil, false, now)
		}
		const older = "gives containers no GPU: its worker is older than the coordinator and can't check it"
		if w := wait(); !strings.HasSuffix(w.why, older+tc.why) && !(tc.worth && strings.HasSuffix(w.why, older+"; it takes the job once it updates")) {
			t.Errorf("%s: %q", tc.name, w.why)
		}
		m.Online, m.AsleepSince = false, now.Add(-time.Hour)
		c.mu.Lock()
		c.powerTickLocked([]model.Machine{m}, nil, []model.Job{job}, nil, now)
		c.mu.Unlock()
		if n := got(woke); (n == "win-pc") != tc.worth {
			t.Errorf("%s: woke %q", tc.name, n)
		}
		if w := wait(); !strings.HasSuffix(w.why, older+tc.why) || w.person == tc.worth {
			t.Errorf("%s, asleep: %q (person %v)", tc.name, w.why, w.person)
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

// With one GPU machine in the fleet, a job whose container found the GPU
// gone waits in the queue, says why, and isn't sent straight back there: it
// runs once a check passes again.
func TestAJobWhoseWSLGPUIsGoneWaitsInTheQueue(t *testing.T) {
	c, _, _ := powerCoord(t)
	m := sleepyWindowsGPU("")
	m.Docker.GPUCaps = []string{"cuda"}
	if err := c.store.UpsertMachine(m); err != nil {
		t.Fatal(err)
	}
	j := cudaContainerJob()
	j.State, j.Machine, j.StartedAt, j.LogPath = model.StateRunning, "win-pc", time.Now(), t.TempDir()+"/log"
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	const why = "WSL gave the Linux VM no GPU (/dev/dxg is missing)"
	c.handleInfraFailure(j, m, worker.WSLGPULost+why, 0)

	back, _, _ := c.store.GetJob(j.ID)
	if back.State != model.StateQueued || back.Retries != 0 || len(back.TriedMachines) != 0 || back.Attempt() != 1 || !strings.Contains(back.Reason, why) {
		t.Fatalf("%s, retries %d, tried %v, attempt %d: %q", back.State, back.Retries, back.TriedMachines, back.Attempt(), back.Reason)
	}
	if log, _ := os.ReadFile(j.LogPath); !strings.Contains(string(log), why) {
		t.Errorf("its log: %q", log)
	}
	place := func() ([]sched.Action, waitWords) {
		ms, err := c.store.ListMachines()
		if err != nil || len(ms) != 1 {
			t.Fatalf("%v %v", ms, err)
		}
		now := time.Now()
		return sched.Plan(sched.Snapshot{Now: now, Machines: ms, Queued: []model.Job{back}}),
			waitWordsFor(back, []model.MachineStatus{{Machine: ms[0]}}, map[string]sched.Usage{}, "", nil, false, now)
	}
	if acts, w := place(); len(acts) != 0 || w.person || w.why != "needs cuda; waits for win-pc: its Linux VM (WSL 2) gives containers no GPU yet: "+why {
		t.Errorf("%+v, waits: %q", acts, w.why)
	}
	// Its next probes say the same, then that a check passed.
	if err := c.store.UpsertMachine(m); err != nil {
		t.Fatal(err)
	}
	if acts, _ := place(); len(acts) != 1 || acts[0].Kind != sched.ActionStart || acts[0].Machine != "win-pc" {
		t.Errorf("after a check that passed: %+v", acts)
	}
}

// A job cancelled just as its container found the GPU gone stays cancelled,
// and one already on its next attempt goes on. The machine's offer is gone
// all the same.
func TestAJobThatIsOverIsNotRequeuedWithoutItsGPU(t *testing.T) {
	for _, tc := range []struct {
		name string
		now  func(j *model.Job) // what came first
	}{
		{"cancelled", func(j *model.Job) { j.State, j.Reason = model.StateCancelled, "you cancelled it" }},
		{"on its next attempt", func(j *model.Job) { j.Requeues++ }},
	} {
		c, _, _ := powerCoord(t)
		m := sleepyWindowsGPU("")
		m.Docker.GPUCaps = []string{"cuda"}
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
		ran := cudaContainerJob()
		ran.State, ran.Machine, ran.StartedAt, ran.LogPath = model.StateRunning, "win-pc", time.Now(), t.TempDir()+"/log"
		cur := ran
		tc.now(&cur)
		if err := c.store.SaveJob(cur); err != nil {
			t.Fatal(err)
		}
		// handleInfraFailure read the job before that, and passes it on.
		c.requeueWithoutGPU(ran, "win-pc", "/dev/dxg is missing")
		if got, _, _ := c.store.GetJob(ran.ID); got.State != cur.State || got.Reason != cur.Reason || got.Attempt() != cur.Attempt() {
			t.Errorf("%s: became %s on attempt %d: %q", tc.name, got.State, got.Attempt(), got.Reason)
		}
		if m, _, _ := c.store.GetMachine("win-pc"); m.Docker.HasGPUCap("cuda") {
			t.Errorf("%s: win-pc still offers its GPU", tc.name)
		}
	}
}

// A machine whose Docker went too, a moment after its GPU, is remembered
// without the GPU: by what it could do before, the job would go there again.
func TestAGPUThatIsGoneIsNotRemembered(t *testing.T) {
	c, _, _ := powerCoord(t)
	m := sleepyWindowsGPU("")
	m.Docker.GPUCaps = []string{"cuda"}
	if err := c.store.UpsertMachine(m); err != nil {
		t.Fatal(err)
	}
	c.probeFn = func(context.Context, model.Machine) (model.Machine, error) { return dockerLess(m, false), nil }
	if err := c.probeRemote(m, false); err != nil {
		t.Fatal(err)
	}
	c.requeueWithoutGPU(cudaContainerJob(), "win-pc", "/dev/dxg is missing")
	got, _, _ := c.store.GetMachine("win-pc")
	if got.WithDocker == nil {
		t.Fatal("its Docker isn't remembered: this shows nothing")
	}
	if got.LastWithDocker().Docker.HasGPUCap("cuda") {
		t.Fatalf("remembered with its GPU: %+v", got.WithDocker)
	}
}

// The queue's one sentence says a job waits for the check of a machine's
// containers' GPU, whatever the check itself waits for: not for an image,
// nor for room.
func TestAWaitForTheGPUCheckIsWordedAsOne(t *testing.T) {
	now := time.Now()
	for _, note := range []string{
		"checking with NVIDIA's sample image that a container computes with CUDA (once, a few minutes)",
		"checking again with NVIDIA's sample image that a container computes with CUDA, after: exit status 1",
		"waits for 1 GB of free GPU memory to check that a container computes with CUDA",
		"waits for free GPU memory: the check found none; Takt checks again in 50 min, or when takt doctor runs",
	} {
		one := sleepyWindowsGPU(note)
		two := one
		two.Name = "win-two"
		w := waitWordsFor(cudaContainerJob(), []model.MachineStatus{{Machine: one}}, map[string]sched.Usage{}, "", nil, false, now)
		if w.short != "Waits for win-pc to check its containers' GPU" || !strings.HasSuffix(w.why, note) {
			t.Errorf("%q: %q, in full %q", note, w.short, w.why)
		}
		w = waitWordsFor(cudaContainerJob(), []model.MachineStatus{{Machine: one}, {Machine: two}}, map[string]sched.Usage{}, "", nil, false, now)
		if w.short != "Waits for a machine to check its containers' GPU" {
			t.Errorf("two machines, %q: %q", note, w.short)
		}
	}
}

// A PC that was shut down before its containers' GPU was ever checked is off,
// not offline: someone has to turn it on.
func TestAWaitForAnUncheckedGPUSaysThatTheMachineIsOff(t *testing.T) {
	now := time.Date(2026, 12, 23, 14, 3, 0, 0, time.Local)
	left := now.Add(-23 * time.Minute)
	const note = ", and its Linux VM (WSL 2) gives containers no GPU: Windows blocks the GPU in WSL"
	for want, change := range map[string]func(*model.Machine){
		"off since 13:40":     func(m *model.Machine) { m.ShutDownAt, m.OfflineSince = left, left },
		"offline since 13:40": func(m *model.Machine) { m.OfflineSince = left },
		"asleep since 13:40":  func(m *model.Machine) { m.AsleepSince = left },
	} {
		m := sleepyWindowsGPU(model.ContainerGPUFailed + "Windows blocks the GPU in WSL; Takt checks again in 50 min, or when takt doctor runs")
		m.Online = false
		change(&m)
		w := waitWordsFor(cudaContainerJob(), []model.MachineStatus{{Machine: m}}, nil, "", nil, false, now)
		if w.why != "needs cuda; waits for win-pc: "+want+note || !w.person {
			t.Errorf("%s: %q (person %v)", want, w.why, w.person)
		}
	}
}
