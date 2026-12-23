package coord

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// runPastItsLimit leaves, in a state directory, a job on win-pc whose time
// limit passed an hour ago, while no coordinator ran.
func runPastItsLimit(t *testing.T, starting bool) (string, model.Job) {
	t.Helper()
	stateDir := t.TempDir()
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	j := shippedJob()
	j.ID, j.State, j.Machine, j.Starting = "20261201-190411-d0c5fd09", model.StateRunning, "win-pc", starting
	j.LogPath, j.TimeoutSec = filepath.Join(c.logsDir, "20261201-190411-d0c5fd09.log"), 3600
	j.CreatedAt, j.StartedAt = time.Now().Add(-2*time.Hour), time.Now().Add(-2*time.Hour)
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	return stateDir, j
}

// A coordinator that was away past a job's time limit asks its machine how
// the run ended before it applies the limit: one that passed in time passed.
func TestALimitThatPassedUnseenAsksTheMachineFirst(t *testing.T) {
	for name, starting := range map[string]bool{"started": false, "starting": true} {
		t.Run(name, func(t *testing.T) {
			stateDir, j := runPastItsLimit(t, starting)
			// Its machine dials in a while after the coordinator is up.
			c := aloneCoordinator(t, stateDir)
			c.scheduleTick()
			f := newFakeWorker()
			f.running[j.ID+"#0"] = true
			f.end(j.ID+"#0", worker.ExecResult{PeakMemMB: 300})
			linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
			if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.PeakMemMB != 300 || len(f.starts()) != 0 {
				t.Fatalf("started %v: %+v", f.starts(), done)
			}
		})
	}
}

// One that never started goes back to the queue: its limit never began.
func TestALimitThatPassedUnseenRequeuesAJobThatNeverStarted(t *testing.T) {
	stateDir, j := runPastItsLimit(t, true)
	f := newFakeWorker()
	f.end(j.ID+"#1", worker.ExecResult{})
	c, _ := fakeFleet(t, stateDir, "win-pc", f)
	if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.Requeues != 1 || len(f.starts()) != 1 {
		t.Fatalf("started %v: %+v", f.starts(), done)
	}
}

// A run that is still going, or that its worker stopped at the limit, timed
// out all the same.
func TestALimitThatPassedUnseenStillHolds(t *testing.T) {
	setFor(t, &AskWait, time.Second)
	for _, name := range []string{"still running", "stopped by its worker"} {
		t.Run(name, func(t *testing.T) {
			stateDir, j := runPastItsLimit(t, false)
			f := newFakeWorker()
			f.running[j.ID+"#0"] = true
			if name != "still running" {
				f.end(j.ID+"#0", worker.ExecResult{ExitCode: 124, InfraError: worker.TimedOut})
			}
			c, _ := fakeFleet(t, stateDir, "win-pc", f)
			done := jobIn(t, c, j.ID, model.StateFailed, 20*time.Second)
			if done.ExitCode != 124 || done.Reason != "timeout after 3600s" || done.WasteCause != "timeout" {
				t.Fatalf("got %+v", done)
			}
		})
	}
}

// The same while the coordinator runs and only the link is down.
func TestALimitThatPassesWithTheLinkDownAsksTheMachineFirst(t *testing.T) {
	f := newFakeWorker()
	c, drop := fakeFleet(t, t.TempDir(), "win-pc", f)
	asked := shippedJob()
	asked.TimeoutSec = 3
	j, err := c.Submit(asked)
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, f, 1)
	drop()
	waitFor(t, "the link to go", 20*time.Second, func() bool { return !c.hub.Connected("win-pc") })
	f.end(j.ID+"#0", worker.ExecResult{PeakMemMB: 300})
	time.Sleep(3 * time.Second)
	c.scheduleTick()
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning {
		t.Fatalf("with its machine away the job is %s: %s", got.State, got.Reason)
	}
	linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
	if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.PeakMemMB != 300 {
		t.Fatalf("got %+v", done)
	}
}

// A network that goes away shortly before the limit leaves a link that
// looks up for a while. A run that passed in time keeps its result, and one
// that is still going is stopped once its machine is back.
func TestALimitThatPassesOnASilentLinkAsksTheMachineFirst(t *testing.T) {
	setFor(t, &LimitAnswerWait, 300*time.Millisecond)
	for name, passed := range map[string]bool{"passed in time": true, "still running": false} {
		t.Run(name, func(t *testing.T) {
			f := newFakeWorker()
			c, drop := fakeFleet(t, t.TempDir(), "win-pc", f)
			asked := shippedJob()
			asked.TimeoutSec = 3
			j, err := c.Submit(asked)
			if err != nil {
				t.Fatal(err)
			}
			startedTimes(t, f, 1)
			f.setSilent(true)
			if passed {
				f.end(j.ID+"#0", worker.ExecResult{PeakMemMB: 300})
			}
			waitFor(t, "the limit to pass", 20*time.Second, func() bool {
				log, _ := os.ReadFile(j.LogPath)
				return strings.Contains(string(log), "time limit passed, and win-pc doesn't answer")
			})
			if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning {
				t.Fatalf("with its machine out of reach the job is %s: %s", got.State, got.Reason)
			}
			drop()
			f.setSilent(false)
			linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
			if passed {
				if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.PeakMemMB != 300 {
					t.Fatalf("got %+v", done)
				}
				return
			}
			done := jobIn(t, c, j.ID, model.StateFailed, 20*time.Second)
			if done.ExitCode != 124 || done.WasteCause != "timeout" || len(f.stops()) != 1 {
				t.Fatalf("stopped %v: %+v", f.stops(), done)
			}
		})
	}
}

// The network may be back just as the limit passes, before the end of a run
// that passed in time got through: the machine has its result, and it counts.
func TestAResultStillOnItsWayAtTheLimitCounts(t *testing.T) {
	f := newFakeWorker()
	c := aloneCoordinator(t, t.TempDir())
	calls := f.calls("win-pc")
	attach := calls["attach"]
	var attached atomic.Int32
	calls["attach"] = func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
		if attached.Add(1) == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return attach(ctx, args, in, out)
	}
	linkWorkerCalls(t, c, "win-pc", false, calls)
	asked := shippedJob()
	asked.TimeoutSec = 2
	j, err := c.Submit(asked)
	if err != nil {
		t.Fatal(err)
	}
	f.end(j.ID+"#0", worker.ExecResult{PeakMemMB: 300})
	if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.PeakMemMB != 300 || len(f.stops()) != 0 {
		t.Fatalf("stopped %v: %+v", f.stops(), done)
	}
}

// A machine whose link is up but that never says how a job past its limit
// stands doesn't keep it running for good.
func TestAMachineThatNeverAnswersDoesntHoldAJobPastItsLimit(t *testing.T) {
	setFor(t, &LimitAnswerWait, 200*time.Millisecond)
	setFor(t, &AskWait, time.Second)
	f := newFakeWorker()
	c, _ := fakeFleet(t, t.TempDir(), "win-pc", f)
	asked := shippedJob()
	asked.TimeoutSec = 2
	j, err := c.Submit(asked)
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, f, 1)
	f.setSilent(true)
	jobIn(t, c, j.ID, model.StateFailed, 25*time.Second) // its stop waits 5 s for an answer
}

// What is left of a run past its time limit is the reaper's at once: the
// stop may not have reached its machine. Any other failed job's daemons
// live on for a while.
func TestTheReaperEndsARunPastItsLimit(t *testing.T) {
	c := submitCoordinator(t)
	for id, waste := range map[string]string{"20261201-190411-d0c5fd09": "timeout", "20261201-190412-d0c5fd09": ""} {
		j := shippedJob()
		j.ID, j.State, j.Machine, j.WasteCause, j.EndedAt = id, model.StateFailed, "win-pc", waste, time.Now()
		if err := c.store.SaveJob(j); err != nil {
			t.Fatal(err)
		}
	}
	keep, ok := c.reapKeep()
	if !ok || len(keep["win-pc"]) != 1 || keep["win-pc"][0] != "20261201-190412-d0c5fd09-r0" {
		t.Fatalf("kept %v, want the job that failed by itself", keep)
	}
}

// oldRunning and oldQueued are jobs as Takt 0.4.0 stored them, before a job
// kept whether it was starting, how its command ended or its submit's hash.
const (
	oldRunning = `{"id":"20261201-190411-d0c5fd09","command":"true","work_dir":"/srv/webapp","repo_id":"app-1","snapshot_ref":"refs/takt/snap-1","artifacts":["out.txt"],"submitter":"laptop","project":"webapp","kind":"render","needs":{"cores":1,"mem_mb":128},"priority":2,"dedupe_key":"k1","timeout_sec":3600,"state":"running","machine":"win-pc","exit_code":0,"retries":0,"tried_at":"0001-01-01T00:00:00Z","reserved_mem_mb":128,"reserved_cores":1,"log_path":"LOG","created_at":"2026-12-01T19:04:11Z","started_at":"2026-12-01T19:04:11Z","ended_at":"0001-01-01T00:00:00Z","link_failed_since":"0001-01-01T00:00:00Z"}`
	oldQueued  = `{"id":"20261201-190412-d0c5fd09","command":"true","detached":true,"submitter":"laptop","project":"webapp","kind":"unit","needs":{"cores":1,"mem_mb":128},"priority":2,"timeout_sec":3600,"state":"queued","exit_code":0,"retries":0,"tried_at":"0001-01-01T00:00:00Z","log_path":"LOG","created_at":"2026-12-01T19:04:11Z","started_at":"0001-01-01T00:00:00Z","ended_at":"0001-01-01T00:00:00Z","link_failed_since":"0001-01-01T00:00:00Z"}`
)

// An update to this version finds jobs an older coordinator stored: the
// running one ends as its run did, with its artifacts, and the queued one runs.
func TestJobsOfAnOlderCoordinatorAreCarriedOn(t *testing.T) {
	stateDir := t.TempDir()
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	logs := c.logsDir
	c.Close()
	dbs, _ := filepath.Glob(filepath.Join(stateDir, "*.db"))
	if len(dbs) != 1 {
		t.Fatalf("databases: %v", dbs)
	}
	db, err := sql.Open("sqlite", dbs[0])
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{"20261201-190411-d0c5fd09": oldRunning, "20261201-190412-d0c5fd09": oldQueued}
	for id, data := range ids {
		state := "queued"
		machine := ""
		if data == oldRunning {
			state, machine = "running", "win-pc"
		}
		data = strings.Replace(data, `"LOG"`, `"`+filepath.ToSlash(filepath.Join(logs, id+".log"))+`"`, 1)
		if _, err := db.Exec(`INSERT INTO jobs(id, state, priority, machine, created_at, data) VALUES(?, ?, 2, ?, 1796151851, ?)`, id, state, machine, data); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	f := newFakeWorker()
	f.running["20261201-190411-d0c5fd09#0"] = true
	for id := range ids {
		f.end(id+"#0", worker.ExecResult{PeakMemMB: 300})
	}
	f.collect = func(context.Context, int) ([]byte, error) {
		return artifactsTar(t, map[string]string{"out.txt": "x"}), nil
	}
	c, _ = fakeFleet(t, stateDir, "win-pc", f)
	for id := range ids {
		if done := jobIn(t, c, id, model.StateDone, 20*time.Second); done.PeakMemMB != 300 || done.ArtifactsMissing != "" {
			t.Errorf("got %+v", done)
		}
	}
	if s := f.starts(); len(s) != 1 || s[0] != "20261201-190412-d0c5fd09#0" {
		t.Errorf("started %v, want the queued job alone", s)
	}
}
