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

// apply writes what MoveInQueue returned back into jobs, as the store does.
func apply(jobs, moved []model.Job) {
	for _, m := range moved {
		for i := range jobs {
			if jobs[i].ID == m.ID {
				jobs[i] = m
			}
		}
	}
}

// A job moves one place at a time, within the class it queues in now, and
// only the two that trade places change.
func TestMoveInQueue(t *testing.T) {
	now := time.Now()
	jobs := []model.Job{
		queuedJob("aged", model.PriorityExplore, time.Hour, now), // queues as P1
		queuedJob("a", model.PriorityCheck, 3*time.Minute, now),
		queuedJob("b", model.PriorityCheck, 2*time.Minute, now),
		queuedJob("c", model.PriorityCheck, time.Minute, now),
		queuedJob("explore", model.PriorityExplore, 5*time.Minute, now),
		queuedJob("ship", model.PriorityShip, 0, now),
	}
	shares := queuedJob("shares-b", model.PriorityCheck, 150*time.Second, now)
	shares.AttachedTo = "b"
	jobs = append(jobs, shares)
	order := func() []string {
		at := slices.DeleteFunc(slices.Clone(jobs), func(j model.Job) bool { return j.AttachedTo != "" })
		SortQueue(at, now)
		return ids(at)
	}
	for _, step := range []struct {
		id    string
		up    bool
		moved int
		want  []string
	}{
		{"b", true, 2, []string{"ship", "aged", "b", "a", "c", "explore"}}, // past the one attached to it
		{"b", true, 2, []string{"ship", "b", "aged", "a", "c", "explore"}}, // past an aged job of a lower class
		{"b", true, 0, []string{"ship", "b", "aged", "a", "c", "explore"}}, // the edge
		{"c", false, 0, []string{"ship", "b", "aged", "a", "c", "explore"}},
		{"explore", true, 0, []string{"ship", "b", "aged", "a", "c", "explore"}},
		{"aged", false, 2, []string{"ship", "b", "a", "aged", "c", "explore"}},
		{"shares-b", true, 0, []string{"ship", "b", "a", "aged", "c", "explore"}},
		{"gone", true, 0, []string{"ship", "b", "a", "aged", "c", "explore"}},
	} {
		moved := MoveInQueue(jobs, step.id, step.up, now)
		apply(jobs, moved)
		if got := order(); len(moved) != step.moved || !slices.Equal(got, step.want) {
			t.Fatalf("%s (up: %v) moved %v: %v, want %v", step.id, step.up, ids(moved), got, step.want)
		}
	}
	if p := jobs[2]; !p.CreatedAt.Equal(now.Add(-2 * time.Minute)) {
		t.Fatalf("moving a job changed its age: %+v", p)
	}
	// One submitted now goes last.
	if jobs = append(jobs, queuedJob("new", model.PriorityCheck, 0, now)); order()[5] != "new" {
		t.Fatalf("a new job isn't last in its class: %v", order())
	}
}

// Jobs that share a place, as when a move was cut short between its two
// writes, still move one at a time.
func TestMoveInQueueUntiesPlaces(t *testing.T) {
	now := time.Now()
	at := now.Add(-time.Minute)
	var jobs []model.Job
	for i, id := range []string{"a", "b", "c", "d"} {
		j := queuedJob(id, model.PriorityCheck, time.Duration(10-i)*time.Minute, now)
		j.QueueAt = at
		jobs = append(jobs, j)
	}
	apply(jobs, MoveInQueue(jobs, "c", true, now))
	SortQueue(jobs, now)
	if got, want := ids(jobs), []string{"a", "c", "b", "d"}; !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
	apply(jobs, MoveInQueue(jobs, "a", false, now))
	SortQueue(jobs, now)
	if got, want := ids(jobs), []string{"c", "a", "b", "d"}; !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
}

func TestMarkMoves(t *testing.T) {
	now := time.Now()
	jobs := []model.Job{
		queuedJob("ship", model.PriorityShip, 0, now),
		queuedJob("a", model.PriorityCheck, 3*time.Minute, now),
		queuedJob("shares-a", model.PriorityCheck, 2*time.Minute, now),
		queuedJob("b", model.PriorityCheck, time.Minute, now),
	}
	jobs[2].AttachedTo = "a"
	MarkMoves(jobs, now)
	for i, want := range [][2]string{{"", ""}, {"", "b"}, {"", ""}, {"a", ""}} {
		if got := [2]string{jobs[i].MoveUp, jobs[i].MoveDown}; got != want {
			t.Errorf("%s moves past %q, want %q", jobs[i].ID, got, want)
		}
	}
}

// First in the queue or last, a job comes to a fallback machine at the same
// moment: its place says nothing about where it may run.
func TestAPlaceInTheQueueOpensNoFallback(t *testing.T) {
	now := time.Now()
	winPC, laptop := fallbackFleet()
	for name, tc := range map[string]struct {
		since time.Duration // win-pc is offline
		on    string
	}{"not yet": {time.Minute, ""}, "then": {FallbackAfter, "laptop"}} {
		for _, first := range []bool{true, false} {
			job := queuedJob("moved", model.PriorityCheck, time.Hour, now)
			job.Container = &model.Container{Image: "debian"}
			other := job
			other.ID = "other"
			job.QueueAt = now
			if first {
				job.QueueAt = now.Add(-24 * time.Hour)
			}
			on := map[string]string{}
			for _, a := range Plan(Snapshot{Now: now, Machines: []model.Machine{away(winPC, now.Add(-tc.since)), laptop}, Queued: []model.Job{job, other}}) {
				if a.Kind == ActionStart {
					on[a.JobID] = a.Machine
				}
			}
			if on["moved"] != tc.on || on["other"] != tc.on {
				t.Errorf("%s, first %v: started on %v, want %q", name, first, on, tc.on)
			}
		}
	}
}
