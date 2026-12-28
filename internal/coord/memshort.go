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
	short, forVM := sched.MemShort(snap), sched.MemShortWithoutVM(snap)
	since, vmSince := make(map[string]time.Time, len(short)), make(map[string]time.Time, len(forVM))
	for i, j := range snap.Queued {
		at := c.memShortSinceLocked(j.ID, snap.Now)
		snap.Queued[i].MemShortSince = at
		if short[j.ID] {
			since[j.ID] = at
		}
		// However often the VM starts and stops meanwhile, this goes on: no job
		// waits for its memory longer than sched.VMMemoryWait.
		if forVM[j.ID] {
			if at = c.vmMemory[j.ID]; at.IsZero() {
				at = snap.Now
			}
			snap.Queued[i].VMMemorySince, vmSince[j.ID] = at, at
		}
	}
	c.memShort, c.vmMemory = since, vmSince
}

// memShortSinceLocked is since when queued job id has found too little memory:
// from now on, when the last tick didn't find it short.
func (c *Coordinator) memShortSinceLocked(id string, now time.Time) time.Time {
	if at, ok := c.memShort[id]; ok {
		return at
	}
	return now
}
