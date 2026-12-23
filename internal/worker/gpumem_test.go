//go:build !windows

package worker

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

func TestParseGPUApps(t *testing.T) {
	got := parseGPUApps("4908, 517\n3328614, 7718\n4151186, 2576\n77, [N/A]\n\nnot a row\n")
	want := []gpuApp{{4908, 517}, {3328614, 7718}, {4151186, 2576}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parsed %v, want %v", got, want)
	}
	if got := parseGPUApps(""); len(got) != 0 {
		t.Fatalf("no processes: parsed %v", got)
	}
}

// fakeProc writes /proc/<pid>/cgroup under root.
func fakeProc(t *testing.T, root string, pid int, cgroup string) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	must(t, os.MkdirAll(dir, 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "cgroup"), []byte("0::"+cgroup+"\n"), 0o644))
}

// Each process's GPU memory goes to the job it runs in: a container job by
// its container's name, a job in place by its scope. What is no job's (a
// model server, a job's sidecar) is left out.
func TestGPUMemoryByJob(t *testing.T) {
	root := t.TempDir()
	cid := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	fakeProc(t, root, 10, "/takt.slice/takt-containers.slice/docker-aaa.scope")
	fakeProc(t, root, 11, "/takt.slice/takt-containers.slice/docker-aaa.scope/nested")
	fakeProc(t, root, 12, "/takt.slice/takt-containers.slice/docker-bbb.scope")
	fakeProc(t, root, 13, "/user.slice/user-1000.slice/user@1000.service/takt.slice/takt-jobs.slice/takt-job-b-r0.scope")
	fakeProc(t, root, 14, "/user.slice/user-1000.slice/user@1000.service/app.slice/ollama.service")
	fakeProc(t, root, 15, "/docker/"+cid)
	was := dockerContainerName
	dockerContainerName = func(id string) (string, bool) {
		name, ok := map[string]string{"aaa": "/takt-job-a-r1", "bbb": "/takt-job-a-r1-db", cid: "/takt-job-c-r2"}[id]
		return name, ok
	}
	t.Cleanup(func() {
		dockerContainerName = was
		for _, id := range []string{"aaa", "bbb", cid} {
			containerJobs.Delete(id)
		}
	})
	apps := []gpuApp{{10, 2000}, {11, 500}, {12, 300}, {13, 3275}, {14, 7718}, {15, 100}, {999, 50}}
	got := gpuMemByJob(apps, root)
	want := map[string]int{"job-a": 2500, "job-b": 3275, "job-c": 100}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("by job %v, want %v", got, want)
	}
}

// The worker reads at most every gpuAppsEvery, keeps each job's peak for
// its result, and forgets it when a new attempt starts.
func TestGPUMemoryReadingsAndPeaks(t *testing.T) {
	root := t.TempDir()
	fakeProc(t, root, 20, "/user.slice/user-1000.slice/user@1000.service/takt.slice/takt-jobs.slice/takt-peaky-r0.scope")
	was := nvidiaGPUApps
	calls, mem, ok := 0, 3000, true
	nvidiaGPUApps = func() ([]gpuApp, bool) {
		calls++
		return []gpuApp{{20, mem}}, ok
	}
	resetGPUMem(t)
	t.Cleanup(func() { nvidiaGPUApps = was })

	now := time.Now()
	if by, measured := jobsGPUMemAt(now, root); !measured || by["peaky"] != 3000 {
		t.Fatalf("first reading %v (measured %v)", by, measured)
	}
	mem = 5000
	if by, _ := jobsGPUMemAt(now.Add(time.Second), root); by["peaky"] != 3000 || calls != 1 {
		t.Fatalf("a second later: %v after %d calls, want the reading kept", by, calls)
	}
	jobsGPUMemAt(now.Add(gpuAppsEvery), root)
	mem = 1000
	if by, _ := jobsGPUMemAt(now.Add(2*gpuAppsEvery), root); by["peaky"] != 1000 || calls != 3 {
		t.Fatalf("later: %v after %d calls", by, calls)
	}
	if p := gpuPeakMB("peaky"); p != 5000 {
		t.Fatalf("peak %d, want 5000", p)
	}
	forgetGPUPeak("peaky")
	if p := gpuPeakMB("peaky"); p != 0 {
		t.Fatalf("peak %d after a new attempt started, want none", p)
	}
	// nvidia-smi gone or not answering: not measured.
	ok = false
	if _, measured := jobsGPUMemAt(now.Add(3*gpuAppsEvery), root); measured {
		t.Fatal("measured without nvidia-smi")
	}
}

// A Windows machine's card is measured when nvidia-smi gives every NVIDIA
// card's memory: jobs there then start by what the card has free.
func TestWindowsCardsAreMeasuredByNVIDIASMI(t *testing.T) {
	const (
		first   = "00000000:01:00.0, NVIDIA GeForce RTX 4070, 12282, 900, 3, 41, 12.50, 30, 566.36\n"
		second  = "00000000:02:00.0, NVIDIA GeForce RTX 4070, 12282, 0, 0, 38, 9.10, 30, 566.36\n"
		noUsed  = "00000000:02:00.0, NVIDIA GeForce RTX 4070, 12282, [N/A], 0, 38, 9.10, 30, 566.36\n"
		noTotal = "00000000:02:00.0, NVIDIA GeForce RTX 4070, [N/A], 100, 0, 38, 9.10, 30, 566.36\n"
	)
	smi := func(rows string) []hostGPU { return mergeNVIDIASMI(nil, parseNVIDIASMI(rows)) }
	amd := hostGPU{GPU: model.GPU{Vendor: "amd", Model: "AMD Radeon", MemMB: 8192, MemUsedMB: 500}}
	silent := hostGPU{GPU: model.GPU{Vendor: "nvidia", Model: "NVIDIA GeForce RTX 4070", MemMB: 12282}}
	for _, c := range []struct {
		name string
		gpus []hostGPU
		want bool
	}{
		{"one card", smi(first), true},
		{"two cards, one with nothing in use", smi(first + second), true},
		{"an NVIDIA card beside an AMD one", append(smi(first), amd), true},
		{"a card that doesn't say what is in use", smi(first + noUsed), false},
		{"a card that doesn't say its size", smi(first + noTotal), false},
		{"a card nvidia-smi doesn't answer for", append(smi(first), silent), false},
		{"only an AMD card", []hostGPU{amd}, false},
		{"no card", nil, false},
	} {
		if got := nvidiaMemKnown(c.gpus); got != c.want {
			t.Errorf("%s: measured %v, want %v", c.name, got, c.want)
		}
	}
}

// resetGPUMem drops what earlier readings left, before and after a test.
func resetGPUMem(t *testing.T) {
	t.Helper()
	reset := func() {
		gpuMemLast.Lock()
		defer gpuMemLast.Unlock()
		gpuMemLast.at, gpuMemLast.byJob, gpuMemLast.ok, gpuMemLast.peaks = time.Time{}, nil, false, nil
		gpuMemLast.lone = loneGPUJob{}
	}
	reset()
	t.Cleanup(reset)
}

// loneReadings takes the readings a Windows worker takes, gpuAppsEvery
// apart: the cards' memory in use, with these GPU jobs' attempts running.
func loneReadings(t *testing.T) func(usedMB int, attempts ...string) map[string]int {
	resetGPUMem(t)
	now := time.Now()
	return func(usedMB int, attempts ...string) map[string]int {
		t.Helper()
		now = now.Add(gpuAppsEvery)
		by, measured := loneGPUJobMemAt(now, usedMB, func() (map[string]string, bool) {
			jobs := map[string]string{}
			for _, a := range attempts {
				jobs[a] = a[:len(a)-len("-r0")]
			}
			return jobs, true
		})
		if !measured {
			t.Fatal("the card isn't measured")
		}
		return by
	}
}

// Windows' driver doesn't say what a process holds. A GPU job alone on the
// machine from its start holds what the cards have in use more than right
// before it.
func TestALoneGPUJobsMemoryIsTheCardsRise(t *testing.T) {
	read := loneReadings(t)
	read(700)
	read(900)
	if by := read(900, "train-r0"); len(by) != 0 {
		t.Fatalf("before it took any: %v", by)
	}
	if by := read(4900, "train-r0"); by["train"] != 4000 {
		t.Fatalf("4900 MB in use after 900: %v, want 4000", by)
	}
	if by := read(2900, "train-r0"); by["train"] != 2000 {
		t.Fatalf("it gave some back: %v, want 2000", by)
	}
	// The card can end up with less in use than before: no job holds less
	// than nothing.
	if by := read(500, "train-r0"); by["train"] != 0 {
		t.Fatalf("less in use than before it: %v", by)
	}
	read(900)
	if p := gpuPeakMB("train"); p != 4000 {
		t.Fatalf("peak %d for its result, want 4000", p)
	}
}

// With a second GPU job the rise is both jobs': neither has a reading or a
// peak then, nor the one that stays.
func TestTwoGPUJobsAreNotToldApart(t *testing.T) {
	read := loneReadings(t)
	read(900)
	read(900)
	read(4900, "first-r0")
	if by := read(7900, "first-r0", "second-r0"); len(by) != 0 {
		t.Fatalf("two jobs: %v", by)
	}
	if by := read(6900, "second-r0"); len(by) != 0 {
		t.Fatalf("the one that stayed: %v", by)
	}
	for _, id := range []string{"first", "second"} {
		if p := gpuPeakMB(id); p != 0 {
			t.Errorf("peak %d for %s, want none", p, id)
		}
	}
	// A job that ended before the second one started keeps its peak.
	read(900)
	read(900)
	read(3900, "early-r0")
	read(900)
	read(900)
	read(2900, "a-r0", "b-r0")
	if p := gpuPeakMB("early"); p != 3000 {
		t.Fatalf("peak %d for a job that had ended, want 3000", p)
	}
}

// A worker that restarted finds the job already on the card: there is
// nothing to compare with, so it says nothing.
func TestAJobSeenOnlyAfterAWorkerRestartIsNotMeasured(t *testing.T) {
	read := loneReadings(t)
	for _, used := range []int{4900, 5900} {
		if by := read(used, "train-r0"); len(by) != 0 {
			t.Fatalf("%d MB in use, none known before it: %v", used, by)
		}
	}
	if p := gpuPeakMB("train"); p != 0 {
		t.Fatalf("peak %d, want none", p)
	}
	// Once it is gone, the next one is measured.
	read(900)
	read(900)
	if by := read(2900, "next-r0"); by["next"] != 2000 {
		t.Fatalf("the next job: %v, want 2000", by)
	}
}

// A job that starts right behind another has no reading to compare with:
// the card may still hold the other's memory, and the job would look small.
func TestAJobRightBehindAnotherIsNotMeasured(t *testing.T) {
	for _, between := range [][]int{nil, {4900}} {
		read := loneReadings(t)
		read(900)
		read(900)
		read(4900, "first-r0")
		for _, used := range between {
			read(used)
		}
		if by := read(4900, "second-r0"); len(by) != 0 {
			t.Errorf("readings %v between: %v", between, by)
		}
		if by := read(6900, "second-r0"); len(by) != 0 {
			t.Errorf("readings %v between, later: %v", between, by)
		}
	}
}

// A reading from long before the job, when probes stopped for a while (the
// machine slept), says nothing about the card when it started.
func TestAnOldIdleReadingIsNotCompared(t *testing.T) {
	resetGPUMem(t)
	now := time.Now()
	none := func() (map[string]string, bool) { return nil, true }
	job := func() (map[string]string, bool) { return map[string]string{"train-r0": "train"}, true }
	loneGPUJobMemAt(now, 900, none)
	loneGPUJobMemAt(now.Add(gpuAppsEvery), 900, none)
	if by, _ := loneGPUJobMemAt(now.Add(time.Hour), 4900, job); len(by) != 0 {
		t.Fatalf("compared with an hour ago: %v", by)
	}
	// Jobs that can't be listed: nothing is known about who holds what.
	resetGPUMem(t)
	loneGPUJobMemAt(now, 900, none)
	loneGPUJobMemAt(now.Add(gpuAppsEvery), 900, none)
	loneGPUJobMemAt(now.Add(2*gpuAppsEvery), 4900, func() (map[string]string, bool) { return nil, false })
	if by, measured := loneGPUJobMemAt(now.Add(3*gpuAppsEvery), 4900, job); len(by) != 0 || !measured {
		t.Fatalf("after a listing that failed: %v (card measured %v)", by, measured)
	}
}

// The GPU jobs running here are the attempts that asked for a GPU, in a
// container or not, and whose runner lives.
func TestGPUJobsRunning(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	attempt := func(req ExecRequest, pid int, done bool) {
		dir := JobRuntimeDir(req.JobID, req.Attempt)
		must(t, os.MkdirAll(dir, 0o700))
		raw, err := json.Marshal(req)
		must(t, err)
		must(t, os.WriteFile(filepath.Join(dir, "req.json"), raw, 0o600))
		must(t, os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(pid)), 0o600))
		if done {
			must(t, os.WriteFile(filepath.Join(dir, "result.json"), []byte("{}"), 0o600))
		}
	}
	gone := exec.Command("true")
	must(t, gone.Run())
	me := os.Getpid()
	attempt(ExecRequest{JobID: "native", Attempt: 1, Features: []string{"windows", "cuda"}}, me, false)
	attempt(ExecRequest{JobID: "container", Features: []string{"cuda"}, Container: &model.Container{Image: "x"}}, me, false)
	attempt(ExecRequest{JobID: "devcontainer", Container: &model.Container{Image: "x", GPU: true}}, me, false)
	attempt(ExecRequest{JobID: "only-memory", GPUMemMB: 2000}, me, false)
	attempt(ExecRequest{JobID: "no-gpu", Features: []string{"windows"}}, me, false)
	attempt(ExecRequest{JobID: "ended", Features: []string{"cuda"}}, me, true)
	attempt(ExecRequest{JobID: "crashed", Features: []string{"cuda"}}, gone.Process.Pid, false)
	got, ok := gpuJobsRunning()
	want := map[string]string{"native-r1": "native", "container-r0": "container", "devcontainer-r0": "devcontainer", "only-memory-r0": "only-memory"}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("running %v (ok %v), want %v", got, ok, want)
	}
}

// What a Windows machine's cards have in use is other programs' once two
// readings in a row found no GPU job: the first may still have the last
// job's memory in it.
func TestWindowsCardsAreQuietWithoutAGPUJob(t *testing.T) {
	resetGPUMem(t)
	now := time.Now()
	gpus := []hostGPU{{GPU: model.GPU{Vendor: "nvidia", MemMB: 11264, MemUsedMB: 900}, SMI: true, MemKnown: true}}
	jobs, listed := map[string]string{}, true
	read := func() model.Machine {
		var m model.Machine
		now = now.Add(gpuAppsEvery)
		windowsGPUMem(&m, gpus, now, func() (map[string]string, bool) { return jobs, listed })
		if !m.GPUMemMeasured {
			t.Fatal("the card isn't measured")
		}
		return m
	}
	train := map[string]string{"train-r0": "train"}
	for i, step := range []struct {
		jobs   map[string]string
		listed bool
		quiet  bool
	}{
		{nil, true, false}, {nil, true, true}, {train, true, false}, {nil, true, false}, {nil, true, true}, {nil, false, false},
	} {
		jobs, listed = step.jobs, step.listed
		if m := read(); m.GPUQuiet != step.quiet {
			t.Errorf("reading %d: quiet %v, want %v", i, m.GPUQuiet, step.quiet)
		}
	}
	var m model.Machine
	gpus[0].MemKnown = false
	if windowsGPUMem(&m, gpus, now, func() (map[string]string, bool) { return nil, true }); m.GPUMemMeasured || m.GPUQuiet {
		t.Errorf("a card nvidia-smi doesn't measure: %+v", m)
	}
}
