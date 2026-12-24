package coord

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// setFor sets a package's variable for the length of a test.
func setFor[T any](t *testing.T, v *T, to T) {
	old := *v
	*v = to
	t.Cleanup(func() { *v = old })
}

// aloneCoordinator is a coordinator on stateDir, its loops running, that no
// machine has dialed in to.
func aloneCoordinator(t *testing.T, stateDir string) *Coordinator {
	t.Helper()
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !c.isStopping() {
			c.Close()
		}
	})
	c.probeFn, c.limits = linuxProbe, newTestClock()
	c.StartLoops()
	return c
}

// stopWhileCollecting stops the coordinator of a run on win-pc that ended
// with res while its artifacts come back, and returns its state directory
// and the job.
func stopWhileCollecting(t *testing.T, f *fakeWorker, res worker.ExecResult) (string, model.Job) {
	t.Helper()
	stateDir, c, drop, j := passedRun(t, f, time.Hour, func(ctx context.Context, n int) ([]byte, error) {
		if n == 1 {
			return hang(ctx)
		}
		return artifactsTar(t, map[string]string{"out.txt": "x"}), nil
	}, res)
	waitFor(t, "the first collection", 20*time.Second, func() bool { return f.collected() == 1 })
	c.Close()
	drop()
	return stateDir, j
}

// A job whose command ended before the coordinator restarted ends as the
// command did, though its machine stays away for good: it isn't left
// running with nobody following it, and doesn't run again.
func TestAnEndedCommandDecidesTheJobWithoutItsMachine(t *testing.T) {
	setFor(t, &LinkReattachWait, time.Second)
	setFor(t, &ArtifactRetryFor, 2*time.Second)
	for _, tc := range []struct {
		name   string
		res    worker.ExecResult
		state  model.JobState
		reason string
	}{
		{"passed", worker.ExecResult{PeakMemMB: 300, AvgCPUCores: 1.5}, model.StateDone, ""},
		{"failed", worker.ExecResult{ExitCode: 3, PeakMemMB: 300, AvgCPUCores: 1.5}, model.StateFailed, "exit 3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeWorker()
			stateDir, j := stopWhileCollecting(t, f, tc.res)
			c := aloneCoordinator(t, stateDir)
			done := jobIn(t, c, j.ID, tc.state, 20*time.Second)
			if done.ExitCode != tc.res.ExitCode || done.Reason != tc.reason || done.PeakMemMB != 300 || done.AvgCPUCores != 1.5 ||
				!strings.Contains(done.ArtifactsMissing, "win-pc") || done.Requeues != 0 || done.Result != nil {
				t.Fatalf("got %+v", done)
			}
		})
	}
}

// The machine restarted too and lost the run: the result kept with the job
// stands, and only its artifacts are asked for.
func TestAnEndedCommandOutlivesItsRun(t *testing.T) {
	f := newFakeWorker()
	stateDir, j := stopWhileCollecting(t, f, worker.ExecResult{PeakMemMB: 300})
	f.reboot()
	c, _ := fakeFleet(t, stateDir, "win-pc", f)
	done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second)
	if done.ArtifactsMissing != "" || done.PeakMemMB != 300 || f.collected() != 2 || len(f.starts()) != 0 {
		t.Fatalf("%d collections, started %v: %+v", f.collected(), f.starts(), done)
	}
}

// Its machine left the fleet while the coordinator was away.
func TestAnEndedCommandDecidesTheJobOfARemovedMachine(t *testing.T) {
	setFor(t, &ArtifactRetryFor, time.Second)
	f := newFakeWorker()
	stateDir, j := stopWhileCollecting(t, f, worker.ExecResult{})
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.store.DeleteMachine("win-pc"); err != nil {
		t.Fatal(err)
	}
	c.Close()
	c = aloneCoordinator(t, stateDir)
	if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.ArtifactsMissing == "" {
		t.Fatalf("got %+v", done)
	}
}

// A job stored with its command ended and no result, as a build before
// Result left it: the machine is asked for the result, and when it stays
// away the job is lost, neither running for good nor run again.
func TestAnEndedCommandWithoutAResultAsksItsMachine(t *testing.T) {
	setFor(t, &LinkReattachWait, time.Second)
	for name, back := range map[string]bool{"back": true, "away": false} {
		t.Run(name, func(t *testing.T) {
			f := newFakeWorker()
			stateDir, j := stopWhileCollecting(t, f, worker.ExecResult{})
			c, err := New(Config{StateDir: stateDir})
			if err != nil {
				t.Fatal(err)
			}
			old, _, _ := c.store.GetJob(j.ID)
			if old.Result == nil || old.CommandEndedAt.IsZero() {
				t.Fatalf("nothing kept: %+v", old)
			}
			old.Result = nil
			if err := c.store.SaveJob(old); err != nil {
				t.Fatal(err)
			}
			c.Close()
			if back {
				c, _ = fakeFleet(t, stateDir, "win-pc", f)
				jobIn(t, c, j.ID, model.StateDone, 20*time.Second)
				return
			}
			c = aloneCoordinator(t, stateDir)
			if done := jobIn(t, c, j.ID, model.StateLost, 20*time.Second); done.Requeues != 0 || !strings.Contains(done.Reason, "its command ended") {
				t.Fatalf("got %+v", done)
			}
		})
	}
}

// A job that passed in a Windows VM whose worker doesn't come back after a
// coordinator restart ends as passed: running it again would do it twice.
func TestAnEndedCommandInALostWindowsVMIsNotRunAgain(t *testing.T) {
	setFor(t, &LinkReattachWait, 200*time.Millisecond)
	setFor(t, &ArtifactRetryFor, 200*time.Millisecond)
	c, _, j := restartWithVMJob(t, true)
	var stops vmStops
	c.stopWinVMFn = stops.stop
	j.Artifacts, j.WorkDir, j.Submitter = []string{"out.txt"}, t.TempDir(), "laptop"
	j.CommandEndedAt, j.Result = time.Now(), &model.RunResult{PeakMemMB: 300}
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	c.reattachRunningJobs("")
	got := waitJob(t, c, j.ID, func(j model.Job) bool { return j.State != model.StateRunning })
	if got.State != model.StateDone || got.Attempt() != 0 || got.PeakMemMB != 300 || !strings.Contains(got.ArtifactsMissing, "workstation") {
		t.Fatalf("job %+v", got)
	}
	if want := []string{"workstation " + j.ID + " r0"}; fmt.Sprint(stops.list()) != fmt.Sprint(want) {
		t.Fatalf("destroyed %v, want %v", stops.list(), want)
	}
}

// A new attempt has nothing of the last one's end: it has a time limit
// again, and may go back to the queue.
func TestANewAttemptForgetsHowTheLastEnded(t *testing.T) {
	j := model.Job{State: model.StateRunning, TimeoutSec: 60, CommandEndedAt: time.Now(), Result: &model.RunResult{}, ArtifactsMissing: "gone"}
	backToQueue(&j)
	j.StartedAt = time.Now()
	if j.Deadline().IsZero() || j.Result != nil || j.ArtifactsMissing != "" {
		t.Fatalf("got %+v", j)
	}
}

// A failed job's group stops as soon as its command failed, not only once
// its artifacts are here or given up.
func TestAFailedCommandStopsItsGroupBeforeItsArtifactsAreHere(t *testing.T) {
	f := newFakeWorker()
	stateDir, j := stopWhileCollecting(t, f, worker.ExecResult{ExitCode: 3})
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	j, _, _ = c.store.GetJob(j.ID)
	j.GroupID = "pr-88"
	sibling := shippedJob()
	sibling.ID, sibling.GroupID, sibling.State, sibling.CreatedAt = "20261201-190412-d0c5fd09", "pr-88", model.StateQueued, j.CreatedAt
	sibling.LogPath = filepath.Join(c.logsDir, sibling.ID+".log") // it may start before the group stops
	for _, j := range []model.Job{j, sibling} {
		if err := c.store.SaveJob(j); err != nil {
			t.Fatal(err)
		}
	}
	c.Close()
	c = aloneCoordinator(t, stateDir) // its artifacts can't come
	if got := jobIn(t, c, sibling.ID, model.StateCancelled, 10*time.Second); !strings.Contains(got.Reason, "fail-fast") {
		t.Fatalf("got %+v", got)
	}
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning {
		t.Fatalf("the failed job is %s before its artifacts were given up", got.State)
	}
}

// A fix submitted under the same group while the failed job's artifacts
// come back runs: neither a coordinator that restarts meanwhile nor the
// failed job's own end cancels it.
func TestAJobSubmittedAfterItsGroupFailedRuns(t *testing.T) {
	f := newFakeWorker()
	release := make(chan struct{})
	collect := func(ctx context.Context, n int) ([]byte, error) {
		if n == 1 {
			return hang(ctx)
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return artifactsTar(t, map[string]string{"out.txt": "x"}), ctx.Err()
	}
	stateDir, c, drop, failed := passedRun(t, f, time.Hour, collect, worker.ExecResult{ExitCode: 3})
	waitFor(t, "the first collection", 20*time.Second, func() bool { return f.collected() == 1 })
	c.mu.Lock()
	failed, _, _ = c.store.GetJob(failed.ID)
	failed.GroupID = "pr-88"
	err := c.store.SaveJob(failed)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	asked := shippedJob()
	asked.GroupID = "pr-88"
	fix, err := c.Submit(asked)
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, f, 1)
	c.Close()
	drop()
	c, _ = fakeFleet(t, stateDir, "win-pc", f)
	waitFor(t, "the second collection", 20*time.Second, func() bool { return f.collected() == 2 })
	if got, _, _ := c.store.GetJob(fix.ID); got.State != model.StateRunning {
		t.Fatalf("after the restart the fix is %s: %s", got.State, got.Reason)
	}
	close(release)
	jobIn(t, c, failed.ID, model.StateFailed, 20*time.Second)
	if got, _, _ := c.store.GetJob(fix.ID); got.State != model.StateRunning {
		t.Fatalf("the fix is %s: %s", got.State, got.Reason)
	}
	f.end(fix.ID+"#0", worker.ExecResult{})
	jobIn(t, c, fix.ID, model.StateDone, 20*time.Second)
}
