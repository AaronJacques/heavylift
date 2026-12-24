package coord

import (
	"slices"
	"time"

	"takt.now/takt/internal/model"
)

// A queued job that nobody waits for any more, its takt run having handed it
// back (exit 75) or its laptop being away, stays queued for AbandonedAfter.
// Most often only a person can end its wait. The machine it waits for stays
// awake for it for an hour, and then sleeps: Takt wakes it for that job two
// hours after the last one left, then after four more, then eight, and gives
// it an hour each time. The whole day long it stayed awake for the job, or
// woke every hour.

// unwaitedSinceLocked says since when nobody has waited for queued job j:
// when the last one waiting left, or its submit, and not before the
// coordinator started, which can't know who waited before it. It is zero while
// someone waits, or the job's process on this machine is there.
func (c *Coordinator) unwaitedSinceLocked(j model.Job) time.Time {
	if j.SubmitterPID > 0 || len(c.waiters[j.ID]) > 0 {
		return time.Time{}
	}
	since := j.CreatedAt
	for _, t := range []time.Time{c.startedAt, c.waiterLeft[j.ID]} {
		if t.After(since) {
			since = t
		}
	}
	return since
}

// restingSinceLocked is unwaitedSinceLocked for a job that machines needn't
// stay awake for all the while, or zero: one submitted with --detach waits
// without end, and nobody was ever to wait for it.
func (c *Coordinator) restingSinceLocked(j model.Job) time.Time {
	if j.State != model.StateQueued || j.Detached || j.Submitter == "" && !j.HandedBack {
		return time.Time{}
	}
	return c.unwaitedSinceLocked(j)
}

// restsUntil says when a machine is next woken for a job that nobody has
// waited for since since. Zero is now, or that someone waits.
func restsUntil(since, now time.Time) time.Time {
	if since.IsZero() {
		return since
	}
	for start, gap := since, 2*wokenForHold; ; gap *= 2 {
		next := start.Add(gap)
		if now.Before(next) {
			if now.Sub(start) < wokenForHold {
				return time.Time{}
			}
			return next
		}
		start = next
	}
}

// worthWakingLocked is the unplaced jobs that machines are woken for, and
// stay awake for, now. One that waits only for a machine to wake (targets)
// is always among them.
func (c *Coordinator) worthWakingLocked(unplaced []model.Job, targets map[string]string, now time.Time) []model.Job {
	return slices.DeleteFunc(slices.Clone(unplaced), func(j model.Job) bool {
		return targets[j.ID] == "" && !restsUntil(c.restingSinceLocked(j), now).IsZero()
	})
}
