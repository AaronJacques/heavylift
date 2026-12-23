package coord

import (
	"context"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// A machine that dials in (back from sleep, say) is swept at once: a run
// it kept for a job since moved elsewhere or cancelled stops then, not at
// the next sweep.
func TestAMachineIsReapedAsSoonAsItConnects(t *testing.T) {
	swept := make(chan []string, 4)
	c, err := New(Config{
		StateDir:     t.TempDir(),
		ReapInterval: time.Hour, // on, with no sweep of its own during the test
		ReapFn: func(ctx context.Context, m model.Machine, keep []string, grace time.Duration) ([]string, error) {
			if m.Name == "laptop" {
				swept <- append([]string(nil), keep...)
			}
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.probeFn = idleProbe
	now := time.Now()
	for _, j := range []model.Job{
		{ID: "20261203-225000-aaaaaaaa", State: model.StateRunning, Machine: "laptop"},
		{ID: "20261203-225000-bbbbbbbb", State: model.StateCancelled, Machine: "laptop"},
		{ID: "20261203-225000-cccccccc", State: model.StateQueued, Requeues: 1}, // moved off it while it slept
	} {
		j.Command, j.Priority, j.CreatedAt = "true", model.PriorityCheck, now
		if err := c.store.SaveJob(j); err != nil {
			t.Fatal(err)
		}
	}
	linkWorker(t, c, "laptop", false)
	select {
	case keep := <-swept:
		if strings.Join(keep, ",") != "20261203-225000-aaaaaaaa-r0" {
			t.Fatalf("laptop keep list: %v", keep)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("laptop wasn't swept when it connected")
	}
}

// A job cancelled, or lost, while its machine was away stops as soon as
// that machine is back, however young its run is: the sweep spares a young
// one, which then held the machine's memory for minutes beside the next job.
// A job that goes on, or that ended by itself and left a daemon, is let be.
func TestARunCancelledWhileItsMachineWasAwayStopsOnReconnect(t *testing.T) {
	winPC := newFakeWorker()
	c, drop := fakeFleet(t, t.TempDir(), "win-pc", winPC)
	submit := func(command string) model.Job {
		t.Helper()
		job := shippedJob()
		job.Command = command
		j, err := c.Submit(job)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	done := submit("daemon")
	startedTimes(t, winPC, 1)
	winPC.end(done.ID+"#0", worker.ExecResult{})
	jobIn(t, c, done.ID, model.StateDone, 20*time.Second)
	cancelled, kept := submit("cancelled"), submit("kept")
	startedTimes(t, winPC, 3)
	drop()
	waitFor(t, "win-pc's link to drop", 20*time.Second, func() bool { return !c.hub.Connected("win-pc") })
	if err := c.Cancel(cancelled.ID, "a test"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // the stop that can't reach it
	if s := winPC.stops(); len(s) != 0 {
		t.Fatalf("stopped %v over no link", s)
	}
	linkWorkerCalls(t, c, "win-pc", false, winPC.calls("win-pc"))
	waitFor(t, "the cancelled run to be stopped", 5*time.Second, func() bool { return len(winPC.stops()) > 0 })
	time.Sleep(300 * time.Millisecond)
	if s := winPC.stops(); len(s) != 1 || s[0] != cancelled.ID {
		t.Fatalf("stopped %v, want only %s", s, cancelled.ID)
	}
	winPC.end(kept.ID+"#0", worker.ExecResult{})
	jobIn(t, c, kept.ID, model.StateDone, 20*time.Second)
}
