package coord

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// shortReattachWait gives a dropped link moments, not minutes, to come back.
func shortReattachWait(t *testing.T) {
	t.Helper()
	old := LinkReattachWait
	LinkReattachWait = 300 * time.Millisecond
	t.Cleanup(func() { LinkReattachWait = old })
}

// heldFleet is win-pc running a job, and other beside it, linked too: a
// fallback machine, or a regular one that joins once the job runs.
func heldFleet(t *testing.T, job model.Job, other string, fallback bool) (c *Coordinator, winPC, second *fakeWorker, drop func(), j model.Job) {
	t.Helper()
	winPC, second = newFakeWorker(), newFakeWorker()
	c, cut := fakeFleet(t, t.TempDir(), "win-pc", winPC)
	link := func() { linkWorkerCalls(t, c, other, false, second.calls(other)) }
	if fallback {
		link()
		if err := c.SetFallback(other, true, "a test"); err != nil {
			t.Fatal(err)
		}
	}
	j, err := c.Submit(job)
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, winPC, 1)
	if !fallback {
		link()
	}
	return c, winPC, second, func() {
		cut()
		waitFor(t, "win-pc to show offline", 20*time.Second, func() bool {
			m, _, _ := c.store.GetMachine("win-pc")
			return !m.Online
		})
	}, j
}

// A machine that drops off without a word may still run its job, and the
// only other machine is a fallback one: the job stays where it is, says so,
// and goes on once its machine is back. Going back to the queue, it ran
// twice.
func TestAnUnreachableMachineKeepsItsJob(t *testing.T) {
	shortReattachWait(t)
	c, winPC, laptop, drop, j := heldFleet(t, shippedJob(), "laptop", true)
	drop()
	held := "the job may still run there, so Takt doesn't start it twice"
	waitFor(t, "the log to say the job is held", 20*time.Second, func() bool {
		log, _ := os.ReadFile(j.LogPath)
		return strings.Contains(string(log), held)
	})
	time.Sleep(1500 * time.Millisecond) // another look or more
	got, _, _ := c.store.GetJob(j.ID)
	if got.State != model.StateRunning || got.Machine != "win-pc" || got.Requeues != 0 {
		t.Fatalf("the job left its machine: %+v", got)
	}
	st, err := c.Status()
	if err != nil || len(st.Running) != 1 {
		t.Fatalf("status: %v, %+v", err, st.Running)
	}
	if why := st.Running[0].WaitReason; !strings.HasPrefix(why, "win-pc is offline since ") || !strings.Contains(why, held+". takt cancel "+j.ID+" gives it up") {
		t.Fatalf("status says %q", why)
	}

	linkWorkerCalls(t, c, "win-pc", false, winPC.calls("win-pc"))
	winPC.end(j.ID+"#0", worker.ExecResult{})
	if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.Machine != "win-pc" || done.Requeues != 0 {
		t.Fatalf("got %+v", done)
	}
	if a, b := winPC.starts(), laptop.starts(); len(a) != 1 || len(b) != 0 {
		t.Fatalf("win-pc started %v, laptop %v; want one start", a, b)
	}
	if log, _ := os.ReadFile(j.LogPath); strings.Count(string(log), held) != 1 {
		t.Fatalf("the log should say it once:\n%s", log)
	}
}

// A job on the fallback machine stays with it too, although the regular
// machine it stood in for is back and idle: a laptop that loses its network
// goes on running, and win-pc would run the job a second time beside it.
func TestAFallbackMachineKeepsItsJob(t *testing.T) {
	shortReattachWait(t)
	c, winPC, laptop, drop, j := standInFleet(t, shippedJob())
	drop()
	held := "the job may still run there, so Takt doesn't start it twice"
	waitFor(t, "the log to say the job is held", 20*time.Second, func() bool {
		log, _ := os.ReadFile(j.LogPath)
		return strings.Contains(string(log), held)
	})
	time.Sleep(5 * LinkReattachWait)
	got, _, _ := c.store.GetJob(j.ID)
	if got.State != model.StateRunning || got.Machine != "laptop" || got.Requeues != 0 {
		t.Fatalf("the job left its machine: %+v", got)
	}
	st, err := c.Status()
	if err != nil || len(st.Running) != 1 {
		t.Fatalf("status: %v, %+v", err, st.Running)
	}
	if why := st.Running[0].WaitReason; !strings.HasPrefix(why, "laptop is offline since ") || !strings.Contains(why, held+". takt cancel "+j.ID+" gives it up") {
		t.Fatalf("status says %q", why)
	}

	linkWorkerCalls(t, c, "laptop", false, laptop.calls("laptop"))
	laptop.end(j.ID+"#0", worker.ExecResult{})
	if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.Machine != "laptop" || done.Requeues != 0 {
		t.Fatalf("got %+v", done)
	}
	if a, b := winPC.starts(), laptop.starts(); len(a) != 0 || len(b) != 1 {
		t.Fatalf("win-pc started %v, laptop %v; want one start", a, b)
	}
}

// Held on the fallback machine, a job ends when someone cancels it or its
// time runs out, and never starts elsewhere.
func TestAJobHeldOnTheFallbackMachineEnds(t *testing.T) {
	shortReattachWait(t)
	for name, end := range map[string]struct {
		limit int
		state model.JobState
	}{"cancelled": {0, model.StateCancelled}, "out of time": {4, model.StateLost}} {
		t.Run(name, func(t *testing.T) {
			job := shippedJob()
			job.TimeoutSec = end.limit
			c, winPC, _, drop, j := standInFleet(t, job)
			drop()
			waitFor(t, "status to say the job is held", 20*time.Second, func() bool {
				st, err := c.Status()
				return err == nil && len(st.Running) == 1 && strings.Contains(st.Running[0].WaitReason, "Takt doesn't start it twice")
			})
			if end.limit == 0 {
				if err := c.Cancel(j.ID, "a test"); err != nil {
					t.Fatal(err)
				}
			}
			jobIn(t, c, j.ID, end.state, 20*time.Second)
			time.Sleep(2 * LinkReattachWait)
			if s := winPC.starts(); len(s) != 0 {
				t.Fatalf("win-pc started %v", s)
			}
		})
	}
}

// Turning a machine's jobs off while it is out of reach can't stop what it
// runs: a job held there stays, and people are told. Sent back to the queue,
// it started a second time beside the first.
func TestJobsOffKeepsAHeldJob(t *testing.T) {
	shortReattachWait(t)
	shortStopWait(t)
	here := shippedJob()
	here.Here, here.WorkDir, here.Submitter = true, t.TempDir(), "win-pc"
	for name, start := range map[string]func(t *testing.T) (c *Coordinator, host, other *fakeWorker, drop func(), j model.Job){
		"on the fallback machine": func(t *testing.T) (*Coordinator, *fakeWorker, *fakeWorker, func(), model.Job) {
			c, winPC, laptop, drop, j := standInFleet(t, shippedJob())
			return c, laptop, winPC, drop, j
		},
		"on the only regular machine": func(t *testing.T) (*Coordinator, *fakeWorker, *fakeWorker, func(), model.Job) {
			return heldFleet(t, shippedJob(), "laptop", true)
		},
		"a --here job": func(t *testing.T) (*Coordinator, *fakeWorker, *fakeWorker, func(), model.Job) {
			return heldFleet(t, here, "server", false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, host, other, drop, j := start(t)
			on, _, _ := c.store.GetJob(j.ID)
			drop()
			for range 2 { // saying it twice changes nothing
				res, err := c.StopUsing(on.Machine, true)
				if err != nil || res.Requeued != 0 || !slices.Equal(res.Held, []string{j.ID}) || !res.Machine.Paused() {
					t.Fatalf("jobs off: %+v %v", res, err)
				}
			}
			time.Sleep(RequeueStopWait + 5*LinkReattachWait)
			if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning || got.Machine != on.Machine || got.Requeues != 0 {
				t.Fatalf("the job left %s: %+v", on.Machine, got)
			}
			held := "the job may still run there, so Takt doesn't start it twice. takt cancel " + j.ID + " gives it up"
			if st, err := c.Status(); err != nil || len(st.Running) != 1 || !strings.Contains(st.Running[0].WaitReason, held) {
				t.Fatalf("status: %v, %+v", err, st.Running)
			}
			if log, _ := os.ReadFile(j.LogPath); strings.Count(string(log), "Run jobs here is off on "+on.Machine+" now, but "+on.Machine+" is offline since ") != 1 || !strings.Contains(string(log), held) {
				t.Fatalf("the log:\n%s", log)
			}
			linkWorkerCalls(t, c, on.Machine, false, host.calls(on.Machine))
			host.end(j.ID+"#0", worker.ExecResult{})
			jobIn(t, c, j.ID, model.StateDone, 20*time.Second)
			if a, b := host.starts(), other.starts(); len(a) != 1 || len(b) != 0 {
				t.Fatalf("%s started %v, the other %v; want one start", on.Machine, a, b)
			}
		})
	}
}

// Nor does anything else people change meanwhile move a held job: they were
// told that Takt doesn't start it twice.
func TestAHeldJobStaysWhateverIsSetMeanwhile(t *testing.T) {
	shortReattachWait(t)
	standIn := func(t *testing.T) (*Coordinator, *fakeWorker, func(), model.Job) {
		c, winPC, _, drop, j := standInFleet(t, shippedJob())
		return c, winPC, drop, j
	}
	onWinPC := func(t *testing.T) (*Coordinator, *fakeWorker, func(), model.Job) {
		c, _, laptop, drop, j := heldFleet(t, shippedJob(), "laptop", true)
		return c, laptop, drop, j
	}
	drain := func(remove bool) func(c *Coordinator) error {
		return func(c *Coordinator) error { _, err := c.DrainMachine("laptop", true, remove); return err }
	}
	fallbackOff := func(c *Coordinator) error { return c.SetFallback("laptop", false, "a test") }
	for name, tc := range map[string]struct {
		start func(t *testing.T) (c *Coordinator, other *fakeWorker, drop func(), j model.Job)
		set   func(c *Coordinator) error
	}{
		"its machine is no fallback machine any more": {standIn, fallbackOff},
		"its machine drains":                          {standIn, drain(false)},
		"its machine drains, to be removed":           {standIn, drain(true)},
		"another machine is no fallback one any more": {onWinPC, fallbackOff},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, other, drop, j := tc.start(t)
			drop()
			waitFor(t, "the job to be held", 20*time.Second, func() bool {
				got, _, _ := c.store.GetJob(j.ID)
				return got.Held
			})
			if err := tc.set(c); err != nil {
				t.Fatal(err)
			}
			time.Sleep(6 * LinkReattachWait)
			on, _, _ := c.store.GetJob(j.ID)
			if _, joined, _ := c.store.GetMachine(on.Machine); on.State != model.StateRunning || on.Requeues != 0 || !joined {
				t.Fatalf("%s on %q (in the fleet: %v), %d requeues", on.State, on.Machine, joined, on.Requeues)
			}
			if s := other.starts(); len(s) != 0 {
				t.Fatalf("the other machine started %v", s)
			}
		})
	}
}

// A link looks up for a while after the laptop's network went. Jobs off in
// that time sends the job back to the queue, but the stop never arrives: it
// starts nowhere else until the laptop is back and stopped it.
func TestAStopThatNeverArrivedHoldsTheJob(t *testing.T) {
	shortReattachWait(t)
	oldStop, oldLid := RequeueStopWait, LidStopWait
	RequeueStopWait, LidStopWait = 5*time.Second, 300*time.Millisecond
	t.Cleanup(func() { RequeueStopWait, LidStopWait = oldStop, oldLid })
	c, winPC, laptop, drop, j := standInFleet(t, shippedJob())
	laptop.mu.Lock()
	laptop.onStop = func(ctx context.Context) error {
		drop()
		return errors.New("its network went")
	}
	laptop.mu.Unlock()
	if res, err := c.StopUsing("laptop", true); err != nil || res.Requeued != 1 || len(res.Held) != 0 {
		t.Fatalf("jobs off: %+v %v", res, err)
	}
	waitFor(t, "status to say the job is held", 20*time.Second, func() bool {
		st, err := c.Status()
		return err == nil && len(st.Queued) == 1 && strings.HasPrefix(st.Queued[0].WaitReason, "laptop is offline since ") &&
			strings.Contains(st.Queued[0].WaitReason, "Takt doesn't start it twice")
	})
	time.Sleep(5 * LinkReattachWait)
	if s := winPC.starts(); len(s) != 0 {
		t.Fatalf("win-pc started %v while the laptop may still run it", s)
	}
	// Back, it takes a while to answer: asked once, it was given up.
	var asked atomic.Int32
	laptop.mu.Lock()
	laptop.onStop = func(ctx context.Context) error {
		asked.Add(1)
		<-ctx.Done()
		return ctx.Err()
	}
	laptop.mu.Unlock()
	linkWorkerCalls(t, c, "laptop", false, laptop.calls("laptop"))
	waitFor(t, "a third try to stop it", 20*time.Second, func() bool { return asked.Load() >= 3 })
	if s := winPC.starts(); len(s) != 0 {
		t.Fatalf("win-pc started %v before the laptop answered", s)
	}
	laptop.mu.Lock()
	laptop.onStop = nil
	laptop.mu.Unlock()
	startedTimes(t, winPC, 1)
	if s := laptop.stops(); len(s) == 0 || s[0] != j.ID {
		t.Fatalf("the laptop was told to stop %v", s)
	}
}

// The link says whether a machine is within reach. Its record follows a drop
// a moment later, and by that a job went back to the queue and ran twice.
func TestTheLinkSaysWhetherAJobIsHeld(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	laptop := model.Machine{Name: "laptop", OS: "linux", Arch: "amd64", Cores: 8, MemTotalMB: 16384, Features: []string{"linux", "amd64"}, Online: true}
	if err := c.AddMachine(laptop); err != nil {
		t.Fatal(err)
	}
	if err := c.SetFallback("laptop", true, "a test"); err != nil {
		t.Fatal(err)
	}
	laptop, _, _ = c.store.GetMachine("laptop")
	job := model.Job{ID: "20261203-120000-abcdef01", State: model.StateRunning, Machine: "laptop"}
	if !laptop.Online || !c.staysPut(job, laptop, time.Now()) {
		t.Fatalf("not held on a machine without a link that its record still shows online: %+v", laptop)
	}
	linkWorkerCalls(t, c, "laptop", false, newFakeWorker().calls("laptop"))
	laptop.Online = false // its first probe isn't in yet
	if c.staysPut(job, laptop, time.Now()) {
		t.Fatal("held on a machine whose link is up")
	}
}

// A start that nobody confirmed waits for its machine's word past the job's
// time limit: it may never have run, and as lost it would never.
func TestAnUnconfirmedStartOutlastsItsTimeLimit(t *testing.T) {
	shortReattachWait(t)
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	laptop := model.Machine{Name: "laptop", OS: "linux", Arch: "amd64", Cores: 8, MemTotalMB: 16384, Features: []string{"linux", "amd64"}}
	if err := c.AddMachine(laptop); err != nil {
		t.Fatal(err)
	}
	if err := c.SetFallback("laptop", true, "a test"); err != nil {
		t.Fatal(err)
	}
	j := model.Job{ID: "20261203-120000-abcdef01", State: model.StateRunning, Machine: "laptop", Starting: true, StartedAt: time.Now().Add(-time.Hour), TimeoutSec: 60}
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	type answer struct{ linked, over bool }
	waited := make(chan answer, 1)
	go func() {
		linked, over := c.waitForRun(context.Background(), j, laptop, io.Discard)
		waited <- answer{linked, over}
	}()
	select {
	case a := <-waited:
		got, _, _ := c.store.GetJob(j.ID)
		t.Fatalf("it didn't wait for laptop: %+v, %s (%s)", a, got.State, got.Reason)
	case <-time.After(5 * LinkReattachWait):
	}
	linkWorkerCalls(t, c, "laptop", false, newFakeWorker().calls("laptop"))
	if a := <-waited; !a.linked || a.over {
		t.Fatalf("laptop is back: %+v", a)
	}
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning || !got.Starting || got.Held {
		t.Fatalf("got %+v", got)
	}
}

// shortStopWait gives a stopped run moments to end.
func shortStopWait(t *testing.T) {
	t.Helper()
	old := RequeueStopWait
	RequeueStopWait = time.Second
	t.Cleanup(func() { RequeueStopWait = old })
}

// standInFleet is laptop, a fallback machine, running a job it took while
// win-pc was off, and win-pc back since. drop breaks laptop's link.
func standInFleet(t *testing.T, job model.Job) (c *Coordinator, winPC, laptop *fakeWorker, drop func(), j model.Job) {
	t.Helper()
	winPC, laptop = newFakeWorker(), newFakeWorker()
	c, off := fakeFleet(t, t.TempDir(), "win-pc", winPC)
	cut := linkWorkerCalls(t, c, "laptop", false, laptop.calls("laptop"))
	if err := c.SetFallback("laptop", true, "a test"); err != nil {
		t.Fatal(err)
	}
	offline := func(name string) {
		waitFor(t, name+" to show offline", 20*time.Second, func() bool {
			m, _, _ := c.store.GetMachine(name)
			return !m.Online
		})
	}
	off()
	offline("win-pc")
	c.mu.Lock()
	m, _, _ := c.store.GetMachine("win-pc")
	m.ShutDownAt = time.Now()
	err := c.store.UpsertMachine(m)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if j, err = c.Submit(job); err != nil {
		t.Fatal(err)
	}
	startedTimes(t, laptop, 1)
	linkWorkerCalls(t, c, "win-pc", false, winPC.calls("win-pc"))
	return c, winPC, laptop, func() { cut(); offline("laptop") }, j
}

// One that said its system was shutting down, or that it was going to sleep,
// runs nothing any more: its job goes back to the queue, and the fallback
// machine may take it.
func TestAMachineThatSaidGoodbyeGivesItsJobBack(t *testing.T) {
	shortReattachWait(t)
	for name, say := range map[string]func(m *model.Machine){
		"shutting down":  func(m *model.Machine) { m.ShutDownAt = time.Now() },
		"going to sleep": func(m *model.Machine) { m.AsleepSince = time.Now() },
	} {
		t.Run(name, func(t *testing.T) {
			c, winPC, laptop, drop, j := heldFleet(t, shippedJob(), "laptop", true)
			drop()
			c.mu.Lock()
			m, _, _ := c.store.GetMachine("win-pc")
			say(&m)
			err := c.store.UpsertMachine(m)
			c.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			startedTimes(t, laptop, 1)
			laptop.end(j.ID+"#1", worker.ExecResult{})
			if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.Machine != "laptop" || done.Retries != 0 || done.Requeues != 1 {
				t.Fatalf("got %+v", done)
			}
			if s := winPC.starts(); len(s) != 1 {
				t.Fatalf("win-pc started %v", s)
			}
		})
	}
}

// A --here job runs nowhere else, so it is held even with another regular
// machine idle, and goes on once its machine is back.
func TestAHereJobIsHeldWithItsMachine(t *testing.T) {
	shortReattachWait(t)
	job := shippedJob()
	job.Here, job.WorkDir, job.Submitter = true, t.TempDir(), "win-pc"
	c, winPC, server, drop, j := heldFleet(t, job, "server", false)
	drop()
	waitFor(t, "status to say the job is held", 20*time.Second, func() bool {
		st, err := c.Status()
		return err == nil && len(st.Running) == 1 && strings.Contains(st.Running[0].WaitReason, "Takt doesn't start it twice")
	})
	time.Sleep(5 * LinkReattachWait)
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning || got.Machine != "win-pc" {
		t.Fatalf("%s on %q: %s", got.State, got.Machine, got.Reason)
	}
	linkWorkerCalls(t, c, "win-pc", false, winPC.calls("win-pc"))
	winPC.end(j.ID+"#0", worker.ExecResult{})
	jobIn(t, c, j.ID, model.StateDone, 20*time.Second)
	if a, b := winPC.starts(), server.starts(); len(a) != 1 || len(b) != 0 {
		t.Fatalf("win-pc started %v, server %v; want one start", a, b)
	}
}

// Nor does it go to a machine whose hostname happens to be the name of the
// one it runs on, which counts as that one elsewhere.
func TestAHereJobStaysBesideAMachineWithItsHostname(t *testing.T) {
	c, _, _ := powerCoord(t)
	winPC := model.Machine{Name: "win-pc", OS: "linux", Coordinator: true, Cores: 8, MemTotalMB: 16384, Features: []string{"linux"}, OfflineSince: time.Now().Add(-time.Hour)}
	server := model.Machine{Name: "server", Hostname: "win-pc", OS: "linux", Online: true, Cores: 8, MemTotalMB: 16384, MemAvailMB: 16000, Features: []string{"linux"}}
	for _, m := range []model.Machine{winPC, server} {
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	j := model.Job{ID: "j", State: model.StateRunning, Machine: "win-pc", Here: true, WorkDir: "/w", Needs: model.Needs{Cores: 1, MemMB: 128, Features: []string{"on:win-pc"}}}
	if !c.staysPut(j, winPC, time.Now()) {
		t.Fatal("a --here job would leave its machine")
	}
}

// With another regular machine to take it, the job moves there as before.
func TestAnUnreachableMachinesJobMovesToARegularOne(t *testing.T) {
	shortReattachWait(t)
	c, _, server, drop, j := heldFleet(t, shippedJob(), "server", false)
	drop()
	startedTimes(t, server, 1)
	if got, _, _ := c.store.GetJob(j.ID); got.Machine != "server" || got.Requeues != 1 || got.Retries != 0 {
		t.Fatalf("got %+v", got)
	}
}

// Takt can't tell how a job ended whose time ran out while its machine was
// out of reach: it is lost, not timed out, and says why.
func TestAHeldJobOutOfTimeIsLost(t *testing.T) {
	shortReattachWait(t)
	job := shippedJob()
	job.TimeoutSec = 4
	c, _, _, drop, j := heldFleet(t, job, "laptop", true)
	drop()
	waitFor(t, "the job to end", 30*time.Second, func() bool {
		got, _, _ := c.store.GetJob(j.ID)
		return got.State.Terminal()
	})
	got, _, _ := c.store.GetJob(j.ID)
	if got.State != model.StateLost || !strings.HasPrefix(got.Reason, "win-pc is offline since ") || !strings.Contains(got.Reason, "the job's 4s ran out") {
		t.Fatalf("%s: %q", got.State, got.Reason)
	}
}

// A machine that fell asleep under its job is woken for it: nothing else
// brings the job on.
func TestAHeldJobWakesItsMachine(t *testing.T) {
	c, _, woke := powerCoord(t)
	winPC, _ := fallbackMachines(t, c)
	hold := func(away time.Duration) {
		t.Helper()
		winPC.AsleepSince, winPC.OfflineSince = time.Time{}, time.Now().Add(-away)
		if err := c.store.UpsertMachine(winPC); err != nil {
			t.Fatal(err)
		}
	}
	j := queueJob(t, c, model.Job{ID: "j", Needs: model.Needs{Cores: 2, MemMB: 2048}})
	j.State, j.Machine, j.StartedAt = model.StateRunning, "win-pc", time.Now().Add(-10*time.Minute)
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	hold(LinkReattachWait / 2)
	c.scheduleTick()
	if n := got(woke); n != "" {
		t.Fatalf("woke %s, whose link may come back by itself", n)
	}
	hold(LinkReattachWait + time.Second)
	c.scheduleTick()
	if n := got(woke); n != "win-pc" {
		t.Fatalf("woke %q", n)
	}
}

// A power cut that outlasts the wait for the link ends the run without a
// word. The job is held, for all Takt knows it still runs, and starts again
// on the same machine, the only one there is, once that one is back.
func TestAJobOutlivesALongPowerCutOnTheOnlyMachine(t *testing.T) {
	shortReattachWait(t)
	winPC := newFakeWorker()
	c, drop := fakeFleet(t, t.TempDir(), "win-pc", winPC)
	j, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, winPC, 1)
	drop() // first: asked in between, win-pc would say that the run is lost
	winPC.reboot()
	waitFor(t, "status to say the job is held", 20*time.Second, func() bool {
		st, err := c.Status()
		return err == nil && len(st.Running) == 1 && strings.Contains(st.Running[0].WaitReason, "Takt doesn't start it twice")
	})
	time.Sleep(3 * LinkReattachWait)
	linkWorkerCalls(t, c, "win-pc", false, winPC.calls("win-pc"))
	startedTimes(t, winPC, 2)
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning || got.RunnerLost != 1 || got.Retries != 0 {
		t.Fatalf("got %+v", got)
	}
}
