package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// fakeWSLGPU is a tree with the files WSL shows a distro for an NVIDIA
// card, but those left out.
func fakeWSLGPU(t *testing.T, without ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, f := range []string{wslGPUDevice, wslGPULib + "/libdxcore.so", wslGPULib + "/libcuda.so.1", wslGPULib + "/nvidia-smi", wslGPUDrivers + "/nv.inf/nvcubins.bin"} {
		if slices.ContainsFunc(without, func(w string) bool { return strings.HasPrefix(f, w) }) {
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// A job in WSL gets the device and Windows' driver files, read-only, and
// nothing that needs the NVIDIA Container Toolkit or more rights.
func TestWSLGPURunArgs(t *testing.T) {
	const base = "--device /dev/dxg -v /usr/lib/wsl/lib:/usr/lib/wsl/lib:ro -v /usr/lib/wsl/drivers:/usr/lib/wsl/drivers:ro"
	if got := strings.Join(wslGPURun(fakeWSLGPU(t), "").Args, " "); got != base+" -v /usr/lib/wsl/lib/nvidia-smi:/usr/bin/nvidia-smi:ro" {
		t.Errorf("args %q", got)
	}
	// Docker makes a folder, as root, for a source that isn't there.
	if got := strings.Join(wslGPURun(fakeWSLGPU(t, wslGPULib+"/nvidia-smi"), "").Args, " "); got != base {
		t.Errorf("without nvidia-smi: %q", got)
	}
}

// WSL's folder comes first in the library path, so a driver an image
// brings doesn't win, and what the job or its image set stays.
func TestWSLGPUKeepsTheLibraryPath(t *testing.T) {
	root := fakeWSLGPU(t)
	for had, want := range map[string]string{
		"":                       "/usr/lib/wsl/lib",
		"/opt/conda/lib":         "/usr/lib/wsl/lib:/opt/conda/lib",
		"/usr/local/cuda/lib:/x": "/usr/lib/wsl/lib:/usr/local/cuda/lib:/x",
	} {
		if got := wslGPURun(root, had).Env["LD_LIBRARY_PATH"]; got != want {
			t.Errorf("%q: %q, want %q", had, got, want)
		}
	}
}

func TestWSLGPUMissingSaysWhat(t *testing.T) {
	for _, tc := range []struct{ without, want string }{
		{"", ""},
		{wslGPUDevice, "/dev/dxg is missing"},
		{wslGPULib + "/libcuda", "brings no CUDA for WSL (libcuda.so.1 is missing)"},
		{wslGPULib + "/libdxcore", "brings no CUDA for WSL (libdxcore.so is missing)"},
		{wslGPUDrivers, "brings no CUDA for WSL (/usr/lib/wsl/drivers is missing)"},
	} {
		var without []string
		if tc.without != "" {
			without = append(without, tc.without)
		}
		got := wslGPUMissing(fakeWSLGPU(t, without...))
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("without %q: %q, want %q", tc.without, got, tc.want)
		}
	}
}

// Each known way the check fails says what to do about it; anything else
// is passed on as the check said it.
func TestWSLGPUWhy(t *testing.T) {
	const driver = "update the NVIDIA driver on Windows"
	noCUDA := "the Windows NVIDIA driver brings no CUDA for WSL"
	for _, tc := range []struct{ out, why, fix string }{
		{wslGPUMissing(fakeWSLGPU(t, wslGPUDevice)), wslGPUMissing(fakeWSLGPU(t, wslGPUDevice)), ""},
		{wslGPUMissing(fakeWSLGPU(t, wslGPULib+"/libcuda")), noCUDA + " (libcuda.so.1 is missing)", driver},
		{"/cuda-samples/sample: error while loading shared libraries: libcuda.so.1: cannot open shared object file: No such file or directory", noCUDA + " (libcuda.so.1 didn't load)", driver},
		{"/cuda-samples/sample: error while loading shared libraries: libdxcore.so: cannot open shared object file", noCUDA + " (libdxcore.so didn't load)", driver},
		{"Failed to initialize NVML: GPU access blocked by the operating system\nFailed to properly shut down NVML: GPU access blocked by the operating system\n[Vector addition of 50000 elements]", "Windows blocks the GPU in WSL", "update Windows, WSL and the NVIDIA driver"},
		{"CUDA error: CUDA driver version is insufficient for CUDA runtime version", "the NVIDIA driver is too old for CUDA 12 (it needs 525 or newer)", driver},
		{wslGPUPullFailed + "dial tcp: lookup nvcr.io: no such host", wslGPUPullFailed + "dial tcp: lookup nvcr.io: no such host", ""},
		{"one\ntwo\nthree: \"odd\"\nfour\n", "two\nthree: \"odd\"\nfour", ""},
		{"", "", ""},
	} {
		if why, fix := wslGPUWhy(tc.out); why != tc.why || fix != tc.fix {
			t.Errorf("%q:\n got %q, %q\nwant %q, %q", tc.out, why, fix, tc.why, tc.fix)
		}
		if why, fix := wslGPUWhy(tc.why); why != tc.why || fix != tc.fix {
			t.Errorf("read again, %q became %q, %q", tc.why, why, fix)
		}
	}
	// A card in use is no failure: the check comes again later.
	for out, full := range map[string]bool{
		"Failed to allocate device vector A (error code out of memory)!": true,
		"CUDA_ERROR_OUT_OF_MEMORY":                                       true,
		"write /var/lib/docker: no space left on device":                 false,
	} {
		if wslGPUFull(out) != full {
			t.Errorf("%q: full %v", out, !full)
		}
	}
}

// A Windows machine checks once whether containers reach its GPU, keeps a
// pass until the driver or WSL changes, and tries a failure again after an
// hour, or at once when something may have changed it.
func TestPlanLinuxVMGPU(t *testing.T) {
	now := time.Date(2026, 12, 4, 21, 0, 0, 0, time.UTC)
	const key = "driver 566.36, WSL 2.6.1.0"
	passed := linuxVMGPU{Caps: []string{"cuda"}, At: now.Add(-1000 * time.Hour), Key: key, Version: "0.0.9"}
	failed := linuxVMGPU{Error: "line one\nline two", Fix: "update Windows", At: now.Add(-10 * time.Minute), Key: key, Version: model.BuildVersion}
	inUse := linuxVMGPU{Full: true, At: now.Add(-10 * time.Minute), Key: key, Version: model.BuildVersion}
	older := failed
	older.Version = "0.0.9"
	const checking, containersCant = "checking", model.ContainerGPUFailed
	for _, tc := range []struct {
		name                 string
		st                   linuxVMGPU
		key                  string
		running, fresh, full bool
		after                time.Duration
		start                bool
		note, fix            string // how the note starts; "" for none, and cuda offered
	}{
		{name: "never checked", key: key, start: true, note: checking},
		{name: "running", key: key, running: true, fresh: true, note: checking},
		{name: "passed", st: passed, key: key},
		{name: "passed, asked to check again", st: passed, key: key, fresh: true},
		{name: "passed, card full", st: passed, key: key, full: true},
		{name: "passed, new driver", st: passed, key: "driver 572.16, WSL 2.6.1.0", start: true, note: checking},
		{name: "passed, new WSL", st: passed, key: "driver 566.36, WSL 2.7.0.0", start: true, note: checking},
		{name: "new driver, running", st: passed, key: "driver 572.16, WSL 2.6.1.0", running: true, note: checking},
		{name: "failed", st: failed, key: key, note: containersCant + "line one / line two; Takt checks again in 50 min, or when takt doctor runs", fix: "update Windows"},
		{name: "failed an hour ago", st: failed, key: key, after: 50 * time.Minute, start: true, note: containersCant + "line one / line two; Takt checks again now", fix: "update Windows"},
		{name: "failed, asked to check again", st: failed, key: key, fresh: true, start: true, note: containersCant, fix: "update Windows"},
		{name: "failed with another build", st: older, key: key, start: true, note: containersCant, fix: "update Windows"},
		{name: "failed, new driver", st: failed, key: "driver 572.16, WSL 2.6.1.0", start: true, note: containersCant, fix: "update Windows"},
		{name: "failed, checking again", st: failed, key: key, running: true, note: "checking again"},
		{name: "never checked, card full", key: key, full: true, note: "waits for 1 GB of free GPU memory"},
		{name: "failed, card full", st: failed, key: key, full: true, fresh: true, note: "waits for 1 GB of free GPU memory"},
		{name: "found the card in use", st: inUse, key: key, note: "waits for free GPU memory: the check found none; Takt checks again in 50 min"},
		{name: "found the card in use, an hour ago", st: inUse, key: key, after: time.Hour, start: true, note: checking},
	} {
		p := planLinuxVMGPU(tc.st, tc.key, tc.running, tc.fresh, tc.full, now.Add(tc.after))
		if p.Start != tc.start || (tc.note == "") != (p.Note == nil) || (tc.note == "") != slices.Equal(p.Caps, []string{"cuda"}) {
			t.Errorf("%s: %+v %+v", tc.name, p, p.Note)
			continue
		}
		if p.Note != nil && (!strings.HasPrefix(p.Note.Detail, tc.note) || p.Note.Fix != tc.fix) {
			t.Errorf("%s: note %+v, want %q (fix %q)", tc.name, p.Note, tc.note, tc.fix)
		}
	}
}

// The coordinator hears when a check that failed runs again, unless someone
// must change something on the machine first.
func TestAFailedGPUCheckSaysWhenItRunsAgain(t *testing.T) {
	now := time.Now()
	st := linuxVMGPU{Error: "exit status 1", At: now, Key: "k", Version: model.BuildVersion}
	for _, tc := range []struct {
		fix   string
		after time.Duration
		want  int
	}{
		{"", 10 * time.Minute, 3000},
		{"", time.Hour - time.Millisecond, 1},
		{"", 2 * time.Hour, 1}, // due: it starts now
		{wslGPUDriverFix, 10 * time.Minute, 0},
		{wslGPUDriverFix, 2 * time.Hour, 0},
	} {
		st.Fix = tc.fix
		if p := planLinuxVMGPU(st, "k", false, false, false, now.Add(tc.after)); p.Note == nil || p.Note.RetryInSec != tc.want {
			t.Errorf("fix %q, %s after: %+v, want %d", tc.fix, tc.after, p.Note, tc.want)
		}
	}
}

// The first check that fails for something that may pass by itself, such as
// WSL's network right after the machine woke, runs again within minutes. The
// machine hasn't answered until then, so a job that waits keeps it awake.
// The next failure waits an hour, and so on in turn.
func TestAFailedGPUCheckRunsOnceMoreSoon(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	now := time.Now()
	fail := func(fix string) { recordLinuxVMGPU(wslGPUCheck{Error: "exit status 1", Fix: fix}, "k", now) }
	expect := func(when string, answered bool, wait time.Duration) {
		t.Helper()
		st := loadLinuxVMGPU()
		p := planLinuxVMGPU(st, "k", false, false, false, now)
		if p.Start || p.Note == nil || strings.HasPrefix(p.Note.Detail, model.ContainerGPUFailed) != answered || !strings.Contains(p.Note.Detail, "exit status 1") {
			t.Errorf("%s: %+v %+v", when, p, p.Note)
		}
		if planLinuxVMGPU(st, "k", false, false, false, now.Add(wait-time.Second)).Start || !planLinuxVMGPU(st, "k", false, false, false, now.Add(wait)).Start {
			t.Errorf("%s: not due after %s", when, wait)
		}
	}
	for range 2 {
		fail("")
		expect("first failure", false, linuxVMGPUSoon)
		fail("")
		expect("second", true, linuxVMGPURetry)
	}
	fail(wslGPUDriverFix)
	expect("the driver", true, linuxVMGPURetry)

	// A job that found the GPU gone, though a check passed, waits the hour.
	recordLinuxVMGPU(wslGPUCheck{Caps: []string{"cuda"}}, "k", now)
	noteLostWSLGPU(WSLGPULost+"exit status 1", now)
	expect("lost", true, linuxVMGPURetry)
}

// What the worker remembers is the last check: a pass clears the error, a
// failure withdraws what a pass before it offered.
func TestRecordLinuxVMGPU(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	now := time.Now()
	recordLinuxVMGPU(wslGPUCheck{Error: "blocked\n", Fix: "update Windows"}, "k1", now)
	if st := loadLinuxVMGPU(); st.Error != "blocked" || st.Fix != "update Windows" || st.Caps != nil || st.Key != "k1" || st.Version != model.BuildVersion || !st.At.Equal(now) {
		t.Fatalf("failed: %+v", st)
	}
	recordLinuxVMGPU(wslGPUCheck{Caps: []string{"cuda"}, Card: "NVIDIA GeForce RTX 4070"}, "k2", now)
	if st := loadLinuxVMGPU(); st.Error != "" || st.Fix != "" || !slices.Equal(st.Caps, []string{"cuda"}) || st.Card == "" || st.Key != "k2" {
		t.Fatalf("passed: %+v", st)
	}
	recordLinuxVMGPU(wslGPUCheck{Full: true}, "k2", now)
	if st := loadLinuxVMGPU(); st.Caps != nil || st.Error != "" || !st.Full {
		t.Fatalf("card in use: %+v", st)
	}
}

// A job whose container found the GPU gone takes the machine's offer back,
// until a check passes again. Other failures say nothing about the GPU.
func TestALostGPUStopsTheOffer(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	now := time.Now()
	recordLinuxVMGPU(wslGPUCheck{Caps: []string{"cuda"}}, "k", now)
	for _, other := range []string{"", "timeout", "Linux VM (WSL 2): exit status 1"} {
		noteLostWSLGPU(other, now)
	}
	if st := loadLinuxVMGPU(); !slices.Equal(st.Caps, []string{"cuda"}) {
		t.Fatalf("withdrawn for no reason: %+v", st)
	}
	noteLostWSLGPU(WSLGPULost+wslNoCUDA+" (libcuda.so.1 is missing)", now)
	st := loadLinuxVMGPU()
	if st.Caps != nil || st.Error != wslNoCUDA+" (libcuda.so.1 is missing)" || st.Fix != wslGPUDriverFix || st.Key != "k" {
		t.Fatalf("%+v", st)
	}
	if p := planLinuxVMGPU(st, "k", false, false, false, now); p.Caps != nil || p.Start || p.Note == nil {
		t.Fatalf("still offered: %+v", p)
	}
}

// The note holds no other job, on its machine or its containers, and what
// the machine offers never reaches the probe's cached Docker engine.
func TestContainerGPUNoteDoesNotBlock(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	now := time.Now()
	gpus := []hostGPU{{GPU: model.GPU{Vendor: "nvidia", MemMB: 12288, MemUsedMB: 900}, SMI: true, DriverVersion: "566.36"}}
	cached := &model.DockerEngine{Platform: "linux/amd64"}
	machine := func() model.Machine {
		return model.Machine{Name: "win-pc", OS: "windows", Online: true, Features: []string{"windows", "linux-vm"}, Docker: cached}
	}
	m := machine()
	key, start := offerContainerGPU(&m, gpus, saidWSL("2.6.1.0"), false, false, now)
	if !start || key == "" || len(m.Readiness) != 1 || m.Docker.GPUCaps != nil {
		t.Fatalf("never checked: %q %v %+v", key, start, m)
	}
	recordLinuxVMGPU(wslGPUCheck{Error: "exit status 1"}, key, now)
	m2 := machine()
	offerContainerGPU(&m2, gpus, saidWSL("2.6.1.0"), false, false, now)
	for _, r := range append(m.Readiness, m2.Readiness...) {
		if r.Blocking || r.What != model.ContainerGPUWhat || strings.Contains(r.Detail, "\u2014") {
			t.Errorf("%+v", r)
		}
	}
	if m.MachineState() != model.StateReady || m2.MachineState() != model.StateReady {
		t.Errorf("the check holds the machine: %s, %s", m.MachineState(), m2.MachineState())
	}
	recordLinuxVMGPU(wslGPUCheck{Caps: []string{"cuda"}}, key, now)
	m = machine()
	if _, start := offerContainerGPU(&m, gpus, saidWSL("2.6.1.0"), false, false, now); start || !m.Docker.HasGPUCap("cuda") || len(m.Readiness) != 0 {
		t.Errorf("passed: %v %+v", start, m)
	}
	if cached.GPUCaps != nil {
		t.Error("changed the static probe's engine")
	}
	// No NVIDIA card that answers, or no Linux VM: nothing to check or say.
	noVM := machine()
	noVM.Docker, noVM.Features = nil, []string{"windows"}
	noCard := machine()
	amd := []hostGPU{{GPU: model.GPU{Vendor: "amd", MemMB: 8192}}, {GPU: model.GPU{Vendor: "nvidia", MemMB: 8192}}}
	if _, start := offerContainerGPU(&noVM, gpus, saidWSL("2.6.1.0"), false, true, now); start || noVM.Readiness != nil {
		t.Errorf("without a Linux VM: %+v", noVM)
	}
	if _, start := offerContainerGPU(&noCard, amd, saidWSL("2.6.1.0"), false, true, now); start || noCard.Readiness != nil {
		t.Errorf("without an NVIDIA card: %+v", noCard)
	}
}

// The check needs a little memory: with every card nearly full it waits.
func TestWSLGPUCheckWaitsForMemory(t *testing.T) {
	card := func(total, used int) hostGPU {
		return hostGPU{GPU: model.GPU{Vendor: "nvidia", MemMB: total, MemUsedMB: used}, SMI: true, DriverVersion: "566.36"}
	}
	for _, tc := range []struct {
		gpus []hostGPU
		full bool
	}{
		{[]hostGPU{card(12288, 11800)}, true},
		{[]hostGPU{card(12288, 11000)}, false},
		{[]hostGPU{card(12288, 11800), card(8192, 0)}, false},
		{[]hostGPU{card(0, 0)}, false}, // its memory isn't known
	} {
		if got := wslGPUCardsFull(tc.gpus); got != tc.full {
			t.Errorf("%+v: %v", tc.gpus, got)
		}
	}
}

// A WSL that didn't say its version, slow under load, is no other WSL: what
// containers proved holds. Nor is one that says it for the first time. One
// that says another is checked again.
func TestAnUnknownWSLVersionIsNoNewOne(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	now := time.Now()
	// A job fills the card: a check would have to wait for it.
	gpus := []hostGPU{{GPU: model.GPU{Vendor: "nvidia", MemMB: 12288, MemUsedMB: 12000}, SMI: true, DriverVersion: "566.36"}}
	offered := func(wslVersion string) bool {
		m := model.Machine{Name: "win-pc", OS: "windows", Online: true, Features: []string{"windows", "linux-vm"}, Docker: &model.DockerEngine{Platform: "linux/amd64"}}
		offerContainerGPU(&m, gpus, saidWSL(wslVersion), false, false, now)
		return m.Docker.HasGPUCap("cuda") && len(m.Readiness) == 0
	}
	passed := wslGPUCheck{Caps: []string{"cuda"}}
	recordLinuxVMGPU(passed, "driver 566.36, WSL 2.6.1.0", now)
	for _, step := range []struct {
		wsl  string
		want bool
	}{{"2.6.1.0", true}, {"", true}, {"2.6.1.0", true}, {"2.7.0.0", false}} {
		if offered(step.wsl) != step.want {
			t.Errorf("checked with 2.6.1.0, now %q: offered %v", step.wsl, !step.want)
		}
	}
	// Checked while WSL didn't say it: the first version it says is taken for
	// the one it was checked with, so the next one is new.
	recordLinuxVMGPU(passed, "driver 566.36, WSL ", now)
	for _, step := range []struct {
		wsl  string
		want bool
	}{{"", true}, {"2.6.1.0", true}, {"", true}, {"2.7.0.0", false}} {
		if offered(step.wsl) != step.want {
			t.Errorf("checked without a version, now %q: offered %v", step.wsl, !step.want)
		}
	}
	// A new driver is one, whatever WSL says.
	recordLinuxVMGPU(passed, "driver 552.12, WSL 2.6.1.0", now)
	if offered("") || offered("2.6.1.0") {
		t.Error("offered with another driver")
	}
	recordLinuxVMGPU(passed, "driver 552.12, WSL ", now)
	if offered("2.6.1.0") {
		t.Error("offered with another driver, WSL's version new")
	}
}

func saidWSL(version string) func() string { return func() string { return version } }

// Reading WSL's version starts PowerShell and wsl.exe. A machine with no
// containers to give a card, such as a Windows job's own VM, or no NVIDIA
// card never does it for this.
func TestWSLIsAskedOnlyForACardAndALinuxVM(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	card := []hostGPU{{GPU: model.GPU{Vendor: "nvidia", MemMB: 12288}, SMI: true, DriverVersion: "566.36"}}
	for _, tc := range []struct {
		name     string
		gpus     []hostGPU
		features []string
		asked    bool
	}{
		{"no card", nil, []string{"windows", "linux-vm"}, false},
		{"no Linux VM", card, []string{"windows"}, false},
		{"both", card, []string{"windows", "linux-vm"}, true},
	} {
		asked := false
		m := model.Machine{Name: "win-pc", OS: "windows", Features: tc.features, Docker: &model.DockerEngine{}}
		offerContainerGPU(&m, tc.gpus, func() string { asked = true; return "2.6.1.0" }, false, false, time.Now())
		if asked != tc.asked {
			t.Errorf("%s: asked %v", tc.name, asked)
		}
	}
}

// The takt in the distro is told its Docker runs in WSL, or every GPU job
// there would ask Docker for an NVIDIA runtime it doesn't have.
func TestWSLJobRequestSaysItIsWSL(t *testing.T) {
	t.Setenv("TAKT_REGISTRY", "off")
	req := ExecRequest{JobID: "j", RepoID: "r", RemoteGitURL: `C:\ProgramData\takt\mirrors\r.git`, SealedSecrets: "sealed", Features: []string{"cuda"}}
	vr, err := wslJobRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(vr)
	if err != nil {
		t.Fatal(err)
	}
	var got vmJobRequest // as the distro reads it
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !got.WSL || got.Mirror != "/mnt/c/ProgramData/takt/mirrors/r.git" || got.Request.JobID != "j" || !slices.Equal(got.Request.Features, req.Features) || got.Request.SealedSecrets != "" {
		t.Errorf("%+v", got)
	}
	req.RemoteGitURL = `\\nas\takt\r.git`
	if _, err := wslJobRequest(req); err == nil || !strings.Contains(err.Error(), "WSL can't see") {
		t.Errorf("a mirror on a network share: %v", err)
	}
}

// The answer of a job that found the GPU gone takes the machine's offer
// back; another job's doesn't, and no answer is none.
func TestWSLJobResultNotesALostGPU(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	now := time.Now()
	recordLinuxVMGPU(wslGPUCheck{Caps: []string{"cuda"}}, "k", now)
	if res, ok := wslJobResult([]byte(`{"exit_code":3}`), now); !ok || res.ExitCode != 3 || len(loadLinuxVMGPU().Caps) != 1 {
		t.Errorf("a job that failed: %+v %v, offer %+v", res, ok, loadLinuxVMGPU())
	}
	if _, ok := wslJobResult(nil, now); ok {
		t.Error("no answer read as one")
	}
	raw, _ := json.Marshal(ExecResult{ExitCode: 1, InfraError: WSLGPULost + "gone"})
	if res, ok := wslJobResult(raw, now); !ok || res.InfraError == "" || loadLinuxVMGPU().Caps != nil {
		t.Errorf("a job without its GPU: %+v %v, offer %+v", res, ok, loadLinuxVMGPU())
	}
}

// Every probe asks about the containers' GPU, and its note joins the others.
func TestAProbeAsksAboutTheContainersGPU(t *testing.T) {
	old := probeContainerGPUFn
	t.Cleanup(func() { probeContainerGPUFn = old })
	gpus := []hostGPU{{GPU: model.GPU{Vendor: "nvidia"}}}
	probeContainerGPUFn = func(m *model.Machine, got []hostGPU, fresh bool) {
		if len(got) != 1 || !fresh {
			t.Errorf("asked with %v, fresh %v", got, fresh)
		}
		m.Readiness = append(m.Readiness, model.ReadyItem{What: model.ContainerGPUWhat})
	}
	var m model.Machine
	addReadiness(&m, []model.ReadyItem{{What: "git"}}, gpus, true)
	if len(m.Readiness) != 2 || m.Readiness[0].What != "git" || m.Readiness[1].What != model.ContainerGPUWhat {
		t.Errorf("%+v", m.Readiness)
	}
}
