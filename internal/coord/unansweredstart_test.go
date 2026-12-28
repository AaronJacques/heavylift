package coord

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

func hereDeploy() model.Job {
	j := shippedJob()
	j.Here, j.WorkDir, j.Submitter = true, "/srv/app", "win-pc"
	return j
}

// brokenStart submits j to a fleet of f as win-pc, whose link breaks in the
// middle of its first start, once the worker took it or before. It returns
// once the link is gone.
func brokenStart(t *testing.T, f *fakeWorker, taken bool, j model.Job) (*Coordinator, model.Job) {
	t.Helper()
	var drop atomic.Pointer[context.CancelFunc]
	var broken atomic.Bool
	gone := make(chan struct{})
	breakOnce := func(ctx context.Context) error {
		if broken.Swap(true) {
			return nil
		}
		(*drop.Load())()
		<-ctx.Done()
		<-gone // while the link still closes, an answer can get through
		return errors.New("this answer never reaches the coordinator")
	}
	if taken {
		f.onStarted = func(ctx context.Context) { _ = breakOnce(ctx) }
	} else {
		f.onStart = breakOnce
	}
	c, d := fakeFleet(t, t.TempDir(), "win-pc", f)
	drop.Store(&d)
	defer close(gone)
	j, err := c.Submit(j)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the link to break in the start", 20*time.Second, func() bool { return broken.Load() && !c.hub.Connected("win-pc") })
	return c, j
}

// A link that breaks after the machine took a start, before its answer came
// back: the machine is asked, and the run it has is the job's. Nothing
// starts twice, a --here job (a deploy) least of all.
func TestAStartWhoseAnswerGotLostIsNotStartedAgain(t *testing.T) {
	for name, j := range map[string]model.Job{"shipped": shippedJob(), "here": hereDeploy()} {
		t.Run(name, func(t *testing.T) {
			f := newFakeWorker()
			c, j := brokenStart(t, f, true, j)
			f.end(j.ID+"#0", worker.ExecResult{PeakMemMB: 300})
			linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
			done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second)
			if done.PeakMemMB != 300 || done.Requeues != 0 || done.Retries != 0 || len(f.starts()) != 1 {
				t.Fatalf("started %v: %+v", f.starts(), done)
			}
			if log, _ := os.ReadFile(done.LogPath); strings.Contains(string(log), "never started") {
				t.Fatalf("log:\n%s", log)
			}
		})
	}
}

// A start that never got there goes out again once the machine said so,
// for a --here job too, however long the machine was away.
func TestAStartThatNeverArrivedGoesOutAgain(t *testing.T) {
	setFor(t, &LinkReattachWait, 2*time.Second)
	for name, tc := range map[string]struct {
		job  model.Job
		away time.Duration
	}{"shipped": {shippedJob(), 0}, "here": {hereDeploy(), 0}, "here, away for long": {hereDeploy(), 3 * time.Second}} {
		t.Run(name, func(t *testing.T) {
			f := newFakeWorker()
			c, j := brokenStart(t, f, false, tc.job)
			f.end(j.ID+"#1", worker.ExecResult{})
			if tc.away > 0 {
				time.Sleep(tc.away)
				if st, err := c.Status(); err != nil || len(st.Running) != 1 || !strings.Contains(st.Running[0].WaitReason, "asks whether it started") {
					t.Errorf("status: %+v %v", st.Running, err)
				}
			}
			linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
			done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second)
			if done.Requeues != 1 || done.LinkRequeues != 1 || done.Retries != 0 || len(f.starts()) != 1 {
				t.Fatalf("started %v: %+v", f.starts(), done)
			}
		})
	}
}

// A --here job that ran without a word when its machine restarted isn't
// one that never started, whether the coordinator's restart or a broken
// link kept the answer to its start: it ends as lost and doesn't run again.
func TestASilentHereRunIsNeverRunAgain(t *testing.T) {
	lostOnce := func(t *testing.T, c *Coordinator, f *fakeWorker, id string) {
		t.Helper()
		if got := jobIn(t, c, id, model.StateLost, 20*time.Second); len(f.starts()) != 1 || !strings.Contains(got.Reason, "not rerun") {
			t.Fatalf("started %v: %+v", f.starts(), got)
		}
	}
	restarted := func(t *testing.T, f *fakeWorker) (string, model.Job) {
		reached := make(chan struct{}, 1)
		f.onStarted = func(ctx context.Context) {
			reached <- struct{}{}
			<-ctx.Done()
		}
		stateDir, j := closeDuringStart(t, f, reached, hereDeploy())
		f.onStarted = nil
		return stateDir, j
	}
	t.Run("attached again, then its machine restarted", func(t *testing.T) {
		f := newFakeWorker()
		stateDir, j := restarted(t, f)
		c, drop := fakeFleet(t, stateDir, "win-pc", f)
		time.Sleep(200 * time.Millisecond)
		restartMachine(t, c, "win-pc", f, drop)
		lostOnce(t, c, f, j.ID)
	})
	t.Run("its machine restarted before the coordinator was back", func(t *testing.T) {
		f := newFakeWorker()
		stateDir, j := restarted(t, f)
		f.reboot()
		c, _ := fakeFleet(t, stateDir, "win-pc", f)
		lostOnce(t, c, f, j.ID)
	})
	t.Run("a broken link", func(t *testing.T) {
		f := newFakeWorker()
		c, j := brokenStart(t, f, true, hereDeploy())
		f.reboot()
		linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
		lostOnce(t, c, f, j.ID)
	})
	t.Run("a worker that can't say", func(t *testing.T) {
		f := newFakeWorker()
		f.old = true
		c, j := brokenStart(t, f, true, hereDeploy())
		f.reboot()
		linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
		lostOnce(t, c, f, j.ID)
	})
}

// A run that puts nothing out is a started one as soon as its machine says
// it has it. When that machine goes away later, a --here job ends as lost
// at its time limit instead of waiting a day to hear whether it started, and
// another job whose machine restarted counts that restart.
func TestASilentRunItsMachineHasIsStarted(t *testing.T) {
	setFor(t, &LinkReattachWait, 2*time.Second)
	begin := func(t *testing.T, job model.Job) (*Coordinator, *fakeWorker, context.CancelFunc, model.Job) {
		f := newFakeWorker()
		c, j := brokenStart(t, f, true, job)
		drop := linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
		waitFor(t, "the start to be noted", 10*time.Second, func() bool {
			got, _, _ := c.store.GetJob(j.ID)
			return got.State == model.StateRunning && !got.Starting
		})
		return c, f, drop, j
	}
	t.Run("here, its machine goes away", func(t *testing.T) {
		c, f, drop, j := begin(t, hereDeploy())
		drop()
		waitFor(t, "the link to go", 20*time.Second, func() bool { return !c.hub.Connected("win-pc") })
		passLimit(t, c, j)
		if got := jobIn(t, c, j.ID, model.StateLost, 30*time.Second); len(f.starts()) != 1 || !strings.Contains(got.Reason, "the job's 3600s ran out") {
			t.Fatalf("started %v: %+v", f.starts(), got)
		}
	})
	t.Run("shipped, its machine restarts", func(t *testing.T) {
		c, f, drop, j := begin(t, shippedJob())
		f.end(j.ID+"#1", worker.ExecResult{})
		restartMachine(t, c, "win-pc", f, drop)
		done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second)
		if log, _ := os.ReadFile(done.LogPath); done.RunnerLost != 1 || strings.Contains(string(log), "never started") {
			t.Fatalf("got %+v, log:\n%s", done, log)
		}
	})
}

// Cancelling a job as it starts breaks its start off, which is no failure
// of the link: its log doesn't say so, and nobody asks after the run.
func TestACancelDuringTheStartIsNoLinkFailure(t *testing.T) {
	f := newFakeWorker()
	reached := make(chan struct{}, 1)
	f.onStart = func(ctx context.Context) error {
		reached <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}
	c, _ := fakeFleet(t, t.TempDir(), "win-pc", f)
	j, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	<-reached
	if err := c.Cancel(j.ID, "cancelled by user"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the run to be let go", 20*time.Second, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.runDone) == 0
	})
	if log, _ := os.ReadFile(j.LogPath); strings.Contains(string(log), "the link to") {
		t.Fatalf("log:\n%s", log)
	}
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateCancelled {
		t.Fatalf("got %+v", got)
	}
}

// cancelOnWrite cancels a job as its run writes to its log.
type cancelOnWrite struct {
	t  *testing.T
	c  *Coordinator
	id string
}

func (w cancelOnWrite) Write(p []byte) (int, error) {
	if err := w.c.Cancel(w.id, "cancelled by user"); err != nil {
		w.t.Error(err)
	}
	return len(p), nil
}

// A cancel that comes while a run notes something on its job stands: the
// run doesn't put the job back as it knew it.
func TestACancelIsNotUndoneByTheRunItEnds(t *testing.T) {
	begin := func(t *testing.T) (*Coordinator, model.Job) {
		c := submitCoordinator(t)
		j := shippedJob()
		j.ID, j.State, j.Machine = "20261201-190411-d0c5fd09", model.StateRunning, "win-pc"
		j.LogPath = filepath.Join(c.logsDir, j.ID+".log")
		if err := c.store.SaveJob(j); err != nil {
			t.Fatal(err)
		}
		return c, j
	}
	check := func(t *testing.T, c *Coordinator, j model.Job) {
		t.Helper()
		if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateCancelled {
			t.Fatalf("the cancelled job is %s: %s", got.State, got.Reason)
		}
	}
	t.Run("its link fails at the start", func(t *testing.T) {
		c, j := begin(t)
		c.requeueForLink(j, model.Machine{Name: "win-pc"}, cancelOnWrite{t, c, j.ID}, errors.New("cut"))
		check(t, c, j)
	})
	t.Run("its size is noted", func(t *testing.T) {
		c, j := begin(t)
		if err := c.Cancel(j.ID, "cancelled by user"); err != nil {
			t.Fatal(err)
		}
		c.updateRun(j, func(cur *model.Job) { cur.ShipSec = 1 })
		check(t, c, j)
	})
}
