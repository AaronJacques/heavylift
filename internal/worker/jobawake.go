package worker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// A job's runner holds Windows awake (keepSystemAwake), but a power request
// only keeps Windows from sleeping: its idle time goes on counting. A PC
// nobody had touched for longer than its sleep time slept in the second a job
// ended, with the result still on it. So the worker, which outlives the
// runner, holds Windows awake as well, from a job's start until the
// coordinator has its result and artifacts, and Windows' idle time starts
// over when it lets go (awakeSteps).

const (
	// collectWait is how long after a job ended the worker holds Windows
	// awake for a coordinator that hasn't come for its result: as long as one
	// goes on trying (coord.ArtifactRetryFor).
	collectWait = 10 * time.Minute
	// collectedWait is how long it goes on once all of it was sent: the
	// coordinator may lose the end of it with the link, and ask again.
	collectedWait = time.Minute
)

// What Windows is told with SetThreadExecutionState. Without esContinuous it
// only starts Windows' idle time over, once.
const (
	esContinuous     = 0x80000000
	esSystemRequired = 0x00000001
)

// awakeSteps is what to tell Windows, in this order, when holders pieces of
// work need it awake, and whether it is held awake then; held says whether it
// was. Work that ended starts Windows' idle time over, before the hold goes.
// A lid that sleeps the machine ends the hold at once, and starts nothing over.
func awakeSteps(held bool, holders int, lidSleeps bool) (tell []uintptr, now bool) {
	switch now = holders > 0 && !lidSleeps; {
	case now == held:
		return nil, now
	case now:
		return []uintptr{esContinuous | esSystemRequired}, now
	case lidSleeps:
		return []uintptr{esContinuous}, now
	}
	return []uintptr{esSystemRequired, esContinuous}, now
}

// jobRun is what the worker knows of a job attempt for its hold.
type jobRun struct {
	running   bool
	ended     time.Time // when it wrote its result, which one that was stopped may have too
	collected time.Time // when the coordinator had been sent all of it that it comes for
}

// needsAwake says whether Windows stays awake for the attempt at now.
func (r jobRun) needsAwake(now time.Time) bool {
	switch {
	case r.running:
		return true
	case !r.collected.IsZero():
		return now.Sub(r.collected) < collectedWait
	}
	return !r.ended.IsZero() && now.Sub(r.ended) < collectWait
}

// jobHold is the worker's hold for the jobs here.
type jobHold struct {
	mu        sync.Mutex
	on        bool          // it is a Windows worker's: Linux and Macs have their own ways
	every     time.Duration // how often keep looks
	hold      func() (release func())
	release   func() // nil while it holds nothing
	collected map[string]time.Time
}

var jobsAwake = &jobHold{on: runtime.GOOS == "windows", every: 10 * time.Second, hold: holdAwakeWhile}

// keep looks every few seconds whether the hold is still needed, and at once
// for the jobs an earlier worker left.
func (h *jobHold) keep(ctx context.Context) {
	if !h.on {
		return
	}
	t := time.NewTicker(h.every)
	defer t.Stop()
	for {
		h.look(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// look takes the hold, or lets it go, as the jobs here need it at now.
func (h *jobHold) look(now time.Time) {
	if !h.on {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	need, known := false, map[string]time.Time{}
	jobs := filepath.Dir(JobRuntimeDir("job", 0))
	attempts, _ := os.ReadDir(jobs)
	for _, a := range attempts {
		id, attempt, ok := splitAttemptKey(a.Name())
		if !ok || !a.IsDir() || !coordinatorJobID.MatchString(id) {
			continue
		}
		dir := filepath.Join(jobs, a.Name())
		var r jobRun
		st, err := os.Stat(filepath.Join(dir, "result.json"))
		if err != nil {
			if r.running = isDetachedRunnerAlive(dir, id, attempt); !r.running { // or it ended just now
				st, err = os.Stat(filepath.Join(dir, "result.json"))
			}
		}
		if err == nil {
			if r.ended = st.ModTime(); now.Sub(r.ended) >= collectWait {
				continue
			}
		}
		if at, ok := h.collected[a.Name()]; ok {
			r.collected, known[a.Name()] = at, at
		}
		need = need || r.needsAwake(now)
	}
	h.collected = known
	switch {
	case need && h.release == nil:
		h.release = h.hold()
	case !need && h.release != nil:
		h.release()
		h.release = nil
	}
}

// answered notes that the coordinator was sent the attempt's result res: all
// there is, unless it comes for artifacts next. It doesn't for a job that its
// memory cap ended, which runs again or is lost.
func (h *jobHold) answered(jobID string, attempt int, res ExecResult) {
	if !h.on {
		return
	}
	var req ExecRequest
	if res.InfraError == "" && !IsCapHit(res.FailReason) && readNativeRequest(JobRuntimeDir(jobID, attempt), &req) == nil && len(req.Artifacts) > 0 && req.SnapshotRef != "" {
		return
	}
	h.sent(AttemptKey(jobID, attempt))
}

// sentArtifacts notes that the coordinator was sent the job's artifacts too.
func (h *jobHold) sentArtifacts(jobID string) {
	if !h.on {
		return
	}
	if dir, last := lastAttempt(jobRuntimeDirs(sanitizeUnit(jobID), -1)); last >= 0 {
		h.sent(filepath.Base(dir))
	}
}

// stopped notes that the coordinator had the job stopped: it wants nothing of
// any attempt of it, though a runner that was stopped may write a result.
func (h *jobHold) stopped(jobID string) {
	if !h.on {
		return
	}
	for _, dir := range jobRuntimeDirs(sanitizeUnit(jobID), -1) {
		h.sent(filepath.Base(dir))
	}
}

func (h *jobHold) sent(attempt string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.collected == nil {
		h.collected = map[string]time.Time{}
	}
	h.collected[attempt] = time.Now().Round(0) // the time of day, which goes on while the machine sleeps
}
