package coord

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// vmSilent is what a machine answers to a stop when its Linux VM doesn't.
const vmSilent = "couldn't confirm that it ended in the Linux VM (no answer)"

// unsurePC is a deadLink to win-pc, which answers every stop with said, beside
// a regular machine that would take its job at once.
func unsurePC(t *testing.T, said string) deadLink {
	t.Helper()
	shortWaits(t)
	setFor(t, &StopAgainWait, 200*time.Millisecond)
	c, winPC, server, drop, j := heldFleet(t, shippedJob(), "server", false)
	d := deadLink{c: c, host: winPC, other: server, name: "win-pc", j: j, drop: drop}
	d.answer(errors.New(said))
	return d
}

// answer has the machine answer stops with err from now on.
func (d deadLink) answer(err error) {
	d.host.mu.Lock()
	defer d.host.mu.Unlock()
	d.host.onStop = func(context.Context) error { return err }
	if err == nil {
		d.host.onStop = nil
	}
}

// unsure waits until status says that the job stays, and why.
func (d deadLink) unsure(t *testing.T, said string) {
	t.Helper()
	want := "Takt is stopping this job, but " + d.name + " can't say that it ended there, so it starts nowhere else and Takt asks again (" + said + "); takt cancel " + d.j.ID + " gives it up"
	waitFor(t, "status to say why the job stays", 20*time.Second, func() bool {
		st, err := d.c.Status()
		return err == nil && len(st.Running) == 1 && st.Running[0].Machine == d.name && st.Running[0].WaitReason == want
	})
}

// movesOn has the machine say that the run ended: only then the job starts a
// second time, wherever there is room.
func (d deadLink) movesOn(t *testing.T) {
	t.Helper()
	d.startedOnce(t)
	d.host.end(d.j.ID+"#1", worker.ExecResult{})
	d.other.end(d.j.ID+"#1", worker.ExecResult{})
	d.answer(nil)
	done := jobIn(t, d.c, d.j.ID, model.StateDone, 20*time.Second)
	if done.Requeues != 1 || done.Retries != 0 || done.StopUnheard || done.StopUnsure != "" {
		t.Errorf("got %+v", done)
	}
	if a, b := d.host.starts(), d.other.starts(); len(a)+len(b) != 2 {
		t.Errorf("win-pc started %v, the other machine %v", a, b)
	}
}

// A machine that can't say that a job it was told to stop has ended keeps the
// job, though another one has room, whatever Takt stopped it for: it started
// there beside its first run. Once the machine can say so, the stop takes
// effect. The log has the reason once, however often Takt asks.
func TestAnUnsureStopStartsNoSecondRun(t *testing.T) {
	jobsOff := func(d deadLink) { _, _ = d.c.StopUsing("win-pc", true) }
	for name, tc := range map[string]struct {
		said string
		stop func(d deadLink)
	}{
		"jobs off":                   {vmSilent, jobsOff},
		"what the VM can't end":      {"in the Linux VM: still there: container c9", jobsOff},
		"a process that doesn't end": {"still running: postgres (process 812)", jobsOff},
		"its lid closes":             {vmSilent, func(d deadLink) { d.c.setLid("win-pc", true, time.Now()) }},
		"it goes to sleep":           {vmSilent, func(d deadLink) { d.c.setAsleep("win-pc", true, time.Now()) }},
		"it is short of memory": {vmSilent, func(d deadLink) {
			m, _, _ := d.c.store.GetMachine("win-pc")
			d.c.requeue(d.j.ID, m, "a test", RequeueStopWait) // as scheduleTick does with what it sheds
		}},
	} {
		t.Run(name, func(t *testing.T) {
			d := unsurePC(t, tc.said)
			tc.stop(d)
			d.unsure(t, tc.said)
			time.Sleep(5 * StopAgainWait)
			d.unsure(t, tc.said)
			d.movesOn(t)
			log, _ := os.ReadFile(d.j.LogPath)
			for _, line := range []string{"takt: not all of this job is stopped on win-pc: " + tc.said, "takt: Takt is stopping this job, but win-pc can't say that it ended there"} {
				if strings.Count(string(log), line) != 1 {
					t.Errorf("not once %q in the log:\n%s", line, log)
				}
			}
		})
	}
}

// takt sleep --requeue says that the job didn't end, and leaves its machine awake.
func TestSleepRequeueStaysAwakeUnderAnUnsureStop(t *testing.T) {
	p := newSleepyPC(t, nil)
	setFor(t, &StopAgainWait, 200*time.Millisecond)
	p.f.mu.Lock()
	p.f.onStop = func(context.Context) error { return errors.New(vmSilent) }
	p.f.mu.Unlock()
	_, err := p.c.SleepRequeue("win-pc")
	if err == nil || !strings.HasPrefix(err.Error(), "win-pc didn't end "+p.j.ID+" within ") || p.slept.Load() != 0 {
		t.Fatalf("slept %d times: %v", p.slept.Load(), err)
	}
	if j := p.job(); j.State != model.StateRunning || j.StopUnsure != vmSilent || len(p.f.starts()) != 1 {
		t.Fatalf("started %v: %+v", p.f.starts(), j)
	}
}

// Such a job doesn't wait for ever: it ends when someone cancels it, or at its
// time limit, and starts nowhere else then either.
func TestAnUnsureStopEndsWithTheJob(t *testing.T) {
	for name, tc := range map[string]struct {
		end   func(t *testing.T, d deadLink)
		state model.JobState
	}{
		"cancelled": {func(t *testing.T, d deadLink) {
			if err := d.c.Cancel(d.j.ID, "a test"); err != nil {
				t.Fatal(err)
			}
		}, model.StateCancelled},
		"out of time": {func(t *testing.T, d deadLink) { passLimit(t, d.c, d.j) }, model.StateFailed},
	} {
		t.Run(name, func(t *testing.T) {
			d := unsurePC(t, vmSilent)
			if _, err := d.c.StopUsing("win-pc", true); err != nil {
				t.Fatal(err)
			}
			d.unsure(t, vmSilent)
			tc.end(t, d)
			if got := jobIn(t, d.c, d.j.ID, tc.state, 20*time.Second); tc.state == model.StateFailed && !strings.HasPrefix(got.Reason, "timeout after ") {
				t.Errorf("it says %q", got.Reason)
			}
			d.answer(nil)
			time.Sleep(5 * StopAgainWait)
			d.startedOnce(t)
		})
	}
}

// Its machine out of reach after such an answer, or asleep, the job stays with
// it, for longer than one that no stop was unsure of. Once the machine is back
// Takt goes on asking.
func TestAnUnsureStopOutlastsTheLink(t *testing.T) {
	for name, asleep := range map[string]bool{"out of reach": false, "asleep": true} {
		t.Run(name, func(t *testing.T) {
			d := unsurePC(t, vmSilent)
			if asleep {
				d.c.setAsleep("win-pc", true, time.Now())
			} else if _, err := d.c.StopUsing("win-pc", true); err != nil {
				t.Fatal(err)
			}
			d.unsure(t, vmSilent)
			d.drop()
			time.Sleep(5 * LinkReattachWait)
			if got, _, _ := d.c.store.GetJob(d.j.ID); got.State != model.StateRunning || got.Machine != "win-pc" {
				t.Fatalf("got %+v", got)
			}
			d.startedOnce(t)
			linkWorkerCalls(t, d.c, "win-pc", false, d.host.calls("win-pc"))
			d.unsure(t, vmSilent)
			d.movesOn(t)
		})
	}
}

// A coordinator that ends meanwhile leaves the next one to ask, and so does one
// that ends before the answer: the run's own result says then that it may go on.
func TestAnUnsureStopOutlastsTheCoordinator(t *testing.T) {
	setFor(t, &StopAgainWait, 200*time.Millisecond)
	for name, answered := range map[string]bool{"after the answer": true, "before it": false} {
		t.Run(name, func(t *testing.T) {
			dir, winPC, server := t.TempDir(), newFakeWorker(), newFakeWorker()
			c, drop := fakeFleet(t, dir, "win-pc", winPC)
			j, err := c.Submit(shippedJob())
			if err != nil {
				t.Fatal(err)
			}
			startedTimes(t, winPC, 1)
			d := deadLink{c: c, host: winPC, other: server, name: "win-pc", j: j}
			said := vmSilent
			asked := make(chan struct{}, 9)
			if answered {
				d.answer(errors.New(vmSilent))
			} else {
				d.loseStop(func(ctx context.Context) { asked <- struct{}{}; <-ctx.Done() })
				said = worker.RunnerGone + "; " + vmSilent
			}
			if _, err := c.StopUsing("win-pc", true); err != nil {
				t.Fatal(err)
			}
			if answered {
				d.unsure(t, vmSilent)
			} else {
				<-asked
			}
			c.Close()
			drop()
			winPC.end(j.ID+"#0", worker.ExecResult{ExitCode: 1, InfraError: worker.RunnerGone + "; " + vmSilent, VMGone: true, MayRun: true})
			d.answer(errors.New(said))

			next := aloneCoordinator(t, dir)
			linkWorkerCalls(t, next, "server", false, server.calls("server"))
			linkWorkerCalls(t, next, "win-pc", false, winPC.calls("win-pc"))
			d.c = next
			d.unsure(t, said)
			time.Sleep(5 * StopAgainWait)
			d.movesOn(t)
		})
	}
}

// Silence over a link that is up is no word that the run ended, nor is a link
// that goes under the stop. The first keeps the job there, the second for as
// long as any other job waits for its machine.
func TestASilentStopStartsNoSecondRunAtOnce(t *testing.T) {
	t.Run("the link is up", func(t *testing.T) {
		for name, stop := range map[string]func(d deadLink){
			"jobs off":       func(d deadLink) { _, _ = d.c.StopUsing("win-pc", true) },
			"its lid closes": func(d deadLink) { d.c.setLid("win-pc", true, time.Now()) },
		} {
			t.Run(name, func(t *testing.T) {
				d := unsurePC(t, vmSilent)
				setFor(t, &RequeueStopWait, 700*time.Millisecond)
				d.host.setSilent(true)
				stop(d)
				waitFor(t, "status to say why the job stays", 20*time.Second, func() bool {
					st, err := d.c.Status()
					return err == nil && len(st.Running) == 1 && strings.HasPrefix(st.Running[0].WaitReason, "win-pc didn't answer as Takt was stopping this job")
				})
				time.Sleep(time.Second)
				d.startedOnce(t)
			})
		}
	})
	t.Run("the link goes", func(t *testing.T) {
		d := unsurePC(t, vmSilent)
		setFor(t, &LinkReattachWait, 5*time.Second)
		d.loseStop(func(context.Context) { d.drop() })
		if _, err := d.c.StopUsing("win-pc", true); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "status to say what the job waits for", 20*time.Second, func() bool {
			st, err := d.c.Status()
			return err == nil && len(st.Running) == 1 && strings.Contains(st.Running[0].WaitReason, " unless it reconnects")
		})
		d.startedOnce(t)
		startedTimes(t, d.other, 1) // win-pc stays away
	})
}

// A machine whose lid closed is asleep once its link goes, and its job starts
// elsewhere then, without the wait for a machine that lost its network.
func TestASilentStopEndsWithAClosedLidsLink(t *testing.T) {
	d := unsurePC(t, vmSilent)
	setFor(t, &LinkReattachWait, time.Minute)
	d.host.setSilent(true)
	d.c.setLid("win-pc", true, time.Now())
	time.Sleep(3 * LidStopWait)
	d.startedOnce(t)
	d.drop()
	startedTimes(t, d.other, 1)
}

// A job whose earlier start may still run on its machine doesn't start there
// beside it: a link that broke then brings it back to the same machine, where
// Takt stops what came of that start first.
func TestAnUnsureStopBeforeAStartHoldsIt(t *testing.T) {
	setFor(t, &StopAgainWait, 200*time.Millisecond)
	f := newFakeWorker()
	f.onStop = func(context.Context) error { return errors.New(vmSilent) }
	c := aloneCoordinator(t, t.TempDir())
	j := shippedJob()
	j.ID, j.State, j.CreatedAt, j.LinkRequeues, j.LinkFailedSince = jobB, model.StateQueued, time.Now(), 1, time.Now()
	j.LogPath = t.TempDir() + "/job.log"
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
	d := deadLink{c: c, host: f, name: "win-pc", j: j}
	d.unsure(t, vmSilent)
	time.Sleep(5 * StopAgainWait)
	if s := f.starts(); len(s) != 0 {
		t.Fatalf("started %v", s)
	}
	d.answer(nil)
	startedTimes(t, f, 1)
}

// A machine that restarted lost its runs, however long its worker takes to say
// so: it first has the Linux VM end what may be left there, which can take
// longer than RunnerLostWithin.
func TestARunLostInARestartIsLostThoughTheVMIsSlow(t *testing.T) {
	setFor(t, &RunnerLostWithin, 100*time.Millisecond)
	setFor(t, &ShutdownWait, 100*time.Millisecond)
	f := newFakeWorker()
	c, drop := fakeFleet(t, t.TempDir(), "win-pc", f)
	j, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, f, 1)
	drop()
	waitFor(t, "win-pc's link to go", 20*time.Second, func() bool { return !c.hub.Connected("win-pc") })
	f.reboot()
	calls := f.calls("win-pc")
	attach := calls["attach"]
	calls["attach"] = link.Command(func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
		time.Sleep(700 * time.Millisecond) // the VM ends it
		return attach(ctx, args, in, out)
	})
	linkWorkerCalls(t, c, "win-pc", false, calls)
	startedTimes(t, f, 2)
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning || got.RunnerLost != 1 || got.Retries != 0 {
		t.Fatalf("got %+v", got)
	}
}
