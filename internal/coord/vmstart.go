package coord

import (
	"fmt"
	"os"
	"strings"
	"time"

	"takt.now/takt/internal/model"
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

// requeueForVMStart sends j back to the queue, after a pause and with no
// failure or retry counted, when its machine says that its Linux VM never
// began it: nothing of it ran, and nothing of that attempt ever will
// (worker/vmstop.go). After VMStartRequeues times it is lost. It says false
// when the run did begin, or may have.
func (c *Coordinator) requeueForVMStart(j model.Job, m model.Machine, res worker.ExecResult) bool {
	if !res.NoRun || res.InfraError == "" || res.InfraError == worker.RunnerGone || j.Here {
		return false
	}
	m = c.hostOf(m)
	said := strings.Join(strings.Fields(res.InfraError), " ")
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
	pause := VMStartPause << cur.VMStartRequeues
	why := fmt.Sprintf("back in the queue: %s's Linux VM failed to take the job, which never began; Takt starts it again in %s (%s)", m.Name, pause, said)
	if _, ok = c.updateRunLocked(j, func(cur *model.Job) {
		backToQueue(cur)
		cur.VMStartRequeues++
		cur.Reason = why
	}); !ok {
		return true
	}
	appendJobLog(j.LogPath, why)
	_ = os.Remove(attachOffsetPath(j.LogPath)) // the next attempt's output starts at 0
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

// vmLostWords says why a job whose call into its machine's Linux VM ended
// without a result isn't run again.
func vmLostWords(res worker.ExecResult) string {
	if res.MayRun {
		return "; it may still run there, so Takt doesn't start it again"
	}
	return "; it may have begun there, so Takt doesn't start it again"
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
