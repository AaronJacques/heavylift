package coord

import (
	"time"

	"takt.now/takt/internal/sched"
)

// noteMemShortLocked keeps since when each queued job in snap has found too
// little memory without a break, and puts it on the jobs, which the scheduler
// clamps once that has lasted (sched.ClampAfter). A job that finds enough, or
// isn't in the queue, is forgotten and counts afresh.
func (c *Coordinator) noteMemShortLocked(snap sched.Snapshot) {
	short := sched.MemShort(snap)
	since := make(map[string]time.Time, len(short))
	for i, j := range snap.Queued {
		at := c.memShortSinceLocked(j.ID, snap.Now)
		snap.Queued[i].MemShortSince = at
		if short[j.ID] {
			since[j.ID] = at
		}
	}
	c.memShort = since
}

// memShortSinceLocked is since when queued job id has found too little memory:
// from now on, when the last tick didn't find it short.
func (c *Coordinator) memShortSinceLocked(id string, now time.Time) time.Time {
	if at, ok := c.memShort[id]; ok {
		return at
	}
	return now
}
