package coord

import (
	"slices"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// Status lists the queue as the planner takes it. It went by the class a job
// was submitted in, so a P2 job that had aged into P1 showed last and ran
// first.
func TestStatusShowsThePlannersQueue(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	now := time.Now()
	for id, j := range map[string]model.Job{
		"check":   {Priority: model.PriorityCheck, CreatedAt: now.Add(-time.Minute)},
		"explore": {Priority: model.PriorityExplore, CreatedAt: now.Add(-2 * time.Minute)},
		"aged":    {Priority: model.PriorityExplore, CreatedAt: now.Add(-sched.AgeAfter - time.Minute)},
	} {
		j.ID, j.State, j.Detached = id, model.StateQueued, true
		if err := c.store.SaveJob(j); err != nil {
			t.Fatal(err)
		}
	}
	st, err := c.Status()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, j := range st.Queued {
		got = append(got, j.ID)
	}
	if want := []string{"aged", "check", "explore"}; !slices.Equal(got, want) {
		t.Fatalf("status shows %v, want %v", got, want)
	}
	if !st.JobActions {
		t.Fatal("a panel can't tell that this coordinator moves jobs")
	}
}
