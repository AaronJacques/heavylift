package coord

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// restartMachine is f's machine restarting: its link goes, its runs with
// it, and its worker dials in again. It returns what drops the new link.
func restartMachine(t *testing.T, c *Coordinator, name string, f *fakeWorker, drop context.CancelFunc) context.CancelFunc {
	t.Helper()
	f.reboot()
	drop()
	waitFor(t, name+"'s link to go", 20*time.Second, func() bool { return !c.hub.Connected(name) })
	return linkWorkerCalls(t, c, name, false, f.calls(name))
}

func startedTimes(t *testing.T, f *fakeWorker, n int) {
	t.Helper()
	waitFor(t, "the next start", 20*time.Second, func() bool { return len(f.starts()) == n })
	time.Sleep(50 * time.Millisecond) // its answer
}

// A machine that restarts (an update of its system) takes its jobs' runs
// with it, which says nothing about the jobs: they go back to the queue and
// run again, there if it is the only one. A job that goes through that
// time and again may be what restarts it: the third time it is lost.
func TestAJobSurvivesItsMachineRestarting(t *testing.T) {
	f := newFakeWorker()
	c, drop := fakeFleet(t, t.TempDir(), "win-pc", f)
	j, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 2; n++ {
		startedTimes(t, f, n)
		drop = restartMachine(t, c, "win-pc", f, drop)
		startedTimes(t, f, n+1)
		if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning || got.Retries != 0 || got.RunnerLost != n || len(got.TriedMachines) != 0 {
			t.Fatalf("after restart %d: %+v", n, got)
		}
	}
	restartMachine(t, c, "win-pc", f, drop)
	jobIn(t, c, j.ID, model.StateLost, 20*time.Second)
	if s := f.starts(); len(s) != 3 {
		t.Fatalf("started %v, want three times", s)
	}
}

// A PC that shuts down slowly (Windows restarting for an update) ends the run
// well before its link, so the worker still says that the run is gone. The
// job is no failure then: it runs once more after the restart, and not
// before, though its time ran out while the PC was away.
func TestAJobSurvivesItsMachineShuttingDownSlowly(t *testing.T) {
	f := newFakeWorker()
	c, drop := fakeFleet(t, t.TempDir(), "win-pc", f)
	asked := shippedJob()
	asked.TimeoutSec = 3
	j, err := c.Submit(asked)
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, f, 1)
	f.reboot()
	waitFor(t, "the run's end to be noticed", 20*time.Second, func() bool {
		log, _ := os.ReadFile(j.LogPath)
		return strings.Contains(string(log), "to see whether win-pc is shutting down")
	})
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning {
		t.Fatalf("while win-pc may be shutting down: %+v", got)
	}
	drop()
	queued := jobIn(t, c, j.ID, model.StateQueued, 20*time.Second)
	if queued.RunnerLost != 1 || queued.Retries != 0 || len(queued.TriedMachines) != 0 || !strings.Contains(queued.Reason, "shut down") {
		t.Fatalf("got %+v", queued)
	}
	time.Sleep(3 * time.Second) // past its time limit
	f.end(j.ID+"#1", worker.ExecResult{})
	linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
	jobIn(t, c, j.ID, model.StateDone, 20*time.Second)
	if s := f.starts(); len(s) != 2 {
		t.Fatalf("started %v, want once before and once after", s)
	}
}

// The same for a job in the PC's Linux VM, which may end before the runner:
// that one then still says that the VM went, before the link does or after
// the restart. The VM may have gone alone (wsl --shutdown while the network
// was away), so then nothing says that the PC restarted.
func TestAJobSurvivesItsLinuxVMGoingFirst(t *testing.T) {
	gone := worker.ExecResult{ExitCode: 1, InfraError: "Linux VM (WSL 2): exit status 1: ", VMGone: true}
	for name, linkFirst := range map[string]bool{"before the link": false, "after the restart": true} {
		t.Run(name, func(t *testing.T) {
			f := newFakeWorker()
			c, drop := fakeFleet(t, t.TempDir(), "win-pc", f)
			j, err := c.Submit(shippedJob())
			if err != nil {
				t.Fatal(err)
			}
			startedTimes(t, f, 1)
			goOn := make(chan struct{})
			if linkFirst {
				f.mu.Lock()
				f.onStop = func(context.Context) error { <-goOn; return nil } // the job stays in the queue
				f.mu.Unlock()
				drop()
				waitFor(t, "the link to go", 20*time.Second, func() bool { return !c.hub.Connected("win-pc") })
				f.end(j.ID+"#0", gone)
			} else {
				f.end(j.ID+"#0", gone)
				waitFor(t, "the VM's end to be noticed", 20*time.Second, func() bool {
					log, _ := os.ReadFile(j.LogPath)
					return strings.Contains(string(log), "to see whether win-pc is shutting down")
				})
				drop()
				jobIn(t, c, j.ID, model.StateQueued, 20*time.Second)
			}
			f.end(j.ID+"#1", worker.ExecResult{})
			linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
			if linkFirst {
				queued := jobIn(t, c, j.ID, model.StateQueued, 20*time.Second)
				close(goOn)
				if want := "win-pc's Linux VM ended, and this job's run with it; back to the queue"; queued.Reason != want {
					t.Errorf("reason %q, want %q", queued.Reason, want)
				}
			}
			if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.RunnerLost != 1 || done.Retries != 0 {
				t.Fatalf("got %+v", done)
			}
		})
	}
}

// The same when the coordinator was away while the machine restarted.
func TestAJobSurvivesItsMachineRestartingWithoutACoordinator(t *testing.T) {
	stateDir := t.TempDir()
	f := newFakeWorker()
	c, drop := fakeFleet(t, stateDir, "win-pc", f)
	j, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the start to be noted", 20*time.Second, func() bool {
		got, _, _ := c.store.GetJob(j.ID)
		return got.State == model.StateRunning && !got.Starting
	})
	c.Close()
	drop()
	f.reboot()
	f.end(j.ID+"#1", worker.ExecResult{})
	c, _ = fakeFleet(t, stateDir, "win-pc", f)
	if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.RunnerLost != 1 || done.Retries != 0 {
		t.Fatalf("got %+v", done)
	}
}

// A --here job isn't run again by itself, and a run that ends without a
// result while its machine stayed connected is a failure like before.
func TestARunnerLostOtherwiseIsNotRunAgain(t *testing.T) {
	setFor(t, &ShutdownWait, 300*time.Millisecond)
	here := shippedJob()
	here.Here, here.WorkDir, here.Submitter = true, "/srv/app", "win-pc"
	for _, tc := range []struct {
		name    string
		job     model.Job
		restart bool
		vmGone  bool
	}{{"here", here, true, false}, {"still connected", shippedJob(), false, false}, {"its VM alone", shippedJob(), false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeWorker()
			c, drop := fakeFleet(t, t.TempDir(), "win-pc", f)
			j, err := c.Submit(tc.job)
			if err != nil {
				t.Fatal(err)
			}
			startedTimes(t, f, 1)
			if tc.restart {
				restartMachine(t, c, "win-pc", f, drop)
			} else if tc.vmGone {
				f.end(j.ID+"#0", worker.ExecResult{ExitCode: 1, InfraError: "Linux VM (WSL 2): exit status 1: ", VMGone: true})
			} else {
				f.reboot()
			}
			if got := jobIn(t, c, j.ID, model.StateLost, 20*time.Second); got.RunnerLost != 0 || len(f.starts()) != 1 {
				t.Fatalf("started %v: %+v", f.starts(), got)
			}
		})
	}
}

// A run that ends without a result a while after the coordinator attached
// to it again ended under a machine that was there: that is a failure, not
// a restart of the machine.
func TestARunnerLostLongAfterTheLinkCameBackIsAFailure(t *testing.T) {
	setFor(t, &RunnerLostWithin, 300*time.Millisecond)
	setFor(t, &ShutdownWait, 300*time.Millisecond)
	f := newFakeWorker()
	c, drop := fakeFleet(t, t.TempDir(), "win-pc", f)
	j, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, f, 1)
	drop()
	waitFor(t, "the link to go", 20*time.Second, func() bool { return !c.hub.Connected("win-pc") })
	attached := make(chan struct{}, 9)
	calls := f.calls("win-pc")
	attach := calls["attach"]
	calls["attach"] = func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
		attached <- struct{}{}
		return attach(ctx, args, in, out)
	}
	linkWorkerCalls(t, c, "win-pc", false, calls)
	select {
	case <-attached:
	case <-time.After(20 * time.Second):
		t.Fatal("nobody attached again")
	}
	time.Sleep(600 * time.Millisecond)
	f.reboot()
	if got := jobIn(t, c, j.ID, model.StateLost, 20*time.Second); got.RunnerLost != 0 || len(f.starts()) != 1 {
		t.Fatalf("started %v: %+v", f.starts(), got)
	}
}

// A run that put something out did start, though the answer to its start
// was never noted: its machine restarting under it is counted.
func TestARunWithOutputIsNotOneThatNeverStarted(t *testing.T) {
	stateDir, j := runPastItsLimit(t, true)
	if err := os.WriteFile(attachOffsetPath(j.LogPath), []byte("5"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newFakeWorker()
	f.old = true // it can't say whether it took the start
	f.end(j.ID+"#1", worker.ExecResult{})
	c, _ := fakeFleet(t, stateDir, "win-pc", f)
	if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.RunnerLost != 1 {
		t.Fatalf("got %+v", done)
	}
}
