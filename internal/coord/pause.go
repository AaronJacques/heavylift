package coord

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// Stopping a machine ("stop using", called pause before) is for a machine
// someone wants to themselves for a while: a laptop on the move, a Mac in
// use for a demo. It stays joined and keeps reporting its stats, but Takt
// runs nothing there, and neither puts it to sleep nor wakes it. The jobs it
// was running are stopped there for real and go back to the queue, as if
// just submitted, so another machine with room takes them; jobs only it can
// run wait until someone uses it again. Out of reach, it can't be told to
// stop one: a job held there (staysPut) stays, and is said to. In code and in
// the store the state is still "paused" (PausedSince), so a stop outlasts
// upgrades.
//
// Draining a machine is the gentle stop: Takt sends it no new job, but the
// ones running there finish. Someone drains a machine to take it out of
// the fleet (drain --remove) or to work on it without killing anyone's job.

// resolveMachine finds a machine by its name in Takt.
func (c *Coordinator) resolveMachine(name string) (model.Machine, error) {
	if m, ok, err := c.store.GetMachine(name); err != nil || ok {
		return m, err
	}
	return model.Machine{}, fmt.Errorf("no machine named %q", name)
}

// selfName is the coordinator's own machine, or "" before its worker joined.
func (c *Coordinator) selfName() string {
	ms, _ := c.store.ListMachines()
	for _, m := range ms {
		if m.Coordinator {
			return m.Name
		}
	}
	return ""
}

// StopUsing stops using a machine (on), or uses it again. Stopping sends
// every job running there back to the queue, but for those held there while
// it is out of reach; stopping a stopped machine keeps the time it was first
// stopped. Either ends a drain.
func (c *Coordinator) StopUsing(name string, on bool) (PauseResult, error) {
	// Under c.mu, as DrainMachine: a drained machine the tick removes
	// meanwhile stays removed.
	c.mu.Lock()
	m, err := c.resolveMachine(name)
	if err != nil {
		c.mu.Unlock()
		return PauseResult{}, err
	}
	switch {
	case on && !m.Paused():
		m.PausedSince = time.Now()
		fmt.Fprintf(os.Stderr, "takt: jobs off on %s\n", m.Name)
	case !on && (m.Paused() || m.Draining()):
		m.PausedSince = time.Time{}
		fmt.Fprintf(os.Stderr, "takt: jobs on for %s again\n", m.Name)
	default:
		c.mu.Unlock()
		res := PauseResult{Machine: m}
		if on {
			res.Held = jobIDs(c.heldOn(m))
		}
		return res, nil
	}
	m.DrainingSince, m.RemoveWhenDrained = time.Time{}, false
	err = c.store.SetAdmission(m)
	c.mu.Unlock()
	if err != nil {
		return PauseResult{}, err
	}
	res := PauseResult{Machine: m}
	if on {
		var held []model.Job
		res.Requeued, held = c.requeueFrom(m, machineLabelFor(m)+" was stopped, so this job went back to the queue", RequeueStopWait)
		for _, j := range held {
			line := "Run jobs here is off on " + m.Name + " now, but " + heldWords(j, m, time.Now())
			appendJobLog(j.LogPath, line)
			fmt.Fprintf(os.Stderr, "takt: job %s: %s\n", j.ID, line)
		}
		res.Held = jobIDs(held)
	}
	c.triggerTick()
	return res, nil
}

// requeueFrom sends the jobs running on m back to the queue, with note in
// each one's log, and returns how many it sent. Those that may go on there
// out of Takt's reach (staysPut) stay, and are returned as held: whoever
// takes a machine's jobs away comes through here.
func (c *Coordinator) requeueFrom(m model.Machine, note string, stopWait time.Duration) (n int, held []model.Job) {
	running, err := c.store.ListJobsByStates(model.StateRunning)
	if err != nil {
		return 0, nil
	}
	for _, j := range running {
		switch {
		case j.Machine != m.Name || j.AttachedTo != "":
		case c.staysPut(j, m, time.Now()):
			held = append(held, j)
		case c.requeue(j.ID, m, note, stopWait):
			n++
		}
	}
	return n, held
}

// RequeueStopWait bounds how long a job sent back to the queue waits for
// its last run to end before it may start again elsewhere.
var RequeueStopWait = 2 * time.Minute

// requeue puts a job running on stopped machine m back in the queue as if
// just submitted: same id, priority, sizing, group and dedupe key, and no
// failure or retry counted, with note (also written to its log) as its
// reason. It starts a new attempt, so the new run never
// shares a scope, container or worker log with the old one, and it is held
// until the old run is stopped on m and its goroutine has returned, so the
// two never write the job's log or state at once, for up to stopWait (a
// machine going to sleep may never answer). When m's link turns out to be
// gone, it is held for as long as it would have been on m (awaitStop).
func (c *Coordinator) requeue(jobID string, m model.Machine, note string, stopWait time.Duration) bool {
	c.mu.Lock()
	j, ok, _ := c.store.GetJob(jobID)
	if !ok || j.State != model.StateRunning || j.Machine != m.Name || !j.CommandEndedAt.IsZero() {
		// Over, or as good as: once its command ended only its artifacts
		// are still to come, and running it again would do it twice.
		c.mu.Unlock()
		return false
	}
	old := j
	backToQueue(&j)
	j.Reason = note
	c.requeueing[j.ID] = "going back to the queue: Takt is stopping it on " + m.Name
	if err := c.store.SaveJob(j); err != nil {
		delete(c.requeueing, j.ID)
		c.mu.Unlock()
		return false
	}
	if cancel, ok := c.cancels[j.ID]; ok {
		cancel()
		delete(c.cancels, j.ID)
	}
	done := c.runDone[runKey(old)]
	c.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), stopWait)
		defer cancel()
		reached := c.stopAttemptOn(ctx, m, old)
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				fmt.Fprintf(os.Stderr, "takt: job %s's last run on %s didn't end in %s; starting it again anyway\n", j.ID, m.Name, stopWait)
			}
		}
		if f, err := os.OpenFile(j.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_, _ = fmt.Fprintf(f, "\ntakt: %s\n", note)
			_ = f.Close()
		}
		_ = os.Remove(attachOffsetPath(j.LogPath))
		if !reached {
			c.awaitStop(j, old, m)
		}
		c.mu.Lock()
		delete(c.requeueing, j.ID)
		c.mu.Unlock()
		c.triggerTick()
	}()
	return true
}

// awaitStop holds j, back in the queue, while its last run old may go on on
// m: the stop didn't get through, since m's link, which looks up for a while
// after its network went, was gone. It returns once m is linked again and
// told, or once nothing holds j there (mayGoOnThere). A worker that is linked
// and doesn't answer is asked for RequeueStopWait, as any other.
func (c *Coordinator) awaitStop(j, old model.Job, m model.Machine) {
	said, asked := false, time.Time{}
	for ; !c.isStopping(); time.Sleep(200 * time.Millisecond) {
		cur, ok, _ := c.store.GetJob(j.ID)
		host, joined, _ := c.store.GetMachine(m.Name)
		if !ok || !joined || cur.State != model.StateQueued || cur.Attempt() != j.Attempt() {
			return // cancelled, or m removed
		}
		if !c.mayGoOnThere(old, host, time.Now()) {
			return
		}
		old.Held = true
		if c.hub.Connected(m.Name) {
			if asked.IsZero() {
				asked = time.Now()
			}
			ctx, cancel := context.WithTimeout(context.Background(), LidStopWait)
			reached := c.stopAttemptOn(ctx, m, old)
			cancel()
			if reached || time.Since(asked) > RequeueStopWait {
				return
			}
			continue
		}
		asked = time.Time{}
		if !said {
			said = true
			why := heldWords(j, host, time.Now())
			appendJobLog(j.LogPath, why)
			fmt.Fprintf(os.Stderr, "takt: job %s: %s\n", j.ID, why)
			c.mu.Lock()
			c.requeueing[j.ID] = why
			c.mu.Unlock()
			c.triggerTick()
		}
	}
}

// backToQueue makes a running job queued again as if just submitted, on a
// new attempt, with no failure or retry counted.
func backToQueue(j *model.Job) {
	j.State, j.Starting, j.Held = model.StateQueued, false, false
	j.Machine, j.VM, j.PlaceNote = "", "", ""
	j.Requeues++
	j.StartedAt = time.Time{}
	j.Reason = ""
	forgetResult(j)
	if j.AskedCores > 0 {
		j.Needs.Cores, j.AskedCores = j.AskedCores, 0
	}
	j.MemClampMB, j.ClampNote = 0, ""
	j.ReservedMemMB, j.ReservedCores = 0, 0
}

// forgetResult clears what is known of how a run's command ended: a new
// attempt has a time limit, a result and artifacts of its own.
func forgetResult(j *model.Job) {
	j.CommandEndedAt, j.Result, j.ArtifactsMissing = time.Time{}, nil, ""
}

// stopAttemptOn stops a job's run on m for real (its scope, container or
// VM), as cancelling it does, and waits for the worker to answer. It says
// whether it did, be it with an error.
func (c *Coordinator) stopAttemptOn(ctx context.Context, m model.Machine, j model.Job) bool {
	if c.stopFn != nil {
		c.stopFn(m, j.ID)
		return true
	}
	if err := c.remoteFor(m).StopJob(ctx, j.ID); err != nil {
		// The reaper stops it once the worker answers: the job no longer
		// runs on m, so nothing keeps its attempt there.
		fmt.Fprintf(os.Stderr, "takt: stopping job %s on %s: %v\n", j.ID, m.Name, err)
		return !link.LinkFailed(err)
	}
	return true
}

// machineLabelFor names a machine for people.
func machineLabelFor(m model.Machine) string { return m.Name }

func runKey(j model.Job) string { return fmt.Sprintf("%s#%d", j.ID, j.Attempt()) }

// trackRun notes that a goroutine runs this attempt of j; the function it
// returns marks it done. A second call for the same attempt (runJob, then
// attachAndFinish) leaves the first in charge.
func (c *Coordinator) trackRun(j model.Job) func() {
	key := runKey(j)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.runDone[key]; ok {
		return func() {}
	}
	ch := make(chan struct{})
	c.runDone[key] = ch
	return func() {
		c.mu.Lock()
		if c.runDone[key] == ch {
			delete(c.runDone, key)
		}
		c.mu.Unlock()
		close(ch)
	}
}

// keepCoordinatorFields copies onto a freshly probed machine record what
// the coordinator decides and a probe can't know: whether Takt put it to
// sleep, its auto-sleep, Interactive and capability settings and whether
// someone stopped using it or drained it.
func keepCoordinatorFields(updated *model.Machine, cur model.Machine) {
	updated.AsleepSince, updated.InteractiveApplied = cur.AsleepSince, cur.InteractiveApplied
	keepSettings(updated, cur)
	// A Windows job's own worker says nothing of its job in its probe: lose
	// this and it shows up as a machine of its own and gets settings.
	updated.EphemeralJob = cur.EphemeralJob
	updated.Coordinator = cur.Coordinator
	updated.VMsByDefault = cur.VMsByDefault
}

// keepSettings copies onto updated what people set for the machine, as the
// store keeps it whatever is written over it.
func keepSettings(updated *model.Machine, cur model.Machine) {
	updated.PausedSince, updated.DrainingSince, updated.RemoveWhenDrained = cur.PausedSince, cur.DrainingSince, cur.RemoveWhenDrained
	updated.AutoSleep, updated.AutoSleepAfterSec, updated.CommandPower = cur.AutoSleep, cur.AutoSleepAfterSec, cur.CommandPower
	updated.Interactive, updated.InteractiveKeepCores, updated.InteractiveKeepMemMB = cur.Interactive, cur.InteractiveKeepCores, cur.InteractiveKeepMemMB
	updated.WindowsVMs, updated.MacOSVMs, updated.MacNative, updated.LinuxVM = cur.WindowsVMs, cur.MacOSVMs, cur.MacNative, cur.LinuxVM
	updated.SubmitOff, updated.Fallback = cur.SubmitOff, cur.Fallback
}

// PauseResult is what stop-using and use-again answer: the machine, how
// many of its running jobs went back to the queue, and the IDs of those that
// stay there because it is out of reach and may still run them.
type PauseResult struct {
	Machine  model.Machine `json:"machine"`
	Requeued int           `json:"requeued"`
	Held     []string      `json:"held,omitempty"`
}

func jobIDs(jobs []model.Job) (ids []string) {
	for _, j := range jobs {
		ids = append(ids, j.ID)
	}
	return ids
}

// DrainResult is what draining a machine answers: the machine, and how
// many jobs still run there.
type DrainResult struct {
	Machine model.Machine `json:"machine"`
	Running int           `json:"running"`
}

// DrainMachine drains a machine (on): Takt sends it no new job, and the
// ones running there finish. With remove, Takt removes it from the fleet
// once they have, as takt remove does (removeDrainedLocked). Off, it takes
// jobs again. Under c.mu, where the scheduling tick removes drained
// machines and a probe writes its answer.
func (c *Coordinator) DrainMachine(name string, on, remove bool) (DrainResult, error) {
	c.mu.Lock()
	m, err := c.resolveMachine(name)
	if err == nil && on && remove && m.Coordinator {
		err = errors.New("the coordinator's own machine leaves with the fleet: drain it without --remove")
	}
	if err != nil {
		c.mu.Unlock()
		return DrainResult{}, err
	}
	if !on && !m.Draining() {
		c.mu.Unlock()
		return DrainResult{Machine: m}, nil // nothing to end
	}
	if on {
		if !m.Draining() {
			m.DrainingSince = time.Now()
		}
		m.RemoveWhenDrained = m.RemoveWhenDrained || remove
	} else {
		m.DrainingSince, m.RemoveWhenDrained = time.Time{}, false
	}
	err = c.store.SetAdmission(m)
	c.mu.Unlock()
	if err != nil {
		return DrainResult{}, err
	}
	switch {
	case !on:
		fmt.Fprintf(os.Stderr, "takt: %s is no longer draining\n", m.Name)
	case m.RemoveWhenDrained:
		fmt.Fprintf(os.Stderr, "takt: draining %s, to remove it once its jobs end\n", m.Name)
	default:
		fmt.Fprintf(os.Stderr, "takt: draining %s\n", m.Name)
	}
	res := DrainResult{Machine: m}
	if running, err := c.store.ListJobsByStates(model.StateRunning); err == nil {
		for _, j := range running {
			if j.Machine == m.Name {
				res.Running++
			}
		}
	}
	c.triggerTick()
	return res, nil
}

// removeDrainedLocked removes from the fleet the machines drained with
// --remove that run nothing any more, and returns their names: the caller
// drops their links once it lets go of c.mu. Under c.mu, where jobs are
// placed, so none lands on one in between.
func (c *Coordinator) removeDrainedLocked(machines []model.Machine, running []model.Job) []string {
	busy := map[string]bool{}
	for _, j := range running {
		busy[j.Machine] = true
	}
	var gone []string
	// Removal takes membershipMu before c.mu. If a replacement or removal
	// is in flight, retry on the next tick instead of reversing that order.
	if !c.membershipMu.TryLock() {
		return nil
	}
	defer c.membershipMu.Unlock()
	for _, m := range machines {
		if !m.Draining() || !m.RemoveWhenDrained || busy[m.Name] {
			continue
		}
		if _, err := c.tokens.revokeDurable(m.Name); err != nil {
			fmt.Fprintf(os.Stderr, "takt: cannot revoke credentials for %s: %v\n", m.Name, err)
			continue
		}
		if err := c.store.DeleteMachine(m.Name); err != nil {
			fmt.Fprintf(os.Stderr, "takt: removing drained %s: %v\n", m.Name, err)
			continue
		}
		fmt.Fprintf(os.Stderr, "takt: %s finished draining and left the fleet\n", m.Name)
		gone = append(gone, m.Name)
	}
	return gone
}
