package coord

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// pcAndLaptop is win-pc, a Windows machine with a GPU whose Linux VM runs
// container jobs, and laptop, a fallback Mac whose Linux VM is on.
func pcAndLaptop() (winPC, laptop model.Machine) {
	on := true
	winPC = model.Machine{Name: "win-pc", OS: "windows", Arch: "amd64", Online: true, Cores: 16, MemTotalMB: 32768, MemAvailMB: 24000,
		Features: []string{"windows", "windows-native", "amd64", "git", "linux", "docker", "linux-vm", "cuda"}, LinuxVM: &on,
		GPUs:   []model.GPU{{Vendor: "nvidia", MemMB: 11264, Caps: []string{"cuda"}}},
		Docker: &model.DockerEngine{Platform: "linux/amd64", CPUs: 16, MemMB: 16384, GPU: true}}
	laptop = model.Machine{Name: "laptop", OS: "darwin", Arch: "arm64", Online: true, Laptop: true, Fallback: true, Cores: 10,
		MemTotalMB: 24576, MemAvailMB: 16000, LinuxVM: &on, Features: []string{"darwin", "arm64", "docker", "linux-vm", "macos-vm", "macos-native", "metal", "git"},
		GPUs:   []model.GPU{{Vendor: "apple", Shared: true, Caps: []string{"metal"}}},
		Docker: &model.DockerEngine{Platform: "linux/arm64", CPUs: 6, MemMB: 12288}}
	return winPC, laptop
}

func statuses(ms ...model.Machine) []model.MachineStatus {
	out := make([]model.MachineStatus, len(ms))
	for i, m := range ms {
		out[i].Machine = m
	}
	return out
}

func TestFallbackWaitReasons(t *testing.T) {
	now := time.Date(2026, 12, 23, 14, 3, 0, 0, time.Local)
	left := now.Add(-time.Minute)
	container := model.Job{ID: "j", SnapshotRef: "s", Container: &model.Container{Source: "Dockerfile"}, Needs: model.Needs{Cores: 2, MemMB: 2048}}
	cuda := container
	cuda.Needs.Features = []string{"cuda"}
	pinned := container
	pinned.PinMachine, pinned.Needs.Features = "laptop", []string{"on:laptop"}
	off := false
	gone := func(d time.Duration) func(pc, laptop *model.Machine) {
		return func(pc, _ *model.Machine) { pc.Online, pc.OfflineSince = false, now.Add(-d) }
	}
	linuxPC := func(change func(pc, laptop *model.Machine)) func(pc, laptop *model.Machine) {
		return func(pc, l *model.Machine) {
			pc.OS, pc.LinuxVM, pc.Features = "linux", nil, []string{"linux", "amd64", "git", "docker", "cuda"}
			change(pc, l)
		}
	}
	for name, c := range map[string]struct {
		job        model.Job
		change     func(pc, laptop *model.Machine)
		why, short string
		person     bool
	}{
		"in the grace period": {job: container, change: gone(time.Minute),
			why:   "waits for win-pc, offline since 14:02; laptop, the fallback machine, takes it at 14:04 unless win-pc is back",
			short: "Waits for win-pc; laptop takes it at 14:04"},
		"a GPU job": {job: cuda, change: linuxPC(gone(time.Minute)), person: true,
			why:   "needs cuda: waits for win-pc, offline since 14:02; the fallback machine laptop runs no GPU jobs",
			short: "Waits for win-pc to come back online"},
		"a GPU job, the machine shut down": {job: cuda, person: true,
			change: linuxPC(func(pc, _ *model.Machine) { pc.Online, pc.ShutDownAt = false, left }),
			why:    "needs cuda: waits for win-pc, off since 14:02; the fallback machine laptop runs no GPU jobs",
			short:  "Waits for win-pc to be turned on"},
		"the Mac's Linux VM is off": {job: container, person: true,
			change: func(pc, l *model.Machine) {
				pc.Online, pc.OfflineSince = false, left
				l.LinuxVM, l.Docker, l.Features = &off, nil, []string{"darwin", "arm64", "git"}
			},
			why:   "win-pc is offline since 14:02, and laptop can't take it: it runs container jobs in its Linux VM, which is off (takt machine set laptop --linux-vm on)",
			short: "Waits for win-pc; laptop can't take it"},
		"the laptop is asleep too": {job: container, person: true,
			change: func(pc, l *model.Machine) {
				pc.Online, pc.ShutDownAt = false, left
				l.Online, l.AsleepSince = false, left
			},
			why:   "win-pc is off since 14:02, and laptop can't take it: asleep since 14:02; Takt doesn't wake a fallback machine",
			short: "Waits for win-pc; laptop can't take it"},
		"sent to the sleeping laptop": {job: pinned, person: true,
			change: func(_, l *model.Machine) { l.Online, l.AsleepSince = false, left },
			why:    "waits for laptop: asleep since 14:02; Takt doesn't wake a fallback machine",
			short:  "Waits for laptop to wake"},
	} {
		pc, laptop := pcAndLaptop()
		c.change(&pc, &laptop)
		w := waitWordsFor(c.job, statuses(pc, laptop), nil, "", nil, false, now)
		if w.why != c.why || w.short != c.short || w.person != c.person {
			t.Errorf("%s:\n got %q, %q, person %v\nwant %q, %q, person %v", name, w.why, w.short, w.person, c.why, c.short, c.person)
		}
	}

	// While win-pc is there, full or stopped, nothing says laptop.
	for name, change := range map[string]func(pc *model.Machine){
		"full":     func(*model.Machine) {},
		"jobs off": func(pc *model.Machine) { pc.PausedSince = left },
		"draining": func(pc *model.Machine) { pc.DrainingSince = left },
	} {
		pc, laptop := pcAndLaptop()
		change(&pc)
		full := map[string]sched.Usage{"win-pc": {Cores: 32, MemMB: 16384, VMMemMB: 16384, Jobs: 4}}
		want := waitWordsFor(container, statuses(pc), full, "", nil, false, now)
		if w := waitWordsFor(container, statuses(pc, laptop), full, "", nil, false, now); w.why != want.why || w.short != want.short || w.person != want.person || w.why == "" {
			t.Errorf("%s: %+v, without the laptop %+v", name, w, want)
		}
	}
	// Once the laptop may take it, it waits for room there.
	pc, laptop := pcAndLaptop()
	pc.Online, pc.OfflineSince = false, now.Add(-time.Hour)
	full := map[string]sched.Usage{"laptop": {VMMemMB: 12288, Jobs: 2}}
	if w := waitWordsFor(container, statuses(pc, laptop), full, "", nil, false, now); !strings.HasPrefix(w.why, "waits for laptop: ") || w.person {
		t.Errorf("a full laptop: %+v", w)
	}
	// So too for a machine that nobody can wake.
	pc.OfflineSince, pc.AsleepSince, pc.Power, pc.NoWake = time.Time{}, left, ready(), "nobody is there"
	if w := waitWordsFor(container, statuses(pc, laptop), full, "", nil, false, now); !strings.HasPrefix(w.why, "waits for laptop: ") || w.person {
		t.Errorf("a full laptop, and nobody to wake win-pc: %+v", w)
	}
}

// A job only a fallback machine could ever run is refused when it is sent,
// rather than left to wait for a machine that never comes.
func TestSubmitRefusesFallbackOnlyWork(t *testing.T) {
	c := submitCoordinator(t)
	pc, laptop := pcAndLaptop()
	pc.Online, pc.OfflineSince = false, time.Now().Add(-time.Hour)
	for _, m := range []model.Machine{pc, laptop} {
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.store.SetFallback("laptop", true); err != nil {
		t.Fatal(err)
	}
	job := func(j model.Job) model.Job {
		j.Command, j.SnapshotRef, j.RepoID, j.Detached, j.NoCache = "true", "refs/takt/s", "webapp-1", true, true
		return j
	}
	box := &model.Container{Source: "Dockerfile"}
	for name, tc := range map[string]struct {
		job  model.Job
		want string
	}{
		"a macOS job":              {model.Job{Isolation: "native", Needs: model.Needs{Features: []string{"darwin"}}}, "only laptop can run this, and it is a fallback machine: use --machine laptop, or --here for this checkout"},
		"a macOS job sent there":   {model.Job{Isolation: "native", PinMachine: "laptop", Needs: model.Needs{Features: []string{"darwin"}}}, ""},
		"a Metal job":              {model.Job{Isolation: "native", Needs: model.Needs{Features: []string{"macos-native", "metal"}}}, "only laptop can run this, and it is a fallback machine, which runs no GPU jobs: use --here for this checkout"},
		"a GPU job sent there":     {model.Job{PinMachine: "laptop", Container: box, Needs: model.Needs{GPUMemMB: 2048}}, "laptop is a fallback machine, which runs no GPU jobs: leave --machine out"},
		"a container job":          {model.Job{Container: box}, ""},
		"a job for CUDA":           {model.Job{Isolation: "native", Needs: model.Needs{Features: []string{"windows-native", "cuda"}}}, ""},
		"a job too big for win-pc": {model.Job{Container: box, Needs: model.Needs{MemMB: 20480}}, "the most one job gets is 16 GB on win-pc"},
	} {
		got := ""
		if _, err := c.Submit(job(tc.job)); err != nil {
			got = err.Error()
		}
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// A run lost on a regular machine isn't queued again for the sake of a
// fallback machine that may not take it, and an out-of-memory retry isn't
// sized by one.
func TestNoRetryOnAnIdleFallback(t *testing.T) {
	c := submitCoordinator(t)
	pc, laptop := pcAndLaptop()
	pc.Docker.MemMB, laptop.Docker.MemMB = 8192, 20480
	for _, m := range []model.Machine{pc, laptop} {
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.store.SetFallback("laptop", true); err != nil {
		t.Fatal(err)
	}
	run := func(id string) model.Job {
		j := model.Job{ID: id, State: model.StateRunning, Machine: "win-pc", SnapshotRef: "s", Container: &model.Container{Source: "Dockerfile"},
			Needs: model.Needs{Cores: 2, MemMB: 6144}, CreatedAt: time.Now(), StartedAt: time.Now(), LogPath: t.TempDir() + "/job.log"}
		if err := c.store.SaveJob(j); err != nil {
			t.Fatal(err)
		}
		return j
	}
	c.handleInfraFailure(run("lost"), pc, "a known crash", 0)
	if j, _, _ := c.store.GetJob("lost"); j.State != model.StateLost {
		t.Errorf("the lost run is %s: %s", j.State, j.Reason)
	}
	ms, _ := c.store.ListMachines()
	if mb := c.largestPlaceable(ms, run("oom"), 12288, 6144, time.Now()); mb != 8192 {
		t.Errorf("an out-of-memory retry asks for %d MB, win-pc has 8192", mb)
	}
}
