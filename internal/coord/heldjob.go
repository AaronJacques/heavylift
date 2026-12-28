package coord

import (
	"context"
	"fmt"
	"io"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// A machine that drops off without a word may still run its job. When no
// other regular machine can take the job, it is held: it stays with its
// machine and goes on once that is back, rather than run a second time on
// a fallback machine, or there from the start. So is one on a fallback
// machine, or one that was when the job started, whoever is back meanwhile.
// People are told so, and it holds whatever they set then: the machine's
// jobs off, its fallback role off, another machine's jobs on. Only
// cancelling the job gives it up.

// staysPut says whether j, running on host, stays there while Takt can't reach
// host: not when host said it was shutting down or going to sleep, which
// ended the run or stopped it, nor when another regular machine can take
// it, nor once j's command ended, which nothing would do twice. A --here
// job runs nowhere else, so it stays with a machine that sleeps, too, and one on a fallback machine always stays: the
// regular machine it stood in for is often back by then, and a laptop loses
// its network far more often than its jobs. Its link says whether host is
// within reach, not its record, which a drop reaches a moment later. Once
// held, j stays so until host is linked again and answers for it.
func (c *Coordinator) staysPut(j model.Job, host model.Machine, now time.Time) bool {
	return !c.hub.Connected(host.Name) && c.mayGoOnThere(j, host, now)
}

// mayGoOnThere is staysPut whatever host's link says.
func (c *Coordinator) mayGoOnThere(j model.Job, host model.Machine, now time.Time) bool {
	if !j.CommandEndedAt.IsZero() || !host.ShutDownAt.IsZero() {
		return false
	}
	if j.StopUnsure != "" {
		return true // asleep, too: what it couldn't end goes on once it wakes
	}
	if host.Asleep() && !j.Here {
		return false
	}
	if j.Here || j.Held || j.OnFallback || host.Fallback {
		return true
	}
	machines, err := c.fleet()
	if err != nil {
		return true
	}
	probe := []model.Job{j} // only where a box of its secrets is
	c.mu.Lock()
	c.sealedForLocked(probe)
	c.mu.Unlock()
	return !sched.RunsElsewhere(machines, host.Name, probe[0], sched.EffectiveNeeds(j, nil), now)
}

// offlineSince says since when Takt can't reach m: "win-pc is offline since
// 14:02".
func offlineSince(m model.Machine, now time.Time) string {
	since := m.OfflineSince
	if since.IsZero() {
		since = now
	}
	return m.Name + " is offline since " + sched.SinceClock(since, now)
}

// heldWords says why held job j doesn't run elsewhere, and how to end it.
func heldWords(j model.Job, host model.Machine, now time.Time) string {
	if host.Asleep() {
		return fmt.Sprintf("%s is asleep since %s; the job sleeps with it and goes on once it wakes. takt cancel %s gives it up", host.Name, sched.SinceClock(host.AsleepSince, now), j.ID)
	}
	return fmt.Sprintf("%s; the job may still run there, so Takt doesn't start it twice. takt cancel %s gives it up", offlineSince(host, now), j.ID)
}

// waitForRun waits until m, whose link dropped under j, is linked again. It
// says false when that didn't happen, and over when j is settled then: back
// in the queue to run elsewhere, with no failure or retry counted, since
// nothing it did failed (the reaper stops its run on m if m comes back), or
// lost, its time having run out while it was held. A held job that may never
// have started waits for m to say, whatever the clock says: it can neither
// run elsewhere nor be started again unasked. So does a --here job
// whose machine may sleep (leaveLimitThere).
func (c *Coordinator) waitForRun(ctx context.Context, j model.Job, m model.Machine, logFile io.Writer) (linked, over bool) {
	said, until := false, time.Now().Add(AbandonedAfter)
	j.Held = c.noteHeld(j, m)
	defer func() {
		if linked && j.Held {
			// Up for a moment, the link says nothing of the run: the next drop
			// decides afresh only once m has.
			if _, silent := c.endedUnheard(m, j); !silent {
				c.updateRun(j, func(cur *model.Job) { cur.Held = false })
			}
		}
	}()
	for wait := LinkReattachWait; !c.waitLinked(ctx, m.Name, wait); {
		if ctx.Err() != nil || c.isStopping() {
			return false, false
		}
		if c.hub.Connected(m.Name) {
			return true, false // just now
		}
		host, now := c.hostNow(m), time.Now()
		_, joined, _ := c.store.GetMachine(host.Name)
		stays := joined && c.staysPut(j, host, now)
		switch {
		case j.Starting && (stays || j.Here && joined) && now.Before(until):
		case stays && c.pastLimit(j):
			c.finishJob(j, model.StateLost, 1, 0, 0, 0, outOfTimeWords(j, host, now), "infra", host)
			return false, true
		case stays:
		case j.Here:
			return false, false // never run again by itself (handleInfraFailure says why)
		default:
			return false, c.requeue(j.ID, host, host.Name+" went offline and didn't reconnect; back to the queue to run elsewhere", LidStopWait)
		}
		if stays && !said {
			said = true
			_, _ = fmt.Fprintf(logFile, "\ntakt: %s\n", heldWords(j, host, now))
		}
		wait = LinkReattachWait
		if left := j.Deadline().Sub(c.limits.Now()); left > 0 && left < wait {
			wait = left
		}
	}
	return true, false
}

// noteHeld records in job j, whose link to m just dropped, whether it stays
// there, and returns it. From here on people are told that it does, so what
// changes meanwhile, or a new coordinator, doesn't decide it afresh.
func (c *Coordinator) noteHeld(j model.Job, m model.Machine) bool {
	if cur, ok, _ := c.store.GetJob(j.ID); ok {
		j.Held = cur.Held
	}
	held := c.staysPut(j, c.hostNow(m), time.Now())
	if held != j.Held {
		c.updateRun(j, func(cur *model.Job) { cur.Held = held })
	}
	return held
}

// hostNow is the machine m runs on (itself, unless it is a Windows job's
// VM) as it is stored now, not as it was when its job started.
func (c *Coordinator) hostNow(m model.Machine) model.Machine {
	m = c.hostOf(m)
	if cur, ok, _ := c.store.GetMachine(m.Name); ok {
		return cur
	}
	return m
}

// outOfTimeWords says why nobody knows how held job j ended: its time ran
// out while its machine was out of reach.
func outOfTimeWords(j model.Job, host model.Machine, now time.Time) string {
	return fmt.Sprintf("%s, and the job's %ds ran out meanwhile; it may have ended there, and Takt stops what is left of it once %s is back", offlineSince(host, now), j.TimeoutSec, host.Name)
}

// goneFor says whether m has been offline for longer than a running job
// waits for its link.
func goneFor(m model.Machine, now time.Time) bool {
	return !m.Online && !m.OfflineSince.IsZero() && now.Sub(m.OfflineSince) >= LinkReattachWait
}

// heldThere is a job running on m, which has been gone for so long that it
// may have fallen asleep under the job and only a wake brings it back, or nil.
// One that said it goes to sleep was sent there by a person: Takt leaves it.
func heldThere(m model.Machine, running []model.Job, now time.Time) *model.Job {
	if m.CommandPower || m.Asleep() || !goneFor(m, now) {
		return nil
	}
	for i := range running {
		if running[i].Machine == m.Name {
			return &running[i]
		}
	}
	return nil
}
