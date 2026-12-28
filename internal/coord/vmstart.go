package coord

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/worker"
)

// VMStartRequeues caps how often a job goes back to the queue because its
// machine's Linux VM never began it.
const VMStartRequeues = 5

// VMStartPause is how long such a job waits before it starts again, and twice
// as long each time after that.
var VMStartPause = 10 * time.Second

// GoodbyeWait is how long a machine's word that it shuts down may come after
// its link has gone.
var GoodbyeWait = 5 * time.Second

// requeueForVMStart sends j back to the queue, with no failure or retry
// counted, when its machine says that its Linux VM never began it: nothing of
// it ran, and nothing of that attempt ever will (worker/vmstop.go). It starts
// again after a pause, on m too, whose VM may have failed for a moment only.
//
// m is avoided for a while when another machine has room for the job now, or
// when m failed it twice in a row: its VM may be broken for good. A machine that
// hasn't failed the job gets it without a pause. Once all have, they take turns.
//
// After VMStartRequeues times the job is lost. It says false when the run did
// begin, or may have.
func (c *Coordinator) requeueForVMStart(j model.Job, m model.Machine, res worker.ExecResult) bool {
	if !res.NoRun || res.InfraError == "" || res.InfraError == worker.RunnerGone || j.Here {
		return false
	}
	m = c.hostOf(m)
	said := strings.Join(strings.Fields(res.InfraError), " ")
	others, untried := c.othersFor(j, m), true
	if len(others) == 0 {
		all := j
		all.TriedMachines = nil
		others, untried = c.othersFor(all, m), false
	}
	avoid := len(others) > 0 && (j.VMStartFailed == m.Name || c.roomOn(others, j))
	c.mu.Lock()
	cur, ok := c.runningLocked(j)
	if !ok {
		c.mu.Unlock()
		return true // over, or already back in the queue
	}
	if cur.VMStartRequeues >= VMStartRequeues {
		c.mu.Unlock()
		why := fmt.Sprintf("its Linux VM failed %d times to take the job; it never began (last, on %s: %s)", cur.VMStartRequeues+1, m.Name, said)
		appendJobLog(j.LogPath, why)
		c.finishJob(j, model.StateLost, 1, 0, 0, 0, why, "infra", m)
		return true
	}
	defer c.mu.Unlock()
	pause, now := VMStartPause<<cur.VMStartRequeues, time.Now()
	next, tried := fmt.Sprintf("Takt starts it again in %s", pause), []string{m.Name}
	switch {
	case avoid && untried:
		next, tried, pause = "another machine can run it", append(slices.Clone(cur.TriedMachines), m.Name), 0
	case avoid:
		next = fmt.Sprintf("another machine gets it again in %s", pause)
	}
	why := fmt.Sprintf("back in the queue: %s's Linux VM failed to take the job, which never began; %s (%s)", m.Name, next, said)
	if _, ok = c.updateRunLocked(j, func(cur *model.Job) {
		backToQueue(cur)
		cur.VMStartRequeues++
		cur.VMStartFailed, cur.Reason = m.Name, why
		if avoid {
			cur.TriedMachines, cur.TriedAt = tried, now
		}
	}); !ok {
		return true
	}
	appendJobLog(j.LogPath, why)
	_ = os.Remove(attachOffsetPath(j.LogPath)) // the next attempt's output starts at 0
	if pause == 0 {
		c.triggerTick()
		return true
	}
	// Held only here: cancelled meanwhile, the job is over and stays so, and a
	// new coordinator starts it at once.
	c.requeueing[j.ID] = why
	time.AfterFunc(pause, func() {
		c.mu.Lock()
		delete(c.requeueing, j.ID)
		c.mu.Unlock()
		c.triggerTick()
	})
	return true
}

// roomOn says whether one of machines has room for j now.
func (c *Coordinator) roomOn(machines []model.Machine, j model.Job) bool {
	running, err := c.store.ListJobsByStates(model.StateRunning)
	if err != nil {
		return false
	}
	history, _ := c.store.LoadHistoryStats()
	now := time.Now()
	used, n := sched.UsageOf(machines, running, history, now), sched.EffectiveNeeds(j, history)
	j.TriedMachines = nil // machines are those that may take it
	return slices.ContainsFunc(machines, func(m model.Machine) bool {
		return sched.Refuse(m, used[m.Name], j, n, now) == sched.Refusal{}
	})
}

// saidGoodbye says whether m, whose link has gone, said that it shuts down:
// its Linux VM, and all that ran there, goes with it.
func (c *Coordinator) saidGoodbye(m model.Machine) bool {
	for end := time.Now().Add(GoodbyeWait); ; time.Sleep(50 * time.Millisecond) {
		if !c.hostNow(m).ShutDownAt.IsZero() {
			return true
		}
		if c.isStopping() || time.Now().After(end) {
			return false
		}
	}
}
