package coord

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/worker"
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
// it is out of reach, and ends the --here jobs, which Takt never runs twice by
// itself; stopping a stopped machine keeps the time it was first
// stopped, and stops what stayed there since. Either ends a drain.
func (c *Coordinator) StopUsing(name string, on bool) (PauseResult, error) {
	return c.stopUsing(name, on, false)
}

// stopUsing is StopUsing. toSleep stops the jobs for a sleep someone asked
// for, who may know nothing of a drain: it goes on, and a machine that is to
// leave the fleet once its jobs finished keeps them.
func (c *Coordinator) stopUsing(name string, on, toSleep bool) (PauseResult, error) {
	// Under c.mu, as DrainMachine: a drained machine the tick removes
	// meanwhile stays removed.
	c.mu.Lock()
	m, err := c.resolveMachine(name)
	if err == nil && toSleep && m.RemoveWhenDrained {
		err = fmt.Errorf("%s is draining and leaves the fleet once its jobs finish, so Takt doesn't stop them: takt machine drain %s --cancel ends that, and then it can sleep", name, name)
	}
	if err != nil {
		c.mu.Unlock()
		return PauseResult{}, err
	}
	again := on && m.Paused()
	switch {
	case again:
	case on:
		m.PausedSince = time.Now()
		fmt.Fprintf(os.Stderr, "takt: jobs off on %s\n", m.Name)
	case !on && (m.Paused() || m.Draining()):
		m.PausedSince = time.Time{}
		fmt.Fprintf(os.Stderr, "takt: jobs on for %s again\n", m.Name)
	default:
		c.mu.Unlock()
		return PauseResult{Machine: m}, nil // it runs jobs already
	}
	if !again {
		if !toSleep {
			m.DrainingSince, m.RemoveWhenDrained = time.Time{}, false
		}
		err = c.store.SetAdmission(m)
	}
	c.mu.Unlock()
	if err != nil {
		return PauseResult{}, err
	}
	res := PauseResult{Machine: m}
	if on {
		var held, here []model.Job
		res.Requeued, held, here = c.requeueFrom(m, machineLabelFor(m)+" was stopped, so this job went back to the queue", RequeueStopWait)
		for _, j := range held {
			if again {
				break // said the first time
			}
			line := "Run jobs here is off on " + m.Name + " now, but " + heldWords(j, m, time.Now())
			appendJobLog(j.LogPath, line)
			fmt.Fprintf(os.Stderr, "takt: job %s: %s\n", j.ID, line)
		}
		res.Held = jobIDs(held)
		why := "Run jobs here was turned off on " + m.Name
		if toSleep {
			why = "takt sleep --requeue stopped the jobs on " + m.Name
		}
		for _, j := range here {
			if c.endHere(j, why) {
				res.Ended = append(res.Ended, j.ID)
			}
		}
	}
	c.triggerTick()
	return res, nil
}

// requeueFrom sends the jobs running on m back to the queue, with note in
// each one's log, and returns how many it sent. Those that may go on there
// out of Takt's reach (staysPut) stay, and are returned as held. So do --here
// jobs, returned as here, which the queue would run a second time. Whoever
// takes a machine's jobs away comes through here.
func (c *Coordinator) requeueFrom(m model.Machine, note string, stopWait time.Duration) (n int, held, here []model.Job) {
	running, err := c.store.ListJobsByStates(model.StateRunning)
	if err != nil {
		return 0, nil, nil
	}
	for _, j := range running {
		switch {
		case j.Machine != m.Name || j.AttachedTo != "":
		case c.staysPut(j, m, time.Now()):
			held = append(held, j)
		case j.Here:
			here = append(here, j)
		case c.requeue(j.ID, m, note, stopWait):
			n++
		}
	}
	return n, held, here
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
// two never write the job's log or state at once, for up to stopWait. When m
// doesn't say that the run ended and may go on with it (staysAfterStop), the
// job is that run again: held there as one whose machine went out of reach
// before, or stopped again until m does say so (stopUntilEnded).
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
	j.Stopping = &old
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
		linked := c.hub.Connected(m.Name)
		if err := c.stopAttemptOn(ctx, m, old); err != nil {
			if c.isStopping() {
				return // the next coordinator takes it from here (restoreStoppedRuns)
			}
			if host, joined, _ := c.store.GetMachine(m.Name); joined {
				if stays, held := c.staysAfterStop(old, host, linked, err); stays {
					if done != nil {
						<-done // still there, it would take the end of the run for its own
					}
					c.keepRun(j, old, host, held, stopUnsure(host.Name, err))
					return
				}
			}
		}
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
		c.mu.Lock()
		if cur, ok := c.stoppingLocked(j); ok {
			cur.Stopping = nil
			_ = c.store.SaveJob(cur)
		}
		delete(c.requeueing, j.ID)
		c.mu.Unlock()
		c.triggerTick()
	}()
	return true
}

// staysAfterStop says whether run may go on on host, whose answer to its stop
// was err, and so starts nowhere else, and whether it is held there, however
// long host is away. Only host's word that the run ended frees the job at once,
// not an error, nor silence over a link that is up. When the link went under
// the stop, the job waits for it as any other does (waitForRun), unless host
// said that it goes to sleep. linked is whether it was up before.
func (c *Coordinator) staysAfterStop(run model.Job, host model.Machine, linked bool, err error) (stays, held bool) {
	switch {
	case !link.LinkFailed(err) || c.mayGoOnThere(run, host, time.Now()):
		return true, true
	case !host.ShutDownAt.IsZero():
		return false, false
	case c.hub.Connected(host.Name):
		return true, true
	}
	return linked && !host.Asleep(), false
}

// keepRun makes j, sent back to the queue, its run on host again, which didn't
// answer the stop, or only that it is unsure, and follows it as any other.
func (c *Coordinator) keepRun(j, run model.Job, host model.Machine, held bool, unsure string) {
	said := run.StopUnsure
	defer c.followRun(run)() // before the scheduling tick sees it run
	c.mu.Lock()
	delete(c.requeueing, j.ID)
	cur, ok := c.stoppingLocked(j)
	if !ok {
		c.mu.Unlock()
		return // cancelled meanwhile, which sent host a stop of its own
	}
	run, err := c.runAgainLocked(cur, held, unsure)
	c.mu.Unlock()
	if err != nil {
		return // still in the queue, and still not to be started
	}
	line := unheardStopWords(host.Name)
	if run.StopUnsure != "" {
		line = unsureStopWords(host.Name, run.StopUnsure)
	}
	if said == "" || said != run.StopUnsure {
		appendJobLog(run.LogPath, line)
		fmt.Fprintf(os.Stderr, "takt: job %s: %s\n", run.ID, line)
	}
	c.triggerTick()
	c.attachAndFinish(run, host, readAttachOffset(run.LogPath), jobCapMem(run), errRestarted)
}

// unheardStopWords says why a job that Takt was stopping stays on machine.
func unheardStopWords(machine string) string {
	return machine + " didn't answer as Takt was stopping this job, so it stays there instead of going back to the queue"
}

// stopUnsure is what machine said of a run it was told to stop and may not
// have ended, or "" when it said nothing.
func stopUnsure(machine string, err error) string {
	if err == nil || link.LinkFailed(err) {
		return ""
	}
	return strings.Join(strings.Fields(strings.TrimPrefix(err.Error(), machine+" stop: ")), " ")
}

// unsureStopWords says why a job stays on machine, which said unsure.
func unsureStopWords(machine, unsure string) string {
	return "Takt is stopping this job, but " + machine + " can't say that it ended there, so it starts nowhere else and Takt asks again (" + unsure + ")"
}

// StopAgainWait is how long Takt waits before it asks a machine again to stop
// a run that it couldn't say has ended.
var StopAgainWait = 30 * time.Second

// stopUntilEnded has m stop j's run, whose stop it answered with StopUnsure,
// until it says that the run ended. It says false when j's time is up (late),
// when m is out of reach, and when j is cancelled or stopped by another.
func (c *Coordinator) stopUntilEnded(ctx context.Context, j model.Job, m model.Machine) (ended, late bool) {
	ctx, done := c.untilLimit(ctx, j, false)
	defer done()
	for {
		for next := time.Now().Add(StopAgainWait); time.Now().Before(next); time.Sleep(50 * time.Millisecond) {
			if ctx.Err() != nil || c.isStopping() || !c.hub.Connected(m.Name) {
				return false, ctx.Err() == context.DeadlineExceeded
			}
		}
		call, cancel := context.WithTimeout(ctx, RequeueStopWait)
		err := c.stopAttemptOn(call, m, j)
		cancel()
		if err == nil {
			return true, false
		}
		j = c.noteUnsure(j, stopUnsure(m.Name, err))
	}
}

// noteUnsure records what j's machine says of its run, which it can't say has
// ended. "" changes nothing.
func (c *Coordinator) noteUnsure(j model.Job, unsure string) model.Job {
	if unsure != "" && unsure != j.StopUnsure {
		j.StopUnsure = unsure
		c.updateRun(j, func(cur *model.Job) { cur.StopUnsure = unsure })
	}
	return j
}

// restoreStoppedRuns makes the jobs that the last coordinator was still
// stopping, as it ended, their runs again: nobody knows whether the stop
// arrived, and their machines say so once they are back.
func (c *Coordinator) restoreStoppedRuns() {
	c.mu.Lock()
	defer c.mu.Unlock()
	queued, _ := c.store.ListJobsByStates(model.StateQueued)
	for _, j := range queued {
		if j.Stopping == nil {
			continue
		}
		run, err := c.runAgainLocked(j, false, "") // waitForRun says whether it is held
		if err != nil {
			fmt.Fprintf(os.Stderr, "takt: job %s: %v\n", j.ID, err)
			continue
		}
		appendJobLog(run.LogPath, "the coordinator restarted as it was stopping this job on "+run.Machine+"; Takt asks it what became of the run")
	}
}

// runAgainLocked stores j, sent back to the queue, as its last run again,
// whose stop nobody answered, or its machine with unsure.
func (c *Coordinator) runAgainLocked(j model.Job, held bool, unsure string) (model.Job, error) {
	run := lastRun(j)
	run.Held, run.StopUnheard = run.Held || held, true
	if unsure != "" {
		run.StopUnsure = unsure
	}
	return run, c.store.SaveJob(run)
}

// stoppingLocked is j, sent back to the queue, as it is stored now, and
// whether Takt is still stopping its last run.
func (c *Coordinator) stoppingLocked(j model.Job) (model.Job, bool) {
	cur, ok, _ := c.store.GetJob(j.ID)
	return cur, ok && cur.State == model.StateQueued && cur.Attempt() == j.Attempt() && cur.Stopping != nil
}

// lastRun is j, whose last run Takt is still stopping, as that run again,
// with what may have changed on the job meanwhile.
func lastRun(j model.Job) model.Job {
	run := *j.Stopping
	run.LogPath, run.SubmitterPID, run.HandedBack = j.LogPath, j.SubmitterPID, j.HandedBack
	run.QueueAt, run.QueueIn = j.QueueAt, j.QueueIn
	return run
}

// endedByStop says whether j's run, followed again since attached, ended
// with res because of a stop whose answer never arrived. A run that goes on
// for longer than a stop takes never got it.
func endedByStop(j model.Job, res worker.ExecResult, attached time.Time) bool {
	return j.StopUnheard && time.Since(attached) < RunnerLostWithin && res.OOMKills == 0 && !worker.IsCapHit(res.FailReason) &&
		(res.InfraError == worker.RunnerGone || res.InfraError == "" && res.ExitCode != 0)
}

// finishStop ends what a stop began that host never answered: j goes back to
// the queue after all. A --here job that ran is over: whether Takt or the
// job itself ended it, nobody knows, and it is never run twice unasked.
func (c *Coordinator) finishStop(j model.Job, host model.Machine, res worker.ExecResult) {
	if j.Here && !res.NoRun {
		c.handleInfraFailure(j, host, "its run on "+host.Name+" ended as Takt was stopping it", res.PeakMemMB)
		return
	}
	if j.VM == sched.VMWindows {
		c.stopWindowsVM(host, j.ID, j.Attempt()) // the host's worker knows no run of it, only its VM
	}
	c.requeue(j.ID, host, "its run on "+host.Name+" ended as Takt was stopping it; back to the queue", RequeueStopWait)
}

// onMachine says whether j may be running on the machine named name: it does,
// or Takt is still stopping its run there. A job attached to another runs
// nothing of its own, and still names the machine that one ran on at first.
func onMachine(j model.Job, name string) bool {
	return j.AttachedTo == "" && (j.Machine == name || j.Stopping != nil && j.Stopping.Machine == name)
}

// jobsOn are the jobs that may be running on the machine named name.
func (c *Coordinator) jobsOn(name string) (jobs []model.Job) {
	live, _ := c.store.ListJobsByStates(model.StateRunning, model.StateQueued)
	for _, j := range live {
		if onMachine(j, name) {
			jobs = append(jobs, j)
		}
	}
	return jobs
}

// backToQueue makes a running job queued again as if just submitted, on a
// new attempt, with no failure or retry counted.
func backToQueue(j *model.Job) {
	j.State, j.Starting, j.Held, j.LimitThere = model.StateQueued, false, false, false
	j.Machine, j.VM, j.PlaceNote = "", "", ""
	j.OnFallback, j.Stopping, j.StopUnheard, j.StopUnsure = false, nil, false, ""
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
// VM), as cancelling it does, and waits for the worker to answer. Only without
// an error did the run end: m didn't answer (link.LinkFailed), or some of the
// run may go on there. What m said before (StopUnsure) isn't logged again.
func (c *Coordinator) stopAttemptOn(ctx context.Context, m model.Machine, j model.Job) error {
	if c.stopFn != nil {
		c.stopFn(m, j.ID)
		return nil
	}
	left, err := c.remoteFor(m).StopJob(ctx, j.ID)
	if said := stopUnsure(m.Name, err); said != "" && said == j.StopUnsure {
		return err
	}
	c.noteLeftovers(m, j.ID, left, err)
	if err != nil {
		fmt.Fprintf(os.Stderr, "takt: stopping job %s on %s: %v\n", j.ID, m.Name, err)
	}
	return err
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
	Ended    []string      `json:"ended,omitempty"` // its --here jobs, which don't run again by themselves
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
	res.Running = len(c.jobsOn(m.Name))
	c.triggerTick()
	return res, nil
}

// removeDrainedLocked removes from the fleet the machines drained with
// --remove that no job of live may be running on, and returns their names: the
// caller drops their links once it lets go of c.mu. Under c.mu, where jobs are
// placed, so none lands on one in between.
func (c *Coordinator) removeDrainedLocked(machines []model.Machine, live []model.Job) []string {
	var gone []string
	// Removal takes membershipMu before c.mu. If a replacement or removal
	// is in flight, retry on the next tick instead of reversing that order.
	if !c.membershipMu.TryLock() {
		return nil
	}
	defer c.membershipMu.Unlock()
	for _, m := range machines {
		if !m.Draining() || !m.RemoveWhenDrained || slices.ContainsFunc(live, func(j model.Job) bool { return onMachine(j, m.Name) }) {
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
