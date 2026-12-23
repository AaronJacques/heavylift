package sched

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// windowsWithWSL is a Windows machine with its Linux VM on and ready: WSL 2
// gives it 12 cores and 16 GB of the machine's 24 and 32 GB.
func windowsWithWSL(name string) model.Machine {
	on := true
	m := nativeWindows(name)
	m.LinuxVM = &on
	m.Features = append(m.Features, "linux-vm", "linux", "docker")
	m.Docker = &model.DockerEngine{Platform: "linux/amd64", CPUs: 12, MemMB: 16384, Compose: true}
	return m
}

func containerJob(id string, cores, memMB int, features ...string) model.Job {
	return model.Job{ID: id, State: model.StateQueued, CreatedAt: time.Now(), SnapshotRef: "refs/takt/snap-1", WorkDir: "/w",
		Container: &model.Container{Image: "debian"}, Needs: model.Needs{Cores: cores, MemMB: memMB, Features: features}}
}

// A container job lands on a Windows machine whose Linux VM is ready, runs
// in that VM, and is reserved against both the machine and the VM.
func TestContainerJobsRunInAWindowsMachinesLinuxVM(t *testing.T) {
	now := time.Now()
	win := windowsWithWSL("laptop-windows")
	job := containerJob("c", 4, 4096)
	if !MachineFitsStatic(win, job, job.Needs, now) || !MachineFitsNow(win, Usage{}, job, job.Needs, now) {
		t.Fatalf("refused: %s", explainRefusal(win, Usage{}, job, job.Needs, now))
	}
	if !InDockerVM(win, job) || VMKind(win, job) != VMLinux {
		t.Fatalf("not in the Linux VM: %q", VMKind(win, job))
	}
	acts := Plan(Snapshot{Now: now, Machines: []model.Machine{win}, Queued: []model.Job{job}})
	if len(acts) != 1 || acts[0].Kind != ActionStart || acts[0].Machine != "laptop-windows" {
		t.Fatalf("%+v", acts)
	}
	// It asks for Linux: the VM is Linux.
	linuxJob := containerJob("l", 2, 2048, "linux")
	if !MachineFitsStatic(win, linuxJob, linuxJob.Needs, now) {
		t.Fatalf("refused a container job asking for linux: %s", explainRefusal(win, Usage{}, linuxJob, linuxJob.Needs, now))
	}
	// The VM's memory holds: 14 GB of its 16 reserved, a 4 GB job waits.
	if MachineFitsNow(win, Usage{Jobs: 1, Cores: 2, MemMB: 14336, VMMemMB: 14336}, job, job.Needs, now) {
		t.Fatal("placed past the VM's memory")
	}
	why := explainRefusal(win, Usage{Jobs: 1, Cores: 2, MemMB: 14336, VMMemMB: 14336}, job, job.Needs, now)
	if !strings.Contains(why, "Linux VM has 2 GB of 16 GB memory free") {
		t.Fatalf("%q", why)
	}
	// Bigger than the VM ever is: never there, and it says the VM's size.
	big := containerJob("b", 4, 20480)
	if MachineFitsStatic(win, big, big.Needs, now) {
		t.Fatal("placed a job bigger than the VM")
	}
	if why := explainRefusal(win, Usage{}, big, big.Needs, now); !strings.Contains(why, "Linux VM has 16 GB memory") {
		t.Fatalf("%q", why)
	}
	if lim, _, _, ok := MemLimit([]model.Machine{win}, big); !ok || lim != 16384 {
		t.Fatalf("MemLimit %d %v", lim, ok)
	}
}

// Without its Linux VM a Windows machine takes no container jobs, and says
// why; nor without Git for Windows, which receives the job's code.
func TestAWindowsMachineWithoutItsLinuxVMTakesNoContainerJobs(t *testing.T) {
	now := time.Now()
	job := containerJob("c", 2, 2048)
	win := nativeWindows("laptop-windows")
	if MachineFitsStatic(win, job, job.Needs, now) || RunsKind(win, job, job.Needs) {
		t.Fatal("a container job placed on a Windows machine without its Linux VM")
	}
	if why := explainRefusal(win, Usage{}, job, job.Needs, now); !strings.Contains(why, "only in its Linux VM (WSL 2), which can't run yet: its worker is too old") {
		t.Fatalf("%q", why)
	}
	// Its worker says what it lacks: the wait says what to do, as takt
	// doctor does (seen: a first container job waited 7 minutes on "off
	// or not ready", with no next step).
	noWSL := nativeWindows("takt-win")
	on := true
	noWSL.LinuxVM = &on
	noWSL.LinuxVMHost = &model.HostCheck{Missing: "WSL isn't installed", Fix: "wsl --install --no-distribution (in PowerShell or cmd as administrator, once; it also turns the Virtual Machine Platform on), then restart Windows"}
	if why := explainRefusal(noWSL, Usage{}, job, job.Needs, now); !strings.Contains(why, "which can't run yet: WSL isn't installed; wsl --install --no-distribution (in PowerShell or cmd as administrator") || strings.Contains(why, "--linux-vm on") {
		t.Fatalf("%q", why)
	}
	off := false
	noWSL.LinuxVM = &off
	if why := explainRefusal(noWSL, Usage{}, job, job.Needs, now); !strings.HasSuffix(why, "then restart Windows, then takt machine set takt-win --linux-vm on") {
		t.Fatalf("%q", why)
	}
	noWSL.LinuxVMHost = &model.HostCheck{}
	if why := explainRefusal(noWSL, Usage{}, job, job.Needs, now); !strings.Contains(why, "which is off (takt machine set takt-win --linux-vm on)") {
		t.Fatalf("%q", why)
	}
	noWSL.LinuxVM = &on
	if why := explainRefusal(noWSL, Usage{}, job, job.Needs, now); !strings.Contains(why, "which is getting ready") {
		t.Fatalf("%q", why)
	}
	// Its worker sets the distro up before it offers linux, and says so;
	// a setup that failed says why, instead of a job lost with it.
	noWSL.Readiness = []model.ReadyItem{{What: "Linux VM", Detail: "setting up WSL 2 distro takt-linux (once, a few minutes)", Blocking: true}}
	if why := explainRefusal(noWSL, Usage{}, job, job.Needs, now); !strings.Contains(why, "which is getting ready (setting up WSL 2 distro takt-linux (once, a few minutes))") {
		t.Fatalf("%q", why)
	}
	noWSL.Readiness = []model.ReadyItem{{What: "Linux VM", Detail: model.SetupFailed + "installing takt 0.1.0 in the distro: no space; Takt tries again in 9 min, or when takt doctor runs", Blocking: true}}
	if why := explainRefusal(noWSL, Usage{}, job, job.Needs, now); !strings.Contains(why, "(WSL 2), which couldn't set itself up: installing takt 0.1.0 in the distro: no space; Takt tries again in 9 min") {
		t.Fatalf("%q", why)
	}
	noWSL.Readiness = nil
	noGit := windowsWithWSL("laptop-windows")
	noGit.Features = []string{"windows", "amd64", "powershell", "linux-vm", "linux", "docker"}
	if MachineFitsStatic(noGit, job, job.Needs, now) {
		t.Fatal("placed without Git for Windows")
	}
	if why := explainRefusal(noGit, Usage{}, job, job.Needs, now); !strings.Contains(why, "needs Git for Windows to receive jobs' code") {
		t.Fatalf("%q", why)
	}
	// Its Linux is the VM's: a job that isn't a container never gets it,
	// --here included, and Windows jobs still run natively.
	vmd := windowsWithWSL("laptop-windows")
	here := model.Job{ID: "h", Here: true, Needs: model.Needs{Cores: 1, MemMB: 512, Features: []string{"linux"}}}
	if MachineFitsStatic(vmd, here, here.Needs, now) || RunsKind(vmd, here, here.Needs) {
		t.Fatal("a --here job asking for linux ran on Windows itself")
	}
	// Its GPUs are Windows': a container job that wants one goes elsewhere.
	gpu := windowsWithWSL("laptop-windows")
	gpu.Features = append(gpu.Features, "cuda", "nvenc")
	cuda := containerJob("g", 2, 2048, "cuda")
	devGPU := containerJob("d", 2, 2048)
	devGPU.Container.GPU = true
	for _, j := range []model.Job{cuda, devGPU} {
		if MachineFitsStatic(gpu, j, j.Needs, now) || RunsKind(gpu, j, j.Needs) {
			t.Fatalf("%s: a GPU container job placed in WSL", j.ID)
		}
		if why := explainRefusal(gpu, Usage{}, j, j.Needs, now); !strings.Contains(why, "gives containers no GPU") {
			t.Fatalf("%s: %q", j.ID, why)
		}
	}
	winJob := model.Job{ID: "w", SnapshotRef: "x", WorkDir: "/w", Needs: model.Needs{Cores: 2, MemMB: 2048, Features: []string{"windows"}}}
	if !MachineFitsStatic(vmd, winJob, winJob.Needs, now) || InDockerVM(vmd, winJob) {
		t.Fatal("the Linux VM changed how Windows jobs run")
	}
}

// Interactive mode holds for container jobs on a Windows laptop: the cores
// and memory kept for the person count, whatever the VM's size.
func TestInteractiveModeHoldsForAWindowsLaptopsLinuxVM(t *testing.T) {
	now := time.Now()
	win := windowsWithWSL("laptop-windows")
	win.Laptop = true // Interactive unless turned off
	win.Cores = 8
	job := containerJob("c", 4, 2048)
	if !MachineFitsNow(win, Usage{}, job, job.Needs, now) {
		t.Fatalf("%s", explainRefusal(win, Usage{}, job, job.Needs, now))
	}
	if MachineFitsNow(win, Usage{Jobs: 1, Cores: 5}, job, job.Needs, now) {
		t.Fatal("booked the cores Interactive mode keeps")
	}
	if why := explainRefusal(win, Usage{Jobs: 1, Cores: 5}, job, job.Needs, now); !strings.Contains(why, "kept for interactive use") {
		t.Fatalf("%q", why)
	}
}

// windowsWithGPU is windowsWithWSL with an NVIDIA card, which its worker
// advertises for Windows jobs; caps are what containers proved to use.
func windowsWithGPU(name string, caps ...string) model.Machine {
	m := windowsWithWSL(name)
	native := []string{"cuda", "nvenc", "vulkan", "opengl"}
	m.Features = append(m.Features, native...)
	m.GPUs = []model.GPU{{Vendor: "nvidia", Driver: "nvidia", Model: "NVIDIA GeForce RTX 4070", MemMB: 12288, Caps: native}}
	m.Docker.GPUCaps = caps
	return m
}

func devcontainerGPUJob(id string) model.Job {
	j := containerJob(id, 2, 2048)
	j.Container.GPU = true
	return j
}

// Once a container computed with CUDA in its Linux VM, a Windows machine
// takes container jobs that ask for cuda, a devcontainer's GPU included.
func TestAGPUContainerJobRunsInAWindowsLinuxVMThatProvedCuda(t *testing.T) {
	now := time.Now()
	for _, j := range []model.Job{containerJob("cuda", 2, 2048, "cuda"), containerJob("alias", 2, 2048, "gpu"), devcontainerGPUJob("dev")} {
		proved := windowsWithGPU("win-pc", "cuda")
		if !MachineFitsStatic(proved, j, j.Needs, now) || !RunsKind(proved, j, j.Needs) {
			t.Errorf("%s refused: %s", j.ID, explainRefusal(proved, Usage{}, j, j.Needs, now))
		}
		acts := Plan(Snapshot{Now: now, Machines: []model.Machine{proved}, Queued: []model.Job{j}})
		if len(acts) != 1 || acts[0].Kind != ActionStart || acts[0].Machine != "win-pc" {
			t.Errorf("%s: %+v", j.ID, acts)
		}
		unproved := windowsWithGPU("win-pc")
		if MachineFitsStatic(unproved, j, j.Needs, now) || RunsKind(unproved, j, j.Needs) {
			t.Errorf("%s placed where no container reached the GPU", j.ID)
		}
		// The proof is about a card that is there: without it, no job.
		gone := windowsWithWSL("win-pc")
		gone.Docker.GPUCaps = []string{"cuda"}
		if MachineFitsStatic(gone, j, j.Needs, now) || RunsKind(gone, j, j.Needs) {
			t.Errorf("%s placed on a machine whose card is gone", j.ID)
		}
	}
}

// Why a Windows machine's Linux VM can't give a container job the GPU it
// asks for, and whether waiting helps.
func TestWSLGPURefusalNamesTheReason(t *testing.T) {
	now := time.Now()
	note := func(detail string) []model.ReadyItem {
		return []model.ReadyItem{{What: model.ContainerGPUWhat, Detail: detail}}
	}
	for _, tc := range []struct {
		name, feature string
		readiness     []model.ReadyItem
		want          string
		busy          bool
	}{
		{"not cuda", "nvenc", nil, "its Linux VM (WSL 2) gives containers only cuda; its nvenc serves Windows jobs (--feature windows)", false},
		{"checking", "cuda", note("checking that a container computes with CUDA"), "its Linux VM (WSL 2) gives containers no GPU yet: checking that a container computes with CUDA", true},
		{"failed", "cuda", note(model.ContainerGPUFailed + "Windows blocks the GPU in WSL"), "its Linux VM (WSL 2) gives containers no GPU: Windows blocks the GPU in WSL", false},
		{"older worker", "cuda", nil, "its Linux VM (WSL 2) gives containers no GPU: its worker is older than the coordinator and can't check it; it takes the job once it updates", false},
	} {
		m := windowsWithGPU("win-pc")
		m.Readiness = tc.readiness
		j := containerJob("j", 2, 2048, tc.feature)
		if got := Refuse(m, Usage{}, j, j.Needs, now); got.State != tc.want || got.Busy != tc.busy {
			t.Errorf("%s: %q (busy %v), want %q (busy %v)", tc.name, got.State, got.Busy, tc.want, tc.busy)
		}
	}
	dev := devcontainerGPUJob("dev")
	if got := Refuse(windowsWithGPU("win-pc"), Usage{}, dev, dev.Needs, now); !strings.Contains(got.State, "older than the coordinator") {
		t.Errorf("a devcontainer's GPU: %q", got.State)
	}
}

// Containers in WSL get CUDA only: the video encoder, Vulkan and OpenGL
// that Windows jobs use there don't count for them, cuda beside or not.
func TestWSLGivesContainersOnlyCuda(t *testing.T) {
	now := time.Now()
	m := windowsWithGPU("win-pc", "cuda")
	for _, f := range []string{"nvenc", "vulkan", "opengl"} {
		for _, features := range [][]string{{f}, {"cuda", f}} {
			j := containerJob("j", 2, 2048, features...)
			if MachineFitsStatic(m, j, j.Needs, now) || RunsKind(m, j, j.Needs) {
				t.Errorf("%v placed in WSL", features)
			}
			if why := explainRefusal(m, Usage{}, j, j.Needs, now); !strings.Contains(why, "its "+f+" serves Windows jobs (--feature windows)") {
				t.Errorf("%v: %q", features, why)
			}
		}
	}
	// A devcontainer's GPU with nvenc named: nvenc is what it lacks.
	dev := devcontainerGPUJob("dev")
	dev.Needs.Features = []string{"nvenc"}
	if why := explainRefusal(m, Usage{}, dev, dev.Needs, now); !strings.Contains(why, "gives containers only cuda") {
		t.Errorf("%q", why)
	}
}

// Windows jobs use the card natively, whatever containers can do.
func TestNativeGPUJobsIgnoreContainerCaps(t *testing.T) {
	now := time.Now()
	for _, features := range [][]string{{"windows", "cuda"}, {"windows", "nvenc"}, {"windows", "vulkan"}} {
		j := model.Job{ID: "w", SnapshotRef: "x", WorkDir: "/w", Needs: model.Needs{Cores: 2, MemMB: 2048, Features: features}}
		for _, m := range []model.Machine{windowsWithGPU("win-pc"), windowsWithGPU("win-pc", "cuda")} {
			if !MachineFitsStatic(m, j, j.Needs, now) || !RunsKind(m, j, j.Needs) {
				t.Errorf("%v: %s", features, explainRefusal(m, Usage{}, j, j.Needs, now))
			}
		}
	}
}

// windowsGPUCard is a Windows machine with an 11 GB card, usedMB of it in
// use, whose worker measures it but can't say what each job holds there.
func windowsGPUCard(usedMB int) model.Machine {
	m := windowsWithGPU("win-pc", "cuda")
	m.GPUs[0].MemMB, m.GPUs[0].MemUsedMB = 11264, usedMB
	m.GPUMemMeasured = true
	return m
}

func windowsGPUJob(id string, gpuMB int) model.Job {
	return model.Job{ID: id, State: model.StateQueued, CreatedAt: time.Now(), SnapshotRef: "refs/takt/snap-1", WorkDir: "/w",
		Needs: model.Needs{Cores: 2, MemMB: 2048, GPUMemMB: gpuMB, Features: []string{"windows", "cuda"}}}
}

// Windows jobs and containers in its Linux VM share the one card: either
// waits for what the other really holds, and starts when it is free.
func TestNativeAndContainerJobsShareAWindowsCard(t *testing.T) {
	now := time.Now()
	container := func(id string, gpuMB int) model.Job {
		j := containerJob(id, 2, 2048, "cuda")
		j.Needs.GPUMemMB = gpuMB
		return j
	}
	for _, c := range []struct {
		name          string
		holds, queued model.Job
	}{
		{"a container behind a Windows job", windowsGPUJob("holds", 8000), container("next", 4000)},
		{"a Windows job behind a container", container("holds", 8000), windowsGPUJob("next", 4000)},
	} {
		c.holds.State, c.holds.Machine, c.holds.StartedAt = model.StateRunning, "win-pc", now.Add(-time.Hour)
		full := windowsGPUCard(8900)
		snap := Snapshot{Now: now, Machines: []model.Machine{full}, Running: []model.Job{c.holds}, Queued: []model.Job{c.queued}}
		if startedIn(snap)["next"] {
			t.Errorf("%s: started on a card with too little free", c.name)
		}
		u := UsageOf(snap.Machines, snap.Running, nil, now)["win-pc"]
		r := Refuse(full, u, c.queued, EffectiveNeeds(c.queued, nil), now)
		if !r.Busy || !strings.Contains(r.State, "GPU memory free") || !strings.Contains(r.Need, "3.9 GB") {
			t.Errorf("%s: refusal %q (busy %v)", c.name, r.String(), r.Busy)
		}
		if !startedIn(Snapshot{Now: now, Machines: []model.Machine{windowsGPUCard(900)}, Queued: []model.Job{c.queued}})["next"] {
			t.Errorf("%s: did not start once the card was free", c.name)
		}
	}
}

// Without a reading of its own a job that just started counts for its whole
// forecast besides what the card has in use: never too little.
func TestAYoungJobWithoutItsOwnReadingCountsItsForecast(t *testing.T) {
	now := time.Now()
	young := windowsGPUJob("young", 6000)
	young.State, young.Machine, young.StartedAt = model.StateRunning, "win-pc", now.Add(-time.Minute)
	next := windowsGPUJob("next", 5000)
	for _, used := range []int{900, 3900, 6900} { // before, while and after it takes its 6 GB
		snap := Snapshot{Now: now, Machines: []model.Machine{windowsGPUCard(used)}, Running: []model.Job{young}, Queued: []model.Job{next}}
		if u := UsageOf(snap.Machines, snap.Running, nil, now)["win-pc"]; u.GPUCushionMB != 6000 {
			t.Errorf("%d MB in use: %d MB kept for the young job, want its 6000", used, u.GPUCushionMB)
		}
		if startedIn(snap)["next"] {
			t.Errorf("%d MB in use: started a job in the memory a young one is still to take", used)
		}
	}
}

// The desktop always holds some of a Windows machine's card. A job that
// would fill the card starts beside it when nothing of Takt's runs there:
// by its past runs, by --gpu-mem, or by the guess for a first run.
func TestAJobAloneOnAWindowsCardStartsBesideTheDesktop(t *testing.T) {
	now := time.Now()
	hist := map[string]model.HistoryStats{"k": {Kind: "train", P50GPUMemMB: 9900}}
	for _, c := range []struct {
		name                     string
		cardMB, desktopMB, askMB int
		kind                     string
	}{
		{"its past runs filled the card", 11264, 900, 0, "train"},
		{"--gpu-mem", 11264, 900, 10000, ""},
		{"a first run on a 4 GB card", 4096, 600, 0, ""},
		{"a first run on a 6 GB card", 6144, 2000, 0, ""},
	} {
		m := windowsGPUCard(c.desktopMB)
		m.GPUs[0].MemMB, m.GPUQuiet = c.cardMB, true
		j := windowsGPUJob("alone", c.askMB)
		j.Kind = c.kind
		snap := Snapshot{Now: now, Machines: []model.Machine{m}, Queued: []model.Job{j}, History: hist}
		if !startedIn(snap)["alone"] {
			t.Errorf("%s: %s", c.name, Refuse(m, Usage{}, j, EffectiveNeeds(j, hist), now).String())
		}
		// Only the desktop's part is left to it: not another job's.
		beside := windowsGPUJob("beside", 1000)
		beside.State, beside.Machine, beside.StartedAt = model.StateRunning, "win-pc", now.Add(-time.Minute)
		snap.Running = []model.Job{beside}
		if startedIn(snap)["alone"] {
			t.Errorf("%s: started beside a job still loading", c.name)
		}
		// Nor is what is in use when it isn't known whose it is.
		m.GPUQuiet = false
		if startedIn(Snapshot{Now: now, Machines: []model.Machine{m}, Queued: []model.Job{j}, History: hist})["alone"] {
			t.Errorf("%s: took what is in use for the desktop's, unknown whose it is", c.name)
		}
	}
}

// A game or someone's own training isn't the desktop: a job that needs the
// card waits for it and says so, and smaller GPU jobs behind it use the
// room that is there.
func TestABigProgramOnAWindowsCardHoldsOnlyTheJobThatDoesntFit(t *testing.T) {
	now := time.Now()
	m := windowsGPUCard(6000)
	m.GPUQuiet = true
	big, small := windowsGPUJob("big", 9000), windowsGPUJob("small", 2000)
	big.CreatedAt, small.CreatedAt = now.Add(-time.Hour), now.Add(-time.Minute)
	snap := Snapshot{Now: now, Machines: []model.Machine{m}, Queued: []model.Job{big, small}}
	if got := startedIn(snap); got["big"] || !got["small"] {
		t.Errorf("started %v: want the small job only", got)
	}
	r := Refuse(m, Usage{}, big, EffectiveNeeds(big, nil), now)
	if !r.Busy || !strings.Contains(r.State, "GPU memory free, other programs hold 5.9 GB") {
		t.Errorf("refusal %q (busy %v)", r.String(), r.Busy)
	}
	// While a job of Takt's is what is in its way, the big one still holds
	// the card, or small ones could keep it waiting for good.
	m.GPUQuiet = false
	snap.Machines = []model.Machine{m}
	if got := startedIn(snap); got["small"] {
		t.Errorf("started %v past a job that waits for Takt's own jobs", got)
	}
}
