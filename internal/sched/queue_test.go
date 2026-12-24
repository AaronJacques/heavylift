package sched

import (
	"slices"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

func ids(jobs []model.Job) (out []string) {
	for _, j := range jobs {
		out = append(out, j.ID)
	}
	return out
}

func queuedJob(id string, p model.Priority, age time.Duration, now time.Time) model.Job {
	return model.Job{ID: id, Priority: p, State: model.StateQueued, CreatedAt: now.Add(-age), Needs: model.Needs{Cores: 1, MemMB: 512}}
}

// The class a job queues in decides first, an aged one's being one higher but
// never P0, then its age. The planner starts jobs in just this order.
func TestSortQueueIsThePlannersOrder(t *testing.T) {
	now := time.Now()
	jobs := []model.Job{
		queuedJob("idle", model.PriorityIdle, time.Hour, now),            // queues as P2
		queuedJob("explore", model.PriorityExplore, 29*time.Minute, now), // not yet aged
		queuedJob("check", model.PriorityCheck, time.Minute, now),
		queuedJob("aged", model.PriorityExplore, AgeAfter, now), // queues as P1
		queuedJob("old-check", model.PriorityCheck, 24*time.Hour, now),
		queuedJob("landing", model.PriorityShip, 0, now),
		queuedJob("twin-b", model.PriorityCheck, time.Second, now),
		queuedJob("twin-a", model.PriorityCheck, time.Second, now),
	}
	want := []string{"landing", "old-check", "aged", "check", "twin-a", "twin-b", "idle", "explore"}
	box := model.Machine{Name: "box", OS: "linux", Cores: 32, MemTotalMB: 65536, MemAvailMB: 60000, Online: true}
	var started []string
	for _, a := range Plan(Snapshot{Now: now, Machines: []model.Machine{box}, Queued: jobs}) {
		if a.Kind == ActionStart {
			started = append(started, a.JobID)
		}
	}
	if !slices.Equal(started, want) {
		t.Errorf("the planner started %v, want %v", started, want)
	}
	if jobs[0].ID != "idle" {
		t.Error("the planner reordered its snapshot")
	}
	SortQueue(jobs, now)
	if got := ids(jobs); !slices.Equal(got, want) {
		t.Errorf("sorted %v, want %v", got, want)
	}
}
