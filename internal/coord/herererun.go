package coord

import (
	"fmt"
	"os"
	"strings"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// notRerun is why a --here job that ended early doesn't run again.
const notRerun = "it was not rerun because --here jobs may have side effects; run it again yourself if that is safe"

// hereNotRerun is the reason a --here job that failed for an
// infrastructure reason on machine ends with, instead of running again.
func hereNotRerun(machine, reason string) string {
	if reason == worker.RunnerGone {
		return fmt.Sprintf("the job's runner on %s ended without a result (its worker restarted, or the runner was stopped); %s", machine, notRerun)
	}
	if strings.HasPrefix(reason, worker.MovedRequeue) {
		reason = worker.MovedRequeue // which goes on to say that it runs again
	}
	return fmt.Sprintf("infra failure: %s; %s", reason, notRerun)
}

// mayBeAsleep says whether m, which is out of reach, sleeps for all Takt knows:
// it said so, or is a laptop, which a Mac's lid closes without a word.
func mayBeAsleep(m model.Machine) bool { return m.Asleep() || m.Laptop }

// leaveLimitThere has only its machine end --here job j at its time limit from
// now on. The job was out of sight, and its machine may have slept with it:
// how much of its time it had, only the machine knows.
func (c *Coordinator) leaveLimitThere(j model.Job) model.Job {
	j.LimitThere = true
	c.updateRun(j, func(cur *model.Job) { cur.LimitThere = true })
	return j
}

// endHere ends --here job j, which can't go on where it runs, because of why.
// It says whether it did: not once j is over, or as good as.
func (c *Coordinator) endHere(j model.Job, why string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur, ok := c.runningLocked(j); !ok || !cur.CommandEndedAt.IsZero() {
		return false
	}
	return c.cancelLocked(j.ID, why+"; "+notRerun, "cancelled") == nil
}

// EndedWords says that the --here jobs ids were ended and stay so, "" when
// there are none.
func EndedWords(ids []string) string {
	switch len(ids) {
	case 0:
		return ""
	case 1:
		return "1 --here job was ended, and doesn't run again by itself (" + ids[0] + ")"
	}
	return fmt.Sprintf("%d --here jobs were ended, and don't run again by themselves (%s)", len(ids), strings.Join(ids, ", "))
}

// appendJobLog adds a line from Takt to the end of a job's log.
func appendJobLog(path, line string) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(f, "\ntakt: %s\n", line)
	_ = f.Close()
}
