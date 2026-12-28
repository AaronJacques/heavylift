package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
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
	for name, end := range map[string]model.JobState{"cancelled": model.StateCancelled, "out of time": model.StateLost} {
		t.Run(name, func(t *testing.T) {
			c, winPC, _, drop, j := standInFleet(t, shippedJob())
			drop()
			waitFor(t, "status to say the job is held", 20*time.Second, func() bool {
				st, err := c.Status()
				return err == nil && len(st.Running) == 1 && strings.Contains(st.Running[0].WaitReason, "Takt doesn't start it twice")
			})
			if end == model.StateLost {
				passLimit(t, c, j)
			} else if err := c.Cancel(j.ID, "a test"); err != nil {
				t.Fatal(err)
			}
			jobIn(t, c, j.ID, end, 20*time.Second)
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

// Its machine back with its jobs off, a job held there goes on. Jobs off once
// more reaches the machine now, and stops the job as the first would have.
func TestJobsOffAgainStopsWhatStayed(t *testing.T) {
	shortWaits(t)
	d := deadLaptop(t, shippedJob())
	d.drop()
	first, err := d.c.StopUsing("laptop", true)
	if err != nil || first.Requeued != 0 || len(first.Held) != 1 {
		t.Fatalf("jobs off: %+v %v", first, err)
	}
	d.back(t)
	waitFor(t, "the laptop to be back", 20*time.Second, func() bool {
		got, _, _ := d.c.store.GetJob(d.j.ID)
		m, _, _ := d.c.store.GetMachine("laptop")
		return m.Online && !got.Held
	})
	again, err := d.c.StopUsing("laptop", true)
	if err != nil || again.Requeued != 1 || len(again.Held) != 0 || !again.Machine.PausedSince.Equal(first.Machine.PausedSince) {
		t.Fatalf("jobs off again: %+v %v", again, err)
	}
	startedTimes(t, d.other, 1)
	if s := d.host.stops(); len(s) != 1 || s[0] != d.j.ID {
		t.Fatalf("the laptop was told to stop %v", s)
	}
	if again, err = d.c.StopUsing("laptop", true); err != nil || again.Requeued != 0 {
		t.Fatalf("with nothing there any more: %+v %v", again, err)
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

// deadLink is standInFleet or heldFleet as jobs go off on the machine that
// runs j while its network is gone and its link still looks up: the stop
// never arrives. begin turns them off and waits until the job is held.
type deadLink struct {
	c           *Coordinator
	host, other *fakeWorker
	name        string // host's
	j           model.Job
	drop        func()
}

func (d deadLink) begin(t *testing.T) {
	t.Helper()
	d.loseStop(func(context.Context) { d.drop() })
	if d.j.Here {
		// Jobs off ends a --here job. A coordinator from before put it back in
		// the queue, and left one that it was stopping then to this one.
		host, _, _ := d.c.store.GetMachine(d.name)
		if !d.c.requeue(d.j.ID, host, "a test", RequeueStopWait) {
			t.Fatal("not requeued")
		}
		d.held(t)
		return
	}
	if res, err := d.c.StopUsing(d.name, true); err != nil || res.Requeued != 1 || len(res.Held) != 0 {
		t.Fatalf("jobs off: %+v %v", res, err)
	}
	d.held(t)
}

// loseStop has the network go as a stop is on its way: it doesn't arrive.
func (d deadLink) loseStop(gone func(ctx context.Context)) {
	d.host.mu.Lock()
	defer d.host.mu.Unlock()
	d.host.onStop = func(ctx context.Context) error {
		gone(ctx)
		return errors.New("its network went")
	}
}

func (d deadLink) held(t *testing.T) {
	t.Helper()
	waitFor(t, "status to say the job is held", 20*time.Second, func() bool {
		st, err := d.c.Status()
		return err == nil && len(st.Running) == 1 && len(st.Queued) == 0 && strings.HasPrefix(st.Running[0].WaitReason, d.name+" is offline since ") &&
			strings.Contains(st.Running[0].WaitReason, "the job may still run there, so Takt doesn't start it twice. takt cancel "+d.j.ID+" gives it up")
	})
}

// back links host again, which takes stops from now on. cut ends that link.
func (d deadLink) back(t *testing.T) (cut context.CancelFunc) {
	t.Helper()
	d.host.mu.Lock()
	d.host.onStop = nil
	d.host.mu.Unlock()
	return linkWorkerCalls(t, d.c, d.name, false, d.host.calls(d.name))
}

func (d deadLink) startedOnce(t *testing.T) {
	t.Helper()
	if a, b := d.host.starts(), d.other.starts(); len(a) != 1 || len(b) != 0 {
		t.Fatalf("%s started %v, the other machine %v; want one start", d.name, a, b)
	}
}

func shortWaits(t *testing.T) {
	t.Helper()
	shortReattachWait(t)
	setFor(t, &RequeueStopWait, 3*time.Second)
	setFor(t, &LidStopWait, 300*time.Millisecond)
	setFor(t, &DozedAfter, 700*time.Millisecond)
}

// deadLaptop is a deadLink to a fallback machine, whose job the PC beside it
// would take at once.
func deadLaptop(t *testing.T, job model.Job) deadLink {
	t.Helper()
	c, winPC, laptop, drop, j := standInFleet(t, job)
	return deadLink{c: c, host: laptop, other: winPC, name: "laptop", j: j, drop: drop}
}

// deadPC is a deadLink to a PC beside a fallback machine that would take its
// job once the PC counts as away.
func deadPC(t *testing.T, job model.Job) deadLink {
	t.Helper()
	c, winPC, laptop, drop, j := heldFleet(t, job, "laptop", true)
	return deadLink{c: c, host: winPC, other: laptop, name: "win-pc", j: j, drop: drop}
}

// A link looks up for a while after the laptop's network went. Jobs off in
// that time sends the job back to the queue, but the stop never arrives: the
// job is the laptop's again, held there, and says so. Back for a moment, the
// laptop answers nothing; back for good, the job ends as its one run did.
func TestAStopThatNeverArrivedHoldsTheJob(t *testing.T) {
	shortWaits(t)
	d := deadLaptop(t, shippedJob())
	d.begin(t)
	time.Sleep(5 * LinkReattachWait)
	d.startedOnce(t)
	if got, _, _ := d.c.store.GetJob(d.j.ID); got.State != model.StateRunning || got.Machine != "laptop" || got.Requeues != 0 || got.Stopping != nil {
		t.Fatalf("got %+v", got)
	}
	d.host.setSilent(true)
	cut := d.back(t)
	time.Sleep(5 * LinkReattachWait)
	cut()
	d.held(t)
	time.Sleep(5 * LinkReattachWait)
	d.startedOnce(t)
	d.host.setSilent(false)
	d.back(t)
	d.host.end(d.j.ID+"#0", worker.ExecResult{})
	if done := jobIn(t, d.c, d.j.ID, model.StateDone, 20*time.Second); done.Machine != "laptop" || done.Requeues != 0 {
		t.Fatalf("got %+v", done)
	}
	d.startedOnce(t)
	log, _ := os.ReadFile(d.j.LogPath)
	if n := strings.Count(string(log), "laptop didn't answer as Takt was stopping this job, so it stays there"); n != 1 || strings.Contains(string(log), "so this job went back to the queue") {
		t.Fatalf("the log:\n%s", log)
	}
}

// The stop did arrive, only its answer was lost: how the run ended then is
// Takt's doing, not the job's. It runs again, after the first run, and that
// counts as no failure and no retry.
func TestAStopWhoseAnswerWasLostEndsInTheQueue(t *testing.T) {
	shortWaits(t)
	for name, stopped := range map[string]func(d deadLink){
		"its runner is gone":     func(d deadLink) { d.host.reboot() },
		"its command was killed": func(d deadLink) { d.host.end(d.j.ID+"#0", worker.ExecResult{ExitCode: 143}) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := deadLaptop(t, shippedJob())
			d.begin(t)
			stopped(d)
			time.Sleep(3 * LinkReattachWait)
			d.startedOnce(t)
			d.back(t)
			startedTimes(t, d.other, 1)
			d.other.end(d.j.ID+"#1", worker.ExecResult{})
			done := jobIn(t, d.c, d.j.ID, model.StateDone, 20*time.Second)
			if done.Machine != "win-pc" || done.Requeues != 1 || done.Retries != 0 || done.RunnerLost != 0 || done.StopUnheard {
				t.Fatalf("got %+v", done)
			}
		})
	}
	t.Run("a --here job", func(t *testing.T) {
		t.Parallel()
		here := shippedJob()
		here.Here, here.WorkDir, here.Submitter = true, t.TempDir(), "win-pc"
		d := deadPC(t, here)
		d.begin(t)
		d.host.end(d.j.ID+"#0", worker.ExecResult{ExitCode: 143})
		d.back(t)
		if lost := jobIn(t, d.c, d.j.ID, model.StateLost, 20*time.Second); !strings.Contains(lost.Reason, "its run on win-pc ended as Takt was stopping it; it was not rerun") {
			t.Fatalf("it says %q", lost.Reason)
		}
		d.startedOnce(t)
	})
}

// A worker that hangs on a link that is up never answers the stop. Its job
// stays there, too, and says so for as long as nothing is heard of it.
func TestAStopThatAWorkerNeverAnswersHoldsTheJob(t *testing.T) {
	shortWaits(t)
	d := deadLaptop(t, shippedJob())
	d.host.setSilent(true)
	if res, err := d.c.StopUsing("laptop", true); err != nil || res.Requeued != 1 {
		t.Fatalf("jobs off: %+v %v", res, err)
	}
	waitFor(t, "status to say why the job stays", 20*time.Second, func() bool {
		st, err := d.c.Status()
		return err == nil && len(st.Running) == 1 && st.Running[0].WaitReason == "laptop didn't answer as Takt was stopping this job, so it stays there instead of going back to the queue; takt cancel "+d.j.ID+" gives it up"
	})
	time.Sleep(5 * LinkReattachWait)
	d.startedOnce(t)
	d.drop()
	d.host.setSilent(false)
	d.back(t)
	d.host.end(d.j.ID+"#0", worker.ExecResult{})
	jobIn(t, d.c, d.j.ID, model.StateDone, 20*time.Second)
	d.startedOnce(t)
}

// A Windows job's run is its VM, which its host's worker knows no run of:
// once the host is back the VM goes before the job starts anywhere else.
func TestALostStopOfAWindowsVMEndsTheVM(t *testing.T) {
	c := submitCoordinator(t)
	host := model.Machine{Name: "win-pc", OS: "windows", Arch: "amd64"}
	if err := c.AddMachine(host); err != nil {
		t.Fatal(err)
	}
	ended := make(chan string, 9)
	c.stopWinVMFn = func(host model.Machine, jobID string, attempt int) {
		ended <- fmt.Sprintf("%s: %s#%d", host.Name, jobID, attempt)
	}
	c.stopFn = func(model.Machine, string) {}
	j := shippedJob()
	j.ID, j.State, j.Machine, j.VM, j.StopUnheard = "20261203-120000-abcdef01", model.StateRunning, "win-pc", sched.VMWindows, true
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	c.finishStop(j, host, worker.ExecResult{ExitCode: 1, InfraError: worker.RunnerGone, NoRun: true})
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateQueued || got.Requeues != 1 || got.StopUnheard {
		t.Fatalf("got %+v", got)
	}
	select {
	case got := <-ended:
		if got != "win-pc: "+j.ID+"#0" {
			t.Fatalf("ended %s", got)
		}
	default:
		t.Fatal("its VM goes on")
	}
}

// A failure long after the machine is back is the job's own.
func TestAFailureLongAfterALostStopIsTheJobsOwn(t *testing.T) {
	shortWaits(t)
	setFor(t, &RunnerLostWithin, 500*time.Millisecond)
	d := deadLaptop(t, shippedJob())
	d.begin(t)
	d.back(t)
	waitFor(t, "the laptop to be back", 20*time.Second, func() bool { return d.c.hub.Connected("laptop") })
	time.Sleep(2500 * time.Millisecond) // waitLinked looks once a second
	d.host.end(d.j.ID+"#0", worker.ExecResult{ExitCode: 3})
	if failed := jobIn(t, d.c, d.j.ID, model.StateFailed, 20*time.Second); failed.ExitCode != 3 || failed.Machine != "laptop" {
		t.Fatalf("got %+v", failed)
	}
	d.startedOnce(t)
}

// Nothing that asks what runs on a machine misses a job whose stop never
// arrived there. Back in the queue without a machine, it started beside its
// first run in each of these ways.
func TestAStopThatNeverArrivedOutlastsWhatHappensMeanwhile(t *testing.T) {
	shortWaits(t)
	for name, tc := range map[string]struct {
		start func(t *testing.T, job model.Job) deadLink
		then  func(t *testing.T, d deadLink)
	}{
		// A machine with auto-sleep that drops off with nothing to do shows
		// asleep half a minute later, and asleep it runs nothing.
		"auto-sleep": {deadPC, func(t *testing.T, d deadLink) {
			time.Sleep(4 * DozedAfter)
			if m, _, _ := d.c.store.GetMachine("win-pc"); m.Asleep() {
				t.Error("the PC shows asleep under its job")
			}
			d.held(t)
			d.back(t)
			d.host.end(d.j.ID+"#0", worker.ExecResult{})
			jobIn(t, d.c, d.j.ID, model.StateDone, 20*time.Second)
		}},
		"the machine is removed": {deadPC, func(t *testing.T, d deadLink) {
			if err := d.c.RemoveMachine("win-pc"); err != nil {
				t.Fatal(err)
			}
			if got := jobIn(t, d.c, d.j.ID, model.StateCancelled, 20*time.Second); got.Reason != "machine removed" {
				t.Fatalf("it says %q", got.Reason)
			}
			time.Sleep(5 * LinkReattachWait)
		}},
		"the machine drains, to be removed": {deadPC, func(t *testing.T, d deadLink) {
			if res, err := d.c.DrainMachine("win-pc", true, true); err != nil || res.Running != 1 {
				t.Fatalf("drain: %+v %v", res, err)
			}
			time.Sleep(5 * LinkReattachWait)
			if _, joined, _ := d.c.store.GetMachine("win-pc"); !joined {
				t.Fatal("removed under its job")
			}
			d.held(t)
		}},
		"its run ends well": {deadLaptop, func(t *testing.T, d deadLink) {
			d.host.end(d.j.ID+"#0", worker.ExecResult{})
			time.Sleep(3 * LinkReattachWait)
			d.back(t)
			if done := jobIn(t, d.c, d.j.ID, model.StateDone, 20*time.Second); done.Machine != "laptop" {
				t.Fatalf("got %+v", done)
			}
		}},
		"it is cancelled": {deadLaptop, func(t *testing.T, d deadLink) {
			if err := d.c.Cancel(d.j.ID, "a test"); err != nil {
				t.Fatal(err)
			}
			jobIn(t, d.c, d.j.ID, model.StateCancelled, time.Second)
			d.back(t)
			waitFor(t, "the laptop to be told to stop it", 20*time.Second, func() bool { return slices.Contains(d.host.stops(), d.j.ID) })
		}},
		"its time is up": {deadLaptop, func(t *testing.T, d deadLink) {
			passLimit(t, d.c, d.j)
			if lost := jobIn(t, d.c, d.j.ID, model.StateLost, 20*time.Second); lost.Machine != "laptop" || !strings.Contains(lost.Reason, "the job's 3600s ran out meanwhile") {
				t.Fatalf("got %+v", lost)
			}
			d.back(t)
			waitFor(t, "the laptop to be told to stop it", 20*time.Second, func() bool { return slices.Contains(d.host.stops(), d.j.ID) })
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := tc.start(t, shippedJob())
			if name == "auto-sleep" {
				d.autoSleep(t)
			}
			d.begin(t)
			tc.then(t, d)
			d.startedOnce(t)
		})
	}
	t.Run("a --here job", func(t *testing.T) {
		t.Parallel()
		here := shippedJob()
		here.Here, here.WorkDir, here.Submitter = true, t.TempDir(), "win-pc"
		d := deadPC(t, here)
		d.begin(t)
		d.host.end(d.j.ID+"#0", worker.ExecResult{})
		d.back(t)
		jobIn(t, d.c, d.j.ID, model.StateDone, 20*time.Second)
		if _, err := d.c.StopUsing("win-pc", false); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * LinkReattachWait)
		d.startedOnce(t)
	})
}

// autoSleep has Takt put the machine to sleep when it is idle.
func (d deadLink) autoSleep(t *testing.T) {
	t.Helper()
	d.c.wakeFn = func(context.Context, string) (time.Duration, error) { return 0, errors.New("no answer") }
	d.c.mu.Lock()
	defer d.c.mu.Unlock()
	m, _, _ := d.c.store.GetMachine(d.name)
	m.AutoSleep, m.Power = true, ready()
	if err := errors.Join(d.c.store.SetSettings(m), d.c.store.UpsertMachine(m)); err != nil {
		t.Fatal(err)
	}
}

// The same while the stop is still on its way, for up to RequeueStopWait: the
// job is in the queue then, and its machine is the one Takt is stopping it on.
func TestAStopOnItsWayIsNoIdleMachine(t *testing.T) {
	shortWaits(t)
	begin := func(t *testing.T, d deadLink) (lose func()) {
		t.Helper()
		asked, over := make(chan struct{}, 9), make(chan struct{})
		d.loseStop(func(context.Context) { asked <- struct{}{}; <-over; d.drop() })
		if res, err := d.c.StopUsing(d.name, true); err != nil || res.Requeued != 1 {
			t.Fatalf("jobs off: %+v %v", res, err)
		}
		<-asked
		if got, _, _ := d.c.store.GetJob(d.j.ID); got.State != model.StateQueued || got.Stopping == nil || got.Stopping.Machine != d.name {
			t.Fatalf("got %+v", got)
		}
		lose = sync.OnceFunc(func() { close(over) })
		t.Cleanup(lose)
		return lose
	}
	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()
		d := deadLaptop(t, shippedJob())
		lose := begin(t, d)
		if err := d.c.Cancel(d.j.ID, "a test"); err != nil {
			t.Fatal(err)
		}
		if got, _, _ := d.c.store.GetJob(d.j.ID); got.State != model.StateCancelled || got.Machine != "laptop" || got.Stopping != nil {
			t.Fatalf("got %+v", got)
		}
		lose()
		time.Sleep(3 * LinkReattachWait)
		d.back(t)
		waitFor(t, "the laptop to be told to stop it", 20*time.Second, func() bool { return slices.Contains(d.host.stops(), d.j.ID) })
		if got, _, _ := d.c.store.GetJob(d.j.ID); got.State != model.StateCancelled {
			t.Fatalf("got %+v", got)
		}
		d.startedOnce(t)
	})
	t.Run("drained, to be removed", func(t *testing.T) {
		t.Parallel()
		d := deadPC(t, shippedJob())
		lose := begin(t, d)
		if res, err := d.c.DrainMachine("win-pc", true, true); err != nil || res.Running != 1 {
			t.Fatalf("drain: %+v %v", res, err)
		}
		d.c.scheduleTick()
		if _, joined, _ := d.c.store.GetMachine("win-pc"); !joined {
			t.Fatal("removed while Takt was still stopping its job")
		}
		if err := d.c.beginSleep("win-pc", false); err == nil {
			t.Fatal("put to sleep while Takt was still stopping its job")
		}
		lose()
		d.held(t)
		d.startedOnce(t)
	})
	t.Run("removed", func(t *testing.T) {
		t.Parallel()
		d := deadPC(t, shippedJob())
		lose := begin(t, d)
		if err := d.c.RemoveMachine("win-pc"); err != nil {
			t.Fatal(err)
		}
		lose()
		jobIn(t, d.c, d.j.ID, model.StateCancelled, 20*time.Second)
		time.Sleep(3 * LinkReattachWait)
		d.startedOnce(t)
	})
	// What changed on the job while it was in the queue stays.
	t.Run("handed back", func(t *testing.T) {
		t.Parallel()
		job := shippedJob()
		job.Detached, job.SubmitterPID = false, os.Getpid()
		d := deadLaptop(t, job)
		lose := begin(t, d)
		if err := d.c.Detach(d.j.ID); err != nil {
			t.Fatal(err)
		}
		lose()
		d.held(t)
		if got, _, _ := d.c.store.GetJob(d.j.ID); !got.HandedBack || got.SubmitterPID != 0 {
			t.Fatalf("got %+v", got)
		}
	})
}

// A coordinator that ends while a job's stop is on its way, or after it was
// lost, leaves the next one what it needs to not start the job beside its
// first run.
func TestAStopThatNeverArrivedOutlastsTheCoordinator(t *testing.T) {
	shortWaits(t)
	for name, onItsWay := range map[string]bool{"once it was lost": false, "while it is on its way": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			winPC := newFakeWorker()
			c, drop := fakeFleet(t, dir, "win-pc", winPC)
			j, err := c.Submit(shippedJob())
			if err != nil {
				t.Fatal(err)
			}
			startedTimes(t, winPC, 1)
			d := deadLink{c: c, host: winPC, other: newFakeWorker(), name: "win-pc", j: j, drop: drop}
			if onItsWay {
				asked := make(chan struct{}, 9)
				d.loseStop(func(ctx context.Context) { asked <- struct{}{}; <-ctx.Done() })
				if _, err := c.StopUsing("win-pc", true); err != nil {
					t.Fatal(err)
				}
				<-asked
			} else {
				d.loseStop(func(context.Context) { drop() })
				if _, err := c.StopUsing("win-pc", true); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "the job to be held", 20*time.Second, func() bool {
					got, _, _ := c.store.GetJob(j.ID)
					return got.Held
				})
			}
			c.Close()

			next, err := New(Config{StateDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(next.Close)
			next.probeFn = linuxProbe
			linkWorkerCalls(t, next, "laptop", false, d.other.calls("laptop")) // a regular machine would take it at once
			if err := next.SetFallback("laptop", true, "a test"); err != nil {
				t.Fatal(err)
			}
			next.StartLoops()
			d.c = next
			d.held(t)
			time.Sleep(5 * LinkReattachWait)
			d.startedOnce(t)
			d.back(t)
			winPC.end(j.ID+"#0", worker.ExecResult{})
			if done := jobIn(t, next, j.ID, model.StateDone, 20*time.Second); done.Machine != "win-pc" || done.Requeues != 0 {
				t.Fatalf("got %+v", done)
			}
			d.startedOnce(t)
		})
	}
}

// Only the coordinator says what it is stopping: a client that sends a job
// with a run to go back to would have it start nowhere, or cancel another's.
// And it doesn't make the same submit another one.
func TestASubmitNamesNoRunToStop(t *testing.T) {
	c := submitCoordinator(t)
	if err := c.AddMachine(model.Machine{Name: "win-pc", OS: "linux", Arch: "amd64", Cores: 8, MemTotalMB: 16384, Features: []string{"linux", "amd64"}}); err != nil {
		t.Fatal(err)
	}
	j := shippedJob()
	j.ID = "20261203-120000-abcdef01"
	plain, err := c.Submit(j)
	if err != nil {
		t.Fatal(err)
	}
	// An older coordinator's hash of it, across an update, is the same.
	if raw, _ := json.Marshal(plain); strings.Contains(string(raw), "stop") || strings.Contains(string(raw), "on_fallback") {
		t.Fatalf("a job that never ran says so: %s", raw)
	}
	j.Stopping, j.StopUnheard, j.OnFallback = &model.Job{ID: j.ID, State: model.StateRunning, Machine: "win-pc"}, true, true
	j.StopUnsure = "its Linux VM didn't answer"
	got, err := c.Submit(j)
	if err != nil || got.SubmitHash != plain.SubmitHash {
		t.Fatalf("the same submit is another job: %+v %v", got, err)
	}
	j.ID = "20261203-120000-abcdef02"
	if got, err = c.Submit(j); err != nil || got.Stopping != nil || got.StopUnheard || got.StopUnsure != "" || got.OnFallback {
		t.Fatalf("got %+v %v", got, err)
	}
}

// Turning the fallback role off moves no job whose machine is out of reach,
// known to be or not yet, and a link that comes up for a moment without a
// word doesn't either.
func TestTheFallbackRoleMovesNoJobOutOfReach(t *testing.T) {
	shortWaits(t)
	setFor(t, &LimitAnswerWait, 300*time.Millisecond)
	for name, tc := range map[string]struct {
		start func(t *testing.T, job model.Job) deadLink
		early bool // the role goes while the link still looks up
	}{
		"off on its machine":                       {deadLaptop, false},
		"off on its machine before the link drops": {deadLaptop, true},
		"off on the other machine":                 {deadPC, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := tc.start(t, shippedJob())
			roleOff := func() {
				if err := d.c.SetFallback("laptop", false, "a test"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.early {
				roleOff()
			}
			d.drop()
			d.held(t)
			if !tc.early {
				roleOff()
			}
			d.host.setSilent(true)
			cut := d.back(t)
			time.Sleep(4 * time.Second) // linked for longer than Takt waits for its word
			cut()
			d.held(t)
			time.Sleep(5 * LinkReattachWait)
			d.startedOnce(t)

			d.host.setSilent(false)
			d.back(t)
			waitFor(t, "its machine's word", 20*time.Second, func() bool {
				got, _, _ := d.c.store.GetJob(d.j.ID)
				return !got.Held
			})
			d.host.end(d.j.ID+"#0", worker.ExecResult{})
			jobIn(t, d.c, d.j.ID, model.StateDone, 20*time.Second)
			d.startedOnce(t)
		})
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
	c, _, _, drop, j := heldFleet(t, shippedJob(), "laptop", true)
	drop()
	passLimit(t, c, j)
	waitFor(t, "the job to end", 30*time.Second, func() bool {
		got, _, _ := c.store.GetJob(j.ID)
		return got.State.Terminal()
	})
	got, _, _ := c.store.GetJob(j.ID)
	if got.State != model.StateLost || !strings.HasPrefix(got.Reason, "win-pc is offline since ") || !strings.Contains(got.Reason, "the job's 3600s ran out") {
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
	waitFor(t, "win-pc's link to drop", 20*time.Second, func() bool { return !c.hub.Connected("win-pc") })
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
