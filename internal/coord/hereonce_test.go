package coord

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// hereFleet is laptop, the only machine, running a --here job with a time
// limit of limit seconds, and the coordinator's state in dir.
func hereFleet(t *testing.T, dir string, limit int) (c *Coordinator, laptop *fakeWorker, drop func(), j model.Job) {
	t.Helper()
	shortReattachWait(t)
	laptop = newFakeWorker()
	c, cut := fakeFleet(t, dir, "laptop", laptop)
	j, err := c.Submit(model.Job{Command: "true", Here: true, WorkDir: t.TempDir(), Submitter: "laptop", Detached: true,
		TimeoutSec: limit, Needs: model.Needs{Cores: 1, MemMB: 128}})
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, laptop, 1)
	return c, laptop, cut, jobIn(t, c, j.ID, model.StateRunning, 20*time.Second)
}

// A --here job sleeps with its machine: a closed lid or a suspend neither
// sends it back to the queue, which would run it a second time, nor ends it,
// not even when its time limit passes meanwhile. It goes on once its machine
// wakes.
func TestAHereJobSleepsWithItsMachine(t *testing.T) {
	for name, sleep := range map[string]func(c *Coordinator, asleep bool){
		"lid closed":       func(c *Coordinator, asleep bool) { c.setLid("laptop", asleep, time.Now()) },
		"suspended":        func(c *Coordinator, asleep bool) { c.setAsleep("laptop", asleep, time.Now()) },
		"without a word":   func(*Coordinator, bool) {}, // as a Mac laptop
		"while restarting": nil,                         // the coordinator restarts, and its machine sleeps
	} {
		t.Run(name, func(t *testing.T) {
			if sleep == nil {
				sleep = func(c *Coordinator, asleep bool) { c.setAsleep("laptop", asleep, time.Now()) }
			}
			const limit = 3
			dir := t.TempDir()
			c, laptop, drop, j := hereFleet(t, dir, limit)
			change(t, c, "laptop", func(m *model.Machine) { m.Laptop = name == "without a word" })
			sleep(c, true)
			if now, _, _ := c.store.GetJob(j.ID); now.State != model.StateRunning || now.Requeues != 0 {
				t.Fatalf("right after: %+v", now)
			}
			drop()
			if name != "without a word" {
				waitFor(t, "status to say the job sleeps", 20*time.Second, func() bool {
					st, err := c.Status()
					return err == nil && len(st.Running) == 1 && strings.Contains(st.Running[0].WaitReason, "the job sleeps with it")
				})
			}
			if name == "while restarting" {
				c.Close()
				c = aloneCoordinator(t, dir)
			}
			time.Sleep(time.Until(j.StartedAt.Add((limit + 1) * time.Second))) // the limit passes
			if now, _, _ := c.store.GetJob(j.ID); now.State != model.StateRunning {
				t.Fatalf("asleep past its limit: %s, %q", now.State, now.Reason)
			}
			linkWorkerCalls(t, c, "laptop", false, laptop.calls("laptop"))
			sleep(c, false)
			time.Sleep(3 * LinkReattachWait)
			if now, _, _ := c.store.GetJob(j.ID); now.State != model.StateRunning {
				t.Fatalf("awake again: %s, %q", now.State, now.Reason)
			}
			laptop.end(j.ID+"#0", worker.ExecResult{})
			if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.Requeues != 0 || done.Retries != 0 {
				t.Fatalf("got %+v", done)
			}
			if s := laptop.starts(); len(s) != 1 || len(laptop.stops()) != 0 {
				t.Fatalf("started %v, stopped %v", s, laptop.stops())
			}
		})
	}
}

// Its machine still ends it at its time limit, of which it had its share
// before and after the sleep.
func TestAHereJobThatSleptEndsAtItsLimitThere(t *testing.T) {
	c, laptop, drop, j := hereFleet(t, t.TempDir(), 3600)
	c.setAsleep("laptop", true, time.Now())
	drop()
	waitFor(t, "the limit to be the laptop's to keep", 20*time.Second, func() bool {
		cur, _, _ := c.store.GetJob(j.ID)
		return cur.LimitThere
	})
	linkWorkerCalls(t, c, "laptop", false, laptop.calls("laptop"))
	laptop.end(j.ID+"#0", worker.ExecResult{ExitCode: 124, InfraError: worker.TimedOut})
	if got := jobIn(t, c, j.ID, model.StateFailed, 20*time.Second); got.Reason != "timeout after 3600s" {
		t.Fatalf("got %+v", got)
	}
}

// A person put its machine to sleep: Takt doesn't wake it for the job.
func TestAHereJobDoesntWakeItsMachine(t *testing.T) {
	c, _, woke := powerCoord(t)
	winPC, _ := fallbackMachines(t, c)
	winPC.AsleepSince, winPC.OfflineSince = time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)
	if err := c.store.UpsertMachine(winPC); err != nil {
		t.Fatal(err)
	}
	j := queueJob(t, c, model.Job{ID: "j", Here: true, Needs: model.Needs{Cores: 2, MemMB: 2048, Features: []string{"on:win-pc"}}})
	j.State, j.Machine, j.StartedAt = model.StateRunning, "win-pc", time.Now().Add(-2*time.Hour)
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	c.scheduleTick()
	if n := got(woke); n != "" {
		t.Fatalf("woke %s", n)
	}
}

// Turning a machine's jobs off ends the --here job there, which says why and
// doesn't run again when they are turned back on.
func TestJobsOffEndsAHereJobForGood(t *testing.T) {
	c, laptop, _, j := hereFleet(t, t.TempDir(), 0)
	res, err := c.StopUsing("laptop", true)
	if err != nil || res.Requeued != 0 || !slices.Equal(res.Ended, []string{j.ID}) || len(res.Held) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	const want = "Run jobs here was turned off on laptop; it was not rerun because --here jobs may have side effects; run it again yourself if that is safe"
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateCancelled || got.Reason != want {
		t.Fatalf("%s, %q", got.State, got.Reason)
	}
	if log, _ := os.ReadFile(j.LogPath); !strings.Contains(string(log), want) {
		t.Fatalf("log:\n%s", log)
	}
	waitFor(t, "the laptop to be told to stop it", 20*time.Second, func() bool { return slices.Contains(laptop.stops(), j.ID) })
	if _, err := c.StopUsing("laptop", false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * LinkReattachWait)
	if s := laptop.starts(); len(s) != 1 {
		t.Fatalf("started %v", s)
	}
}

// With the laptop's link dead, which Takt doesn't know yet, the job is over
// for Takt at once all the same. What runs of it on the laptop is stopped
// once that is back.
func TestJobsOffEndsAHereJobWhoseLinkIsDead(t *testing.T) {
	c, laptop, drop, j := hereFleet(t, t.TempDir(), 0)
	laptop.setSilent(true)
	if res, err := c.StopUsing("laptop", true); err != nil || !slices.Equal(res.Ended, []string{j.ID}) || len(res.Held) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateCancelled || !strings.HasPrefix(got.Reason, "Run jobs here was turned off on laptop") {
		t.Fatalf("right after: %s, %q", got.State, got.Reason)
	}
	drop()
	waitFor(t, "the link to go", 20*time.Second, func() bool { return !c.hub.Connected("laptop") })
	if s := laptop.stops(); len(s) != 0 {
		t.Fatalf("stopped %v over a dead link: this shows nothing", s)
	}
	laptop.setSilent(false)
	linkWorkerCalls(t, c, "laptop", false, laptop.calls("laptop"))
	waitFor(t, "the laptop to be told to stop it", 20*time.Second, func() bool { return slices.Contains(laptop.stops(), j.ID) })
	time.Sleep(3 * LinkReattachWait)
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateCancelled || len(laptop.starts()) != 1 {
		t.Fatalf("%s, started %v", got.State, laptop.starts())
	}
}

// Nor does it run again with more memory once it was stopped at its cap.
func TestAHereJobStoppedAtItsMemoryCapDoesntRunAgain(t *testing.T) {
	c, laptop, _, j := hereFleet(t, t.TempDir(), 0)
	laptop.end(j.ID+"#0", worker.ExecResult{ExitCode: 137, FailReason: "killed: memory cap 6G reached"})
	got := jobIn(t, c, j.ID, model.StateLost, 20*time.Second)
	if got.Retries != 0 || !strings.HasSuffix(got.Reason, "memory cap; "+notRerun+", with more --mem") {
		t.Fatalf("retries %d, %q", got.Retries, got.Reason)
	}
	time.Sleep(3 * LinkReattachWait)
	if s := laptop.starts(); len(s) != 1 {
		t.Fatalf("started %v", s)
	}
}
