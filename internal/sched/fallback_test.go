package sched

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/power"
)

// fallbackFleet is win-pc, a Windows machine with a GPU whose Linux VM runs
// container jobs, and laptop, a fallback Mac with its Linux VM on.
func fallbackFleet() (winPC, laptop model.Machine) {
	winPC = windowsWithWSL("win-pc")
	winPC.AutoSleep, winPC.Power = true, &power.Info{Wakeable: true, CanSuspend: true, MAC: "00:00:5e:00:53:01"}
	winPC.Features = append(winPC.Features, "cuda")
	winPC.GPUs = []model.GPU{{Vendor: "nvidia", MemMB: 11264, Caps: []string{"cuda"}}}
	on := true
	laptop = model.Machine{Name: "laptop", OS: "darwin", Arch: "arm64", Online: true, Laptop: true, Fallback: true,
		Cores: 10, MemTotalMB: 24576, MemAvailMB: 16000, LinuxVM: &on, Features: []string{"darwin", "arm64", "metal", "docker", "linux-vm", "macos-vm"},
		GPUs:   []model.GPU{{Vendor: "apple", Shared: true, Caps: []string{"metal"}}},
		Docker: &model.DockerEngine{Platform: "linux/arm64", CPUs: 6, MemMB: 12288, Compose: true}}
	return winPC, laptop
}

// away is m as its link drops: offline since then, waking for nothing.
func away(m model.Machine, since time.Time) model.Machine {
	m.Online, m.OfflineSince, m.AutoSleep = false, since, false
	return m
}

// A fallback machine takes a job only once every regular machine that could
// run it is away: off, offline for FallbackAfter, or not to be woken. Full,
// stopped, draining or on its way back is not away.
func TestFallbackOnlyWhenRegularMachinesAreAway(t *testing.T) {
	now := time.Now()
	winPC, laptop := fallbackFleet()
	asleep := func(m *model.Machine) { m.Online, m.AsleepSince = false, now.Add(-time.Hour) }
	for name, c := range map[string]struct {
		change  func(m *model.Machine)
		full    bool
		gaveUp  bool
		fallsTo bool
	}{
		"idle":                        {change: func(*model.Machine) {}},
		"full":                        {change: func(*model.Machine) {}, full: true},
		"jobs off":                    {change: func(m *model.Machine) { m.PausedSince = now.Add(-time.Hour) }},
		"draining":                    {change: func(m *model.Machine) { m.DrainingSince = now.Add(-time.Hour) }},
		"offline for a minute":        {change: func(m *model.Machine) { *m = away(*m, now.Add(-time.Minute)) }},
		"offline for two minutes":     {change: func(m *model.Machine) { *m = away(*m, now.Add(-FallbackAfter)) }, fallsTo: true},
		"connected, no answer yet":    {change: func(m *model.Machine) { *m = away(*m, now.Add(-time.Hour)); m.Linked = true }},
		"connected after a late wake": {change: func(m *model.Machine) { m.Online, m.OfflineSince, m.Linked = false, now.Add(-time.Hour), true }, gaveUp: true},
		"connected, lid closed":       {change: func(m *model.Machine) { asleep(m); m.LidClosed, m.Linked = true, true }, fallsTo: true},
		"asleep, Takt wakes it":       {change: asleep},
		"dropped off, Takt wakes it":  {change: func(m *model.Machine) { m.Online, m.OfflineSince = false, now.Add(-time.Hour) }},
		"asleep, the wake is too old": {change: asleep, gaveUp: true, fallsTo: true},
		"asleep, a wake failed":       {change: func(m *model.Machine) { asleep(m); m.WakeFailures = 1 }, fallsTo: true},
		"won't wake":                  {change: func(m *model.Machine) { asleep(m); m.WakeFailures = model.MaxWakeTries }, fallsTo: true},
		"asleep with no way to wake":  {change: func(m *model.Machine) { asleep(m); m.Power = nil }, fallsTo: true},
		"lid closed":                  {change: func(m *model.Machine) { asleep(m); m.LidClosed = true }, fallsTo: true},
		"off":                         {change: func(m *model.Machine) { *m = away(*m, now); m.ShutDownAt = now }, fallsTo: true},
		"waits for a login":           {change: func(m *model.Machine) { *m = away(*m, now); m.ShutDownAt, m.FileVault = now, true }, fallsTo: true},
		"offline and jobs off":        {change: func(m *model.Machine) { *m = away(*m, now.Add(-time.Hour)); m.PausedSince = now }, fallsTo: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := winPC
			c.change(&m)
			snap := Snapshot{Now: now, Machines: []model.Machine{laptop, m}, Queued: []model.Job{containerJob("j", 2, 2048)}, WakeGaveUp: map[string]bool{"win-pc": c.gaveUp}}
			if c.full {
				full := containerJob("full", 12, 15000)
				full.State, full.Machine = model.StateRunning, "win-pc"
				snap.Running = []model.Job{full}
			}
			acts := Plan(snap)
			on := ""
			for _, a := range acts {
				if a.Kind == ActionStart {
					on = a.Machine
				}
				if a.Kind == ActionWait && a.Machine == "laptop" {
					t.Errorf("it would wake the laptop: %+v", a)
				}
			}
			if (on == "laptop") != c.fallsTo {
				t.Fatalf("fallback %v, got %+v", c.fallsTo, acts)
			}
			if c.fallsTo && !strings.HasPrefix(acts[0].Reason, "on the fallback machine laptop: win-pc ") {
				t.Errorf("it doesn't say why: %q", acts[0].Reason)
			}
		})
	}
}

// The note names each machine it stands in for.
func TestAFallbackStartSaysWhoIsAway(t *testing.T) {
	now := time.Now()
	winPC, laptop := fallbackFleet()
	since := now.Add(-time.Hour)
	winPC = away(winPC, since)
	server := winHost("build-box")
	server.Online, server.ShutDownAt = false, since
	acts := Plan(Snapshot{Now: now, Machines: []model.Machine{laptop, winPC, server}, Queued: []model.Job{containerJob("j", 2, 2048)}})
	at := SinceClock(since, now)
	if want := "on the fallback machine laptop: win-pc is offline since " + at + ", build-box is off since " + at; len(acts) != 1 || acts[0].Reason != want {
		t.Fatalf("got %+v, want %q", acts, want)
	}
}

// One regular machine that is only busy keeps every job off the fallback,
// but not a job only the machine that is away could run.
func TestFallbackGoesByTheMachinesThatCouldRunTheJob(t *testing.T) {
	now := time.Now()
	winPC, laptop := fallbackFleet()
	winPC = away(winPC, now.Add(-time.Hour))
	small := winHost("small")
	small.MemTotalMB, small.MemAvailMB, small.Docker.MemMB = 6144, 5500, 6144
	full := containerJob("full", 2, 5000)
	full.State, full.Machine = model.StateRunning, "small"
	snap := Snapshot{Now: now, Machines: []model.Machine{laptop, winPC, small}, Running: []model.Job{full}, Queued: []model.Job{containerJob("j", 2, 2048)}}
	if acts := Plan(snap); len(acts) != 0 {
		t.Fatalf("a full machine that could run it is online: %+v", acts)
	}
	snap.Queued = []model.Job{containerJob("big", 2, 8192)}
	if acts := Plan(snap); len(acts) != 1 || acts[0].Machine != "laptop" {
		t.Fatalf("only win-pc could run it, and is away: %+v", acts)
	}
	// Bigger than win-pc's Linux VM: it would run there with less, so it
	// does on the laptop too.
	snap.Machines, snap.Running = []model.Machine{laptop, winPC}, nil
	snap.Queued = []model.Job{containerJob("huge", 2, 20480)}
	if acts := Plan(snap); len(acts) != 1 || acts[0].Machine != "laptop" || acts[0].ClampNote == "" {
		t.Fatalf("a job clamped wherever it runs: %+v", acts)
	}
	// Nothing regular could ever run a macOS job: a person picks the laptop.
	mac := model.Job{ID: "mac", State: model.StateQueued, CreatedAt: now, SnapshotRef: "s", WorkDir: "/w", Needs: model.Needs{Cores: 2, MemMB: 2048, Features: []string{"darwin"}}}
	snap.Queued = []model.Job{mac}
	if acts := Plan(snap); len(acts) != 0 {
		t.Fatalf("a macOS job went to the fallback machine by itself: %+v", acts)
	}
}

// What the fallback machine is never asked to do: a job that uses a GPU, by
// any of the ways to ask for one, however long the others are away.
func TestFallbackNeverTakesGPUJobs(t *testing.T) {
	now := time.Now()
	winPC, laptop := fallbackFleet()
	winPC = away(winPC, now.Add(-time.Hour))
	// One that could: a fallback machine with a card of its own.
	workstation := winHost("workstation", "cuda", "opengl")
	workstation.Fallback = true
	workstation.GPUs = []model.GPU{{Vendor: "nvidia", MemMB: 24576, Caps: []string{"cuda", "opengl"}}}
	workstation.Docker.GPU = true
	gpuMem, image := containerJob("gpu-mem", 2, 2048), containerJob("image", 2, 2048)
	gpuMem.Needs.GPUMemMB = 2048
	image.Container.GPU = true
	metal := model.Job{ID: "metal", State: model.StateQueued, CreatedAt: now, SnapshotRef: "s", WorkDir: "/w", Needs: model.Needs{Cores: 2, MemMB: 2048, Features: []string{"darwin", "metal"}}}
	pinned := containerJob("pinned", 2, 2048, "cuda", "on:workstation")
	pinned.PinMachine = "workstation"
	for _, j := range []model.Job{containerJob("cuda", 2, 2048, "cuda"), containerJob("gpu", 2, 2048, "gpu"), containerJob("opengl", 2, 2048, "opengl"), gpuMem, image, metal, pinned} {
		if ok, why := FallbackFor([]model.Machine{laptop, workstation, winPC}, nil, j, j.Needs, now); ok || !why.GPU {
			t.Errorf("%s: allowed %v, %+v", j.ID, ok, why)
		}
		if acts := Plan(Snapshot{Now: now, Machines: []model.Machine{laptop, workstation, winPC}, Queued: []model.Job{j}}); len(acts) != 0 {
			t.Errorf("%s: %+v", j.ID, acts)
		}
	}
}

// A PC that hasn't found out yet whether containers reach its GPU is the one
// a cuda job waits for. One whose check failed for good never runs it.
func TestAnOpenGPUCheckCountsAsAble(t *testing.T) {
	now := time.Now()
	winPC, laptop := fallbackFleet()
	j := containerJob("cuda", 2, 2048, "cuda")
	for note, able := range map[string]int{"checking": 1, model.ContainerGPUFailed + "no driver": 0} {
		winPC.Readiness = []model.ReadyItem{{What: model.ContainerGPUWhat, Detail: note}}
		if ok, why := FallbackFor([]model.Machine{laptop, winPC}, nil, j, j.Needs, now); ok || len(why.Able) != able {
			t.Errorf("%s: allowed %v, %d able", note, ok, len(why.Able))
		}
	}
}

// A person's own choice stands: a job sent there by name, or from there
// with --here, runs whatever the others do.
func TestAJobSentToTheFallbackMachineRunsThere(t *testing.T) {
	now := time.Now()
	winPC, laptop := fallbackFleet()
	pinned := containerJob("pinned", 2, 2048, "on:laptop")
	pinned.PinMachine = "laptop"
	here := model.Job{ID: "here", State: model.StateQueued, CreatedAt: now, Here: true, WorkDir: "/w", Needs: model.Needs{Cores: 2, MemMB: 2048, Features: []string{"metal", "on:laptop"}}}
	for _, j := range []model.Job{pinned, here} {
		if acts := Plan(Snapshot{Now: now, Machines: []model.Machine{laptop, winPC}, Queued: []model.Job{j}}); len(acts) != 1 || acts[0].Kind != ActionStart || acts[0].Machine != "laptop" || acts[0].Reason != "" {
			t.Errorf("%s: %+v", j.ID, acts)
		}
	}
}

// The regular machine back: the next job is its again.
func TestWorkGoesBackToTheRegularMachine(t *testing.T) {
	now := time.Now()
	winPC, laptop := fallbackFleet()
	job := containerJob("j", 2, 2048)
	if acts := Plan(Snapshot{Now: now, Machines: []model.Machine{laptop, winPC}, Queued: []model.Job{job}}); len(acts) != 1 || acts[0].Machine != "win-pc" {
		t.Fatalf("%+v", acts)
	}
}

// Overflow takes work before the fallback machine does.
func TestOverflowComesBeforeFallback(t *testing.T) {
	now := time.Now()
	winPC, laptop := fallbackFleet()
	burst := winHost("burst")
	burst.CommandPower, burst.AutoSleep = true, true
	machines := []model.Machine{laptop, away(winPC, now.Add(-time.Hour)), burst}
	if acts := Plan(Snapshot{Now: now, Machines: machines, Queued: []model.Job{containerJob("j", 2, 2048)}}); len(acts) != 1 || acts[0].Machine != "burst" {
		t.Fatalf("%+v", acts)
	}
	// Nor before Takt tried to start it.
	burst.Online, burst.AsleepSince = false, now
	machines[2] = burst
	if acts := Plan(Snapshot{Now: now, Machines: machines, Queued: []model.Job{containerJob("j", 2, 2048)}}); len(acts) != 1 || acts[0].Kind != ActionWait || acts[0].Machine != "burst" {
		t.Fatalf("%+v", acts)
	}
}

// An asleep fallback machine stays asleep, whoever is away.
func TestAFallbackMachineIsNoMachineToWake(t *testing.T) {
	now := time.Now()
	winPC, laptop := fallbackFleet()
	laptop.Online, laptop.AsleepSince, laptop.AutoSleep = false, now, true
	laptop.Power = &power.Info{Wakeable: true, CanSuspend: true}
	if WakeableForWork(laptop) || WakesForWork(laptop) {
		t.Error("Takt would wake it for work")
	}
	if acts := Plan(Snapshot{Now: now, Machines: []model.Machine{laptop, away(winPC, now.Add(-time.Hour))}, Queued: []model.Job{containerJob("j", 2, 2048)}}); len(acts) != 0 {
		t.Fatalf("%+v", acts)
	}
}

// A job bigger than every machine runs with less, where a machine is awake
// for it. No sleeping one is woken then, and else only the biggest.
func TestAJobBiggerThanEveryMachineWakesOnlyTheBiggest(t *testing.T) {
	now := time.Now()
	server := func(name string, memMB int, asleep bool) model.Machine {
		m := model.Machine{Name: name, OS: "linux", Online: true, Cores: 8, MemTotalMB: memMB, MemAvailMB: memMB, Features: []string{"linux"},
			AutoSleep: true, Power: &power.Info{Wakeable: true, CanSuspend: true}}
		if asleep {
			m.Online, m.AsleepSince = false, now.Add(-time.Hour)
		}
		return m
	}
	off := func(m model.Machine) model.Machine { m.WakeFailures = model.MaxWakeTries; return m }
	fallback := server("laptop", 24576, false)
	fallback.Fallback = true
	const huge = 80 << 10
	for name, c := range map[string]struct {
		machines []model.Machine
		memMB    int
		wakes    string
	}{
		"a bigger one is awake":          {[]model.Machine{server("big", 65536, false), server("nas", 4096, true)}, huge, ""},
		"a smaller one is awake":         {[]model.Machine{server("nas", 4096, false), server("big", 65536, true)}, huge, ""},
		"all asleep":                     {[]model.Machine{server("nas", 4096, true), server("big", 65536, true), server("mid", 32768, true)}, huge, "big"},
		"two alike":                      {[]model.Machine{server("two", 65536, true), server("one", 65536, true)}, huge, "one"},
		"the biggest won't wake":         {[]model.Machine{server("nas", 4096, true), off(server("big", 65536, true))}, huge, "nas"},
		"only a fallback one awake":      {[]model.Machine{fallback, server("nas", 4096, true)}, huge, "nas"},
		"too small a one is awake":       {[]model.Machine{server("tiny", 512, false), server("nas", 4096, true)}, huge, "nas"},
		"it fits, though one is awake":   {[]model.Machine{server("nas", 4096, false), server("big", 65536, true)}, 32 << 10, "big"},
		"it fits both that are asleep":   {[]model.Machine{server("nas", 4096, true), server("big", 65536, true)}, 2048, "nas big"},
		"it fits only one that's asleep": {[]model.Machine{server("nas", 4096, true), server("big", 65536, true)}, 32 << 10, "big"},
	} {
		t.Run(name, func(t *testing.T) {
			j := model.Job{ID: "j", State: model.StateQueued, CreatedAt: now, SnapshotRef: "s", WorkDir: "/w", Needs: model.Needs{Cores: 2, MemMB: c.memMB}}
			var woken []string
			for _, m := range c.machines {
				if WakesForWork(m) && FitsOnceAwake(c.machines, awakeAs(m), j, j.Needs, now) {
					woken = append(woken, m.Name)
				}
			}
			if got := strings.Join(woken, " "); got != c.wakes {
				t.Fatalf("woke %q, want %q", got, c.wakes)
			}
		})
	}
}

// A job too big for every regular machine is refused, though the fallback
// one has the size: taken, it would wait until the others are away.
func TestAJobOnlyTheFallbackMachineIsBigEnoughForIsRefused(t *testing.T) {
	nas := model.Machine{Name: "nas", OS: "linux", Online: true, Cores: 4, MemTotalMB: 8192, MemAvailMB: 8000, Features: []string{"linux", "on:nas"}}
	laptop := model.Machine{Name: "laptop", OS: "linux", Online: true, Fallback: true, Cores: 10, MemTotalMB: 32768, MemAvailMB: 30000, Features: []string{"linux", "on:laptop"}}
	machines := []model.Machine{laptop, nas}
	job := model.Job{SnapshotRef: "s", Needs: model.Needs{Cores: 2, MemMB: 16384}}
	if why := RefuseOversized(machines, job); !strings.HasPrefix(why, "16 GB asked") || !strings.Contains(why, " on nas") {
		t.Fatalf("got %q", why)
	}
	pinned, here := job, job
	pinned.PinMachine, pinned.Needs.Features = "laptop", []string{"on:laptop"}
	here.Here, here.Needs.Features = true, []string{"on:laptop"}
	for name, j := range map[string]model.Job{"--machine": pinned, "--here": here} {
		if why := RefuseOversized(machines, j); why != "" {
			t.Errorf("%s: %q", name, why)
		}
	}
	if why := RefuseOversized([]model.Machine{laptop}, job); why != "" {
		t.Errorf("with no regular machine that could run it: %q", why)
	}
}

// A fallback machine that has a job's data takes it when no regular one has:
// one of them could run it but for that. Never a GPU job.
func TestFallbackRunsAJobOnlyItHasTheDataFor(t *testing.T) {
	now := time.Now()
	id := strings.Repeat("a", 64)
	has := func(m model.Machine) model.Machine {
		m.Data = []model.DataHolding{{ID: id, Side: DataSide(m, containerJob("j", 1, 1))}}
		return m
	}
	winPC, laptop := fallbackFleet()
	winPC.Features, laptop.Features = append(winPC.Features, model.DataFeature), append(laptop.Features, model.DataFeature)
	card := func(name string) model.Machine {
		m := winHost(name, "cuda", model.DataFeature)
		m.GPUs, m.Docker.GPU = []model.GPU{{Vendor: "nvidia", MemMB: 24576, Caps: []string{"cuda"}}}, true
		return m
	}
	server, workstation := card("server"), card("workstation")
	workstation.Fallback = true
	noDocker := model.Machine{Name: "server", OS: "linux", Online: true, Cores: 16, MemTotalMB: 65536, MemAvailMB: 60000, Features: []string{"linux", "git", model.DataFeature}}
	j, gpu := containerJob("j", 2, 2048), containerJob("j", 2, 2048, "cuda")
	j.Data = []model.DataSet{{Path: "data/images", ID: id}}
	gpu.Data = j.Data
	for name, c := range map[string]struct {
		j        model.Job
		machines []model.Machine
		on, note string
	}{
		"only the laptop has it":        {j, []model.Machine{winPC, has(laptop)}, "laptop", "on the fallback machine laptop: win-pc doesn't have its data"},
		"both have it":                  {j, []model.Machine{has(winPC), has(laptop)}, "win-pc", ""},
		"the PC has it, just gone":      {j, []model.Machine{away(has(winPC), now.Add(-time.Minute)), has(laptop)}, "", ""},
		"neither has it":                {j, []model.Machine{winPC, laptop}, "", ""},
		"no regular one could run it":   {j, []model.Machine{noDocker, has(laptop)}, "", ""},
		"a GPU job":                     {gpu, []model.Machine{server, has(workstation)}, "", ""},
		"a GPU job, the server is away": {gpu, []model.Machine{away(server, now.Add(-time.Hour)), has(workstation)}, "", ""},
		"a GPU job, both have it":       {gpu, []model.Machine{has(server), has(workstation)}, "server", ""},
	} {
		on, note := "", ""
		for _, a := range Plan(Snapshot{Now: now, Machines: c.machines, Queued: []model.Job{c.j}}) {
			if a.Kind == ActionStart {
				on, note = a.Machine, a.Reason
			}
		}
		if on != c.on || c.note != "" && note != c.note {
			t.Errorf("%s: runs on %q (%s), want %q (%s)", name, on, note, c.on, c.note)
		}
	}
}

// "23 Dec 14:03" read as this week for a machine that was away for a year.
func TestSinceClockNamesTheYearFromAYearOn(t *testing.T) {
	now := time.Date(2026, 12, 23, 14, 3, 0, 0, time.Local)
	for want, at := range map[string]time.Time{
		"14:02":             now.Add(-time.Minute),
		"yesterday 14:03":   now.AddDate(0, 0, -1),
		"21 Dec 14:03":      now.AddDate(0, 0, -2),
		"23 Dec 14:04":      now.AddDate(-1, 0, 0).Add(time.Minute),
		"23 Dec 2025 14:03": now.AddDate(-1, 0, 0),
		"3 Feb 2024 14:03":  time.Date(2024, 2, 3, 14, 3, 0, 0, time.Local),
	} {
		if got := SinceClock(at, now); got != want {
			t.Errorf("%s: got %q, want %q", at, got, want)
		}
	}
}
