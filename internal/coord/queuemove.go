package coord

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// Someone may move a queued job past its neighbour, in the class both queue
// in. The class stays with whoever submitted the job, and where it may run
// with the planner. Only a trusted machine moves jobs, its own included:
// moving one up holds another back.

type moveRequest struct {
	Direction string `json:"direction"`
	Past      string `json:"past,omitempty"`
}

// MoveResult is a job's move in the queue: past which one it went.
type MoveResult struct {
	ID        string `json:"id"`
	Direction string `json:"direction"` // up or down
	Past      string `json:"past"`
}

// MoveJob moves queued job id one place up or down. past is the neighbour the
// person who asked saw there: when it is another by now, nothing moves. ""
// takes whichever it is.
func (c *Client) MoveJob(ctx context.Context, id, direction, past string) (MoveResult, error) {
	var out MoveResult
	err := c.doJSON(ctx, "POST", "/jobs/"+url.PathEscape(id)+"/move", moveRequest{direction, past}, &out)
	return out, err
}

func (c *Coordinator) serveMove(w http.ResponseWriter, r *http.Request) {
	var in moveRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	res, err := c.MoveJob(r.PathValue("id"), in.Direction, in.Past)
	writeJSON(w, res, err)
}

// MoveJob is Client.MoveJob on the coordinator.
func (c *Coordinator) MoveJob(id, direction, past string) (MoveResult, error) {
	if direction != "up" && direction != "down" {
		return MoveResult{}, &statusError{http.StatusBadRequest, fmt.Sprintf("move a job up or down, not %q", direction)}
	}
	c.mu.Lock()
	res, err := c.moveJobLocked(id, direction, past)
	c.mu.Unlock()
	if err == nil {
		fmt.Fprintf(os.Stderr, "takt: job %s moved %s in the queue, past %s\n", id, direction, res.Past)
		c.triggerTick()
	}
	return res, err
}

func (c *Coordinator) moveJobLocked(id, direction, past string) (MoveResult, error) {
	refuse := func(status int, format string, args ...any) (MoveResult, error) {
		return MoveResult{}, &statusError{status, fmt.Sprintf(format, args...)}
	}
	j, ok, err := c.store.GetJob(id)
	switch {
	case err != nil:
		return MoveResult{}, err
	case !ok:
		return refuse(http.StatusNotFound, "job %s not found", id)
	case j.State != model.StateQueued:
		return refuse(http.StatusConflict, "job %s is no longer queued (%s)", id, j.State)
	case j.AttachedTo != "":
		return refuse(http.StatusConflict, "job %s shares the run of job %s, so it has no place of its own: move that one", id, j.AttachedTo)
	}
	queued, err := c.store.ListJobsByStates(model.StateQueued)
	if err != nil {
		return MoveResult{}, err
	}
	now := time.Now()
	shown := slices.Clone(queued) // as status shows it
	sched.SortQueue(shown, now)
	sched.MarkMoves(shown, now)
	it := shown[slices.IndexFunc(shown, func(o model.Job) bool { return o.ID == id })]
	neighbour := it.MoveUp
	if direction == "down" {
		neighbour = it.MoveDown
	}
	if past != "" && past != neighbour {
		i := slices.IndexFunc(queued, func(o model.Job) bool { return o.ID == past && o.AttachedTo == "" })
		if i < 0 || sched.QueueClass(queued[i], now) == sched.QueueClass(j, now) {
			return refuse(http.StatusConflict, "the queue changed, look again: job %s isn't next to job %s that way", past, id)
		}
		neighbour = "" // of another class
	}
	if neighbour == "" {
		return refuse(http.StatusConflict, "a job can only move within its priority class: nothing else in %s is %s job %s", sched.QueueClass(j, now), map[string]string{"up": "ahead of", "down": "behind"}[direction], id)
	}
	// Each place is written on its own. Cut short, two jobs share one, and
	// the older goes first until someone moves them again.
	for _, m := range sched.MoveInQueue(queued, id, direction == "up", now) {
		if err := c.store.SaveJob(m); err != nil {
			return MoveResult{}, err
		}
	}
	return MoveResult{ID: id, Direction: direction, Past: neighbour}, nil
}
