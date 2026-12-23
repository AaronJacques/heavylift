package coord

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// waitAndLeave waits on job id as a takt run elsewhere does, and drops off.
func waitAndLeave(t *testing.T, c *Coordinator, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.Wait(ctx, id); err == nil {
		t.Fatal("the job ended")
	}
}

// aged is a coordinator that has run for age, with a job a takt run on
// laptop waited for since then.
func aged(t *testing.T, age time.Duration) (*Coordinator, model.Job) {
	t.Helper()
	c := submitCoordinator(t)
	c.startedAt = time.Now().Add(-age)
	code, j, text := postSubmit(t, c, "laptop", model.Job{Command: "true", Here: true, WorkDir: "/srv/app"})
	if code != 200 {
		t.Fatal(text)
	}
	j, _, _ = c.store.GetJob(j.ID)
	j.CreatedAt = time.Now().Add(-age)
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	return c, j
}

// A laptop that sleeps while its job waits in the queue doesn't lose it:
// the job keeps its place, starts once there is room, and its result is
// there when the laptop asks again.
func TestAQueuedJobOutlivesItsSleepingSubmitter(t *testing.T) {
	c, j := aged(t, time.Hour)
	waitAndLeave(t, c, j.ID)
	c.scheduleTick()
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateQueued {
		t.Fatalf("its submitter left, and the job is %s: %s", got.State, got.Reason)
	}
	f := newFakeWorker()
	c.probeFn = linuxProbe
	linkWorkerCalls(t, c, "laptop", false, f.calls("laptop"))
	c.scheduleTick()
	jobIn(t, c, j.ID, model.StateRunning, 10*time.Second)
	f.end(j.ID+"#0", worker.ExecResult{})
	jobIn(t, c, j.ID, model.StateDone, 10*time.Second)
}

// A job nobody comes back for doesn't wait forever. The time counts from
// when the last one waiting for it left, not from when it was submitted.
func TestAnAbandonedQueuedJobEndsAfterItsGrace(t *testing.T) {
	c, j := aged(t, 30*24*time.Hour)
	waitAndLeave(t, c, j.ID)
	left := func(ago time.Duration) {
		c.mu.Lock()
		c.waiterLeft[j.ID] = time.Now().Add(-ago)
		c.mu.Unlock()
		c.scheduleTick()
	}
	left(AbandonedAfter - time.Minute)
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateQueued {
		t.Fatalf("within its grace the job is %s: %s", got.State, got.Reason)
	}

	// Someone waiting for it again keeps it, however long ago the last left.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _, _ = c.Wait(ctx, j.ID) }()
	waitFor(t, "the wait to begin", 5*time.Second, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.waiters[j.ID]) == 1
	})
	left(2 * AbandonedAfter)
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateQueued {
		t.Fatalf("someone waits for it, and the job is %s: %s", got.State, got.Reason)
	}
	cancel()
	waitFor(t, "the wait to end", 5*time.Second, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.waiters[j.ID]) == 0
	})

	left(AbandonedAfter + time.Minute)
	got, _, _ := c.store.GetJob(j.ID)
	if got.State != model.StateCancelled || got.WasteCause != "cancelled" || got.Reason != ReasonAbandoned {
		t.Fatalf("a day later the job is %s: %s", got.State, got.Reason)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.waiterLeft) != 0 {
		t.Errorf("it is still remembered: %v", c.waiterLeft)
	}
}

// A takt run that stops waiting for a job only a person can start (exit 75)
// detaches it first: the job keeps its place though the command ended, on
// the coordinator's own machine too.
func TestADetachedJobOutlivesTheRunThatGaveItBack(t *testing.T) {
	gone := exec.Command(os.Args[0], "-test.run=^$")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	for name, detach := range map[string]bool{"detached": true, "not": false} {
		t.Run(name, func(t *testing.T) {
			c := submitCoordinator(t)
			m, _ := linuxProbe(context.Background(), model.Machine{Name: "coordinator", Coordinator: true})
			m.Online, m.PausedSince = true, time.Now() // jobs off: only a person turns them on again
			if err := c.store.UpsertMachine(m); err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(c.routes())
			t.Cleanup(srv.Close)
			cl := clientOf(srv)
			j, err := cl.Submit(context.Background(), model.Job{Command: "true", Here: true, WorkDir: "/srv/app", SubmitterPID: gone.Process.Pid})
			if err != nil {
				t.Fatal(err)
			}
			if detach {
				if err := cl.Detach(context.Background(), j.ID); err != nil {
					t.Fatal(err)
				}
			}
			c.scheduleTick()
			got, _, _ := c.store.GetJob(j.ID)
			if want := map[bool]model.JobState{true: model.StateQueued, false: model.StateCancelled}[detach]; got.State != want {
				t.Fatalf("its takt run ended, and the job is %s: %s", got.State, got.Reason)
			}
		})
	}
	c := submitCoordinator(t)
	if err := c.Detach("20261201-190411-d0c5fd09"); err == nil {
		t.Error("detached a job there isn't")
	}
}
