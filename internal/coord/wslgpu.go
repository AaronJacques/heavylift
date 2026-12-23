package coord

import (
	"slices"
	"time"

	"takt.now/takt/internal/model"
)

// requeueWithoutGPU sends running job j back to the queue, with no failure
// or retry counted: Windows machine name's Linux VM had no GPU for its
// container, and nothing of the job ran. It waits there, or runs on another
// machine, until a check passes again.
func (c *Coordinator) requeueWithoutGPU(j model.Job, name, why string) {
	// Its worker has withdrawn the offer. The machine's record says so from
	// the next probe on: until then the job would go straight back to it.
	c.mu.Lock()
	defer c.mu.Unlock()
	if m, ok, _ := c.store.GetMachine(name); ok && (m.Docker != nil || m.WithDocker != nil) {
		if m.Docker != nil {
			m.Docker.GPUCaps = nil
		} else {
			m.WithDocker.Docker.GPUCaps = nil // Docker went meanwhile, too
		}
		m.Readiness = append(slices.DeleteFunc(m.Readiness, func(r model.ReadyItem) bool { return r.What == model.ContainerGPUWhat }),
			model.ReadyItem{What: model.ContainerGPUWhat, Detail: model.ContainerGPUFailed + why,
				RetryInSec: int(model.ContainerGPURetry / time.Second)})
		_ = c.store.UpdateMachine(m)
	}
	// Its cancel or its time limit may have come first, while this waited for
	// the lock: a job that is over stays over.
	cur, ok := c.updateRunLocked(j, func(cur *model.Job) {
		backToQueue(cur)
		cur.Reason = "back in the queue: " + name + "'s Linux VM (WSL 2) had no GPU for it: " + why
	})
	if !ok {
		return
	}
	appendJobLog(cur.LogPath, cur.Reason)
	c.triggerTick()
}
