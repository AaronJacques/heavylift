package coord

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// stoppingLine is what a running job's log says as Takt stops it: that it
// gets TERM, and how long it has before KILL (worker.StopGrace).
func stoppingLine(reason string) string {
	if reason == "" {
		reason = "cancelled"
	}
	return fmt.Sprintf("stopping it (%s): its processes get TERM now, and whatever is left is killed %d seconds later", reason, int(worker.StopGrace.Seconds()))
}

// noteLeftovers says in a job's log what machine m couldn't stop of it, which
// is what its answer err to the stop is, and on a line of its own what m left
// alone, unsure whether it is the job's: the job is stopped all the same. A
// stop that never arrived says nothing: m gets another once it is back.
func (c *Coordinator) noteLeftovers(m model.Machine, jobID string, unsure []string, err error) {
	if link.LinkFailed(err) || errors.Is(err, context.DeadlineExceeded) || err == nil && len(unsure) == 0 {
		return
	}
	j, ok, _ := c.store.GetJob(jobID)
	if !ok {
		return
	}
	if err != nil {
		appendJobLog(j.LogPath, "not all of this job is stopped on "+m.Name+": "+strings.TrimPrefix(err.Error(), m.Name+" stop: "))
	}
	if len(unsure) > 0 {
		appendJobLog(j.LogPath, worker.LeftRunning(m.Name, unsure))
	}
}
