package worker

import (
	"context"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/model"
)

// GPU memory by job: nvidia-smi lists what each process holds on the
// NVIDIA cards, and a process's cgroup says which job it belongs to. The
// coordinator starts GPU jobs by what a card really has free, and keeps
// each job's peak to forecast its next run. On Windows only the card is
// measured: its driver doesn't say what a process holds, and everything in
// the WSL 2 VM looks like one process. What a job holds is known there
// only while it is the one GPU job, from its start (loneGPUJob).

// gpuAppsEvery is the least time between two readings of the processes'
// GPU memory: the probe runs every second, and this needn't.
const gpuAppsEvery = 3 * time.Second

// gpuApp is one process holding GPU memory.
type gpuApp struct {
	PID   int
	MemMB int
}

// parseGPUApps reads nvidia-smi --query-compute-apps=pid,used_memory
// --format=csv,noheader,nounits: "4151186, 2576" per process, in MiB. A
// process whose memory the driver doesn't say ("[N/A]") is left out.
func parseGPUApps(out string) []gpuApp {
	var apps []gpuApp
	for _, line := range strings.Split(out, "\n") {
		pid, mem, ok := strings.Cut(line, ",")
		if !ok {
			continue
		}
		p, err1 := strconv.Atoi(strings.TrimSpace(pid))
		mb, err2 := strconv.Atoi(strings.TrimSpace(mem))
		if err1 != nil || err2 != nil || p <= 0 || mb < 0 {
			continue
		}
		apps = append(apps, gpuApp{PID: p, MemMB: mb})
	}
	return apps
}

// nvidiaGPUApps asks nvidia-smi for the processes holding GPU memory; ok
// is false when it isn't there or didn't answer. Tests replace it.
var nvidiaGPUApps = func() ([]gpuApp, bool) {
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-compute-apps=pid,used_memory", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil, false
	}
	return parseGPUApps(string(out)), true
}

var gpuMemLast struct {
	sync.Mutex
	at    time.Time
	byJob map[string]int
	ok    bool
	peaks map[string]gpuPeak
	lone  loneGPUJob
}

type gpuPeak struct {
	mb   int
	seen time.Time
}

// jobsGPUMemHere puts on m the GPU memory each running job's processes hold
// on this machine's NVIDIA cards, by job id, and whether what those cards
// have free is measured here: on Linux with nvidia-smi, and on Windows
// where nvidia-smi gives the memory of each card (gpus, as just probed). It
// reads at most every gpuAppsEvery, and keeps each job's peak for its
// result.
func jobsGPUMemHere(m *model.Machine, gpus []hostGPU) {
	switch runtime.GOOS {
	case "linux":
		m.JobsGPUMemMB, m.GPUMemMeasured = jobsGPUMemAt(time.Now(), "/proc")
	case "windows":
		windowsGPUMem(m, gpus, time.Now(), gpuJobsRunning)
	}
}

// windowsGPUMem is jobsGPUMemHere on Windows, with running as
// gpuJobsRunning.
func windowsGPUMem(m *model.Machine, gpus []hostGPU, now time.Time, running func() (map[string]string, bool)) {
	if !nvidiaMemKnown(gpus) {
		return
	}
	used := 0
	for _, g := range nvidiaCards(gpus) {
		used += g.MemUsedMB
	}
	m.JobsGPUMemMB, m.GPUMemMeasured = loneGPUJobMemAt(now, used, running)
	gpuMemLast.Lock()
	defer gpuMemLast.Unlock()
	m.GPUQuiet = !gpuMemLast.lone.idleAt.IsZero()
}

// nvidiaMemKnown says whether nvidia-smi gives the memory of every NVIDIA
// card here, size and use, and there is one.
func nvidiaMemKnown(gpus []hostGPU) bool {
	found := false
	for _, g := range gpus {
		if g.Vendor != "nvidia" {
			continue
		}
		if !g.SMI || !g.MemKnown || g.MemMB <= 0 {
			return false
		}
		found = true
	}
	return found
}

func jobsGPUMemAt(now time.Time, procRoot string) (map[string]int, bool) {
	return readGPUMemAt(now, func() (map[string]int, bool) {
		apps, ok := nvidiaGPUApps()
		if !ok {
			return nil, false
		}
		return gpuMemByJob(apps, procRoot), true
	})
}

// readGPUMemAt answers the last reading while it is younger than
// gpuAppsEvery, else takes one with read, which holds gpuMemLast's lock.
func readGPUMemAt(now time.Time, read func() (map[string]int, bool)) (map[string]int, bool) {
	gpuMemLast.Lock()
	defer gpuMemLast.Unlock()
	if !gpuMemLast.at.IsZero() && now.Sub(gpuMemLast.at) < gpuAppsEvery {
		return gpuMemLast.byJob, gpuMemLast.ok
	}
	byJob, ok := read()
	gpuMemLast.at, gpuMemLast.byJob, gpuMemLast.ok = now, byJob, ok
	if gpuMemLast.peaks == nil {
		gpuMemLast.peaks = map[string]gpuPeak{}
	}
	for id, mb := range byJob {
		gpuMemLast.peaks[id] = gpuPeak{mb: max(mb, gpuMemLast.peaks[id].mb), seen: now}
	}
	for id, p := range gpuMemLast.peaks {
		if now.Sub(p.seen) > 24*time.Hour {
			delete(gpuMemLast.peaks, id) // a job whose result nobody fetched
		}
	}
	return byJob, ok
}

// gpuIdleFor is how long a reading of the cards without a GPU job says
// what they hold before one starts.
const gpuIdleFor = 30 * time.Second

// loneGPUJob is what tells a GPU job's memory from the card alone: what
// was in use right before it started, while no other GPU job runs.
type loneGPUJob struct {
	quiet   bool      // the last reading had no GPU job
	idleMB  int       // in use at the last reading without one
	idleAt  time.Time // when that was; zero: not known
	attempt string    // the job that has been alone since it started
	baseMB  int       // in use before it
}

// loneGPUJobMemAt is what the one GPU job running here holds, by job id:
// what the cards have in use now (usedMB) less what they had right before
// it. running lists the GPU jobs' ids by attempt. With two of them neither
// is known, nor is one that this worker didn't see start.
func loneGPUJobMemAt(now time.Time, usedMB int, running func() (map[string]string, bool)) (map[string]int, bool) {
	return readGPUMemAt(now, func() (map[string]int, bool) {
		jobs, ok := running()
		return gpuMemLast.lone.read(now, usedMB, jobs, ok), true
	})
}

func (l *loneGPUJob) read(now time.Time, usedMB int, jobs map[string]string, listed bool) map[string]int {
	if !listed {
		*l = loneGPUJob{}
		return nil
	}
	if len(jobs) == 0 {
		// The first reading after a job may still have its memory in it:
		// taken for the idle card's, the next job would look too small.
		next := loneGPUJob{quiet: true}
		if l.quiet {
			next.idleMB, next.idleAt = usedMB, now
		}
		*l = next
		return nil
	}
	if len(jobs) > 1 {
		*l = loneGPUJob{}
		for _, id := range jobs {
			delete(gpuMemLast.peaks, id) // measured only in part: no peak to forecast by
		}
		return nil
	}
	for attempt, id := range jobs {
		if attempt != l.attempt {
			if l.idleAt.IsZero() || now.Sub(l.idleAt) > gpuIdleFor {
				*l = loneGPUJob{}
				return nil
			}
			*l = loneGPUJob{attempt: attempt, baseMB: l.idleMB}
		}
		if mb := usedMB - l.baseMB; mb > 0 {
			return map[string]int{id: mb}
		}
	}
	return nil
}

// gpuJobsRunning are the ids of the jobs running here that asked for a GPU
// or for GPU memory, by attempt, Windows' own and containers alike.
func gpuJobsRunning() (map[string]string, bool) {
	attempts, ok := nativeAttempts(func(req ExecRequest) bool {
		return req.GPUMemMB > 0 || asksGPU(req.Features) || req.Container != nil && req.Container.GPU
	})
	jobs := map[string]string{}
	for dir, req := range attempts {
		// A runner that crashed left no result: its job isn't running.
		if isDetachedRunnerAlive(dir, req.JobID, req.Attempt) {
			jobs[AttemptKey(req.JobID, req.Attempt)] = sanitizeUnit(req.JobID)
		}
	}
	return jobs, ok
}

// gpuPeakMB is the most GPU memory job id's processes held in any reading
// since forgetGPUPeak.
func gpuPeakMB(id string) int {
	gpuMemLast.Lock()
	defer gpuMemLast.Unlock()
	return gpuMemLast.peaks[id].mb
}

// forgetGPUPeak drops job id's peak: a new attempt of it starts from none.
func forgetGPUPeak(id string) {
	gpuMemLast.Lock()
	defer gpuMemLast.Unlock()
	delete(gpuMemLast.peaks, id)
}
