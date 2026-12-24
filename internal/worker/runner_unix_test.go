//go:build !windows

package worker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests stop jobs that run as they do on a worker: StartDetached
// starts a runner in a session of its own. The runner is this test's own
// program as takt (actAsTakt), with a shorter grace.

// runnerGrace is the stop grace of a job started with startJob.
const runnerGrace = 700 * time.Millisecond

// actAsTakt is takt worker, in the runner of a test's job.
func actAsTakt() {
	stopGrace = runnerGrace
	systemdScopes = func() bool { return false }
	os.Exit(RunCLI(os.Args[2:]))
}

// daemon is a shell function that starts a process as daemon <name>, which
// ignores TERM, holds none of the job's output and writes its id to
// $D/<name>. With "apart" it is in a group of its own.
const daemon = `daemon() {
	perl -e '$SIG{TERM} = "IGNORE"; setpgrp if $ARGV[1]; open F, ">", "$ENV{D}/$ARGV[0].new"; print F $$; close F; rename "$ENV{D}/$ARGV[0].new", "$ENV{D}/$ARGV[0]"; sleep 120' "$@" >/dev/null 2>&1 </dev/null &
	until [ -e "$D/$1" ]; do sleep 0.02; done
}
`

// orphan starts the daemon orphan, whose parent is gone and which has left
// the job's group: only its session says that it is the job's.
const orphan = `(daemon orphan apart)
`

// ownJob is job as this run of the tests names it: a stop finds a job's
// processes all over the machine by its name, those of the same test running
// in another checkout too. An id of the coordinator's kind stays one.
func ownJob(job string) string {
	if coordinatorJobID.MatchString(job) {
		return fmt.Sprintf("%s-%06d-%s", job[:8], os.Getpid()%1000000, job[16:])
	}
	return fmt.Sprintf("%s-%d", job, os.Getpid())
}

// startJob starts command as a job on this machine, with $D a folder of its
// own, and returns that folder, the job's runtime directory and its runner.
func startJob(t *testing.T, job, command string, timeoutSec int) (dir, run string, runner int) {
	t.Helper()
	if hasSystemdUser() {
		t.Skip("systemd stops the jobs here")
	}
	t.Setenv("TAKT_WORKER_BIN", os.Args[0])
	shortStopGrace(t)
	dir = t.TempDir()
	run = JobRuntimeDir(job, 0)
	t.Cleanup(func() {
		names, _ := filepath.Glob(filepath.Join(dir, "*"))
		for _, name := range names {
			if raw, _ := os.ReadFile(name); len(raw) > 0 {
				if pid, err := strconv.Atoi(string(raw)); err == nil && pid > 1 {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
		_ = os.RemoveAll(run)
	})
	if err := StartDetached(ExecRequest{JobID: job, Command: daemon + command, WorkDir: dir, Env: []string{"D=" + dir}, TimeoutSec: timeoutSec}); err != nil {
		t.Fatal(err)
	}
	return dir, run, readPIDFile(run)
}

// ended waits for the runner to end.
func ended(t *testing.T, runner int) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); processRunning(runner); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the runner never ended")
		}
	}
}

// gone checks that the named daemons have ended.
func gone(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		pid := jobPID(t, dir, name)
		for end := time.Now().Add(300 * time.Millisecond); processRunning(pid); time.Sleep(20 * time.Millisecond) { // init reaps it
			if time.Now().After(end) {
				t.Errorf("the job's %s outlived its stop", name)
				break
			}
		}
	}
}

// A job over its time limit is gone, all of it, once its runner is: nothing
// would kill the rest after that.
func TestRunnerEndsAJobOverItsTimeWhole(t *testing.T) {
	// The job's shell ends at TERM, long before the grace is up.
	t.Run("a child that ignores TERM", func(t *testing.T) {
		dir, run, runner := startJob(t, ownJob("time-child"), "daemon child\nsleep 60", 2)
		jobPID(t, dir, "child")
		ended(t, runner)
		gone(t, dir, "child")
		if raw, _ := os.ReadFile(filepath.Join(run, "result.json")); !strings.Contains(string(raw), `"timeout"`) {
			t.Fatalf("result %s", raw)
		}
	})
	t.Run("an orphan in a group of its own", func(t *testing.T) {
		dir, run, runner := startJob(t, ownJob("time-orphan"), orphan+"sleep 60", 2)
		jobPID(t, dir, "orphan")
		ended(t, runner)
		gone(t, dir, "orphan")
		if raw, _ := os.ReadFile(filepath.Join(run, "result.json")); !strings.Contains(string(raw), `"timeout"`) {
			t.Fatalf("result %s", raw)
		}
	})
}

// takt cancel finds what left the job's group and lost its parent.
func TestStopFindsAnOrphanByItsSession(t *testing.T) {
	dir, _, runner := startJob(t, ownJob("stop-orphan"), orphan+"echo $$ > $D/up; sleep 60", 0)
	jobPID(t, dir, "up")
	if err := StopAttempt(ownJob("stop-orphan"), 0); err != nil {
		t.Fatal(err)
	}
	ended(t, runner)
	gone(t, dir, "orphan")
}

// Every process of a job gets TERM once: at a second one some programs quit
// with their cleanup undone.
func TestStopSendsTermOnce(t *testing.T) {
	const n = 30
	dir, _, runner := startJob(t, ownJob("stop-once"), fmt.Sprintf(`for i in $(seq %d); do
	perl -e '$SIG{TERM} = sub { open F, ">>", "$ENV{D}/terms"; syswrite F, "$ARGV[0]\n"; close F }; open F, ">", "$ENV{D}/up$ARGV[0]"; close F; $end = time + 60; select undef, undef, undef, 0.01 while time < $end' $i >/dev/null 2>&1 &
done
wait`, n), 0)
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if up, _ := filepath.Glob(filepath.Join(dir, "up*")); len(up) == n {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the job never came up")
		}
	}
	// Two TERMs sent at once arrive as one. So between the one to the job's
	// group and any to its processes come a million groups nobody has.
	job := treeTargets(listProcs(), runner, 0)
	for i := range 1_000_000 {
		job.groups = append(job.groups, 1<<30+i)
	}
	job.signal(syscall.SIGTERM)
	var got []string
	for end := time.Now().Add(30 * time.Second); len(got) < n && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		raw, _ := os.ReadFile(filepath.Join(dir, "terms"))
		got = strings.Fields(string(raw))
	}
	job.groups = job.groups[:len(job.groups)-1_000_000]
	job.signal(syscall.SIGKILL)
	ended(t, runner)
	raw, _ := os.ReadFile(filepath.Join(dir, "terms"))
	got = strings.Fields(string(raw))
	slices.Sort(got)
	if all := len(got); all < n || len(slices.Compact(got)) != all {
		t.Fatalf("%d processes got %d TERMs", n, all)
	}
}

// A job whose runner died is stopped all the same, by takt cancel and by the
// reaper, which then also names it.
func TestAJobWithoutItsRunnerIsStoppedWhole(t *testing.T) {
	noOtherReapers(t)
	for _, c := range []struct {
		how, job string
		stop     func(t *testing.T, job string)
	}{
		{"cancel", ownJob("20991231-000000-0000dea1"), func(t *testing.T, job string) {
			if err := Stop(job); err != nil {
				t.Fatal(err)
			}
		}},
		{"reap", ownJob("20991231-000000-0000dea2"), func(t *testing.T, job string) {
			key := AttemptKey(job, 0)
			if res := Reap(map[string]bool{key: true}, 0, ""); len(res.Reaped) != 0 {
				t.Fatalf("reaped %v, which it was told to keep", res.Reaped)
			}
			if res := Reap(nil, 0, ""); !slices.Equal(res.Reaped, []string{key}) {
				t.Fatalf("reaped %v", res.Reaped)
			}
		}},
	} {
		t.Run(c.how, func(t *testing.T) {
			dir, run, runner := startJob(t, c.job, orphan+"daemon child\necho $$ > $D/shell; sleep 60; :", 0)
			jobPID(t, dir, "shell")
			// A second on, so that all of it started before the runner's last sign.
			seen := time.Now()
			for end := seen.Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				if st, err := os.Stat(filepath.Join(run, aliveFile)); err == nil && st.ModTime().After(seen) {
					break
				}
				if time.Now().After(end) {
					t.Fatal("the runner gave no sign of life")
				}
			}
			if err := syscall.Kill(runner, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			ended(t, runner)
			for _, name := range []string{"shell", "child", "orphan"} {
				if !processRunning(jobPID(t, dir, name)) {
					t.Fatalf("the job's %s went with its runner: this shows nothing", name)
				}
			}
			c.stop(t, c.job)
			gone(t, dir, "shell", "child", "orphan")
		})
	}
}

// A job that ended by itself can leave something running on purpose, as
// takt run --here -- sh -c 'npm run dev &' does: the reaper never takes it.
func TestReapLeavesWhatAFinishedJobLeftRunning(t *testing.T) {
	noOtherReapers(t)
	job := ownJob("20991231-000000-0000fee1")
	dir, run, runner := startJob(t, job, "daemon server\n"+orphan, 0)
	ended(t, runner)
	if !fileExists(filepath.Join(run, "result.json")) {
		t.Fatal("no result")
	}
	if leftSession(run, listProcs()) == 0 {
		t.Fatal("nothing is left in the job's session: this shows nothing")
	}
	if res := Reap(nil, 0, ""); len(res.Reaped) != 0 {
		t.Errorf("reaped %v", res.Reaped)
	}
	for _, name := range []string{"server", "orphan"} {
		if !processRunning(jobPID(t, dir, name)) {
			t.Errorf("the reaper took the job's %s", name)
		}
	}
}

// A runner's number, and with it that of its session, goes to someone else
// in time. Their processes are never a job's, whether their session's leader
// is still there or not.
func TestASessionWithAnOldRunnersNumberIsLeftAlone(t *testing.T) {
	noOtherReapers(t)
	job := ownJob("20991231-000000-0000a11e")
	run := JobRuntimeDir(job, 0)
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run) })
	dir := t.TempDir()
	leader := exec.Command("sh", "-c", daemon+"daemon theirs apart; sleep 60; :")
	leader.Env = append(os.Environ(), "D="+dir)
	detachProcess(leader)
	if err := leader.Start(); err != nil {
		t.Fatal(err)
	}
	theirs := jobPID(t, dir, "theirs")
	t.Cleanup(func() {
		_ = syscall.Kill(-leader.Process.Pid, syscall.SIGKILL)
		_ = syscall.Kill(theirs, syscall.SIGKILL)
	})

	// The job ran, and ended, an hour ago.
	for _, name := range []string{"req.json", "pid", aliveFile} {
		p := filepath.Join(run, name)
		if err := os.WriteFile(p, []byte(strconv.Itoa(leader.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-time.Hour)
		if name == aliveFile {
			at = at.Add(time.Minute)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string) {
		t.Helper()
		if res := Reap(nil, 0, ""); len(res.Reaped) != 0 {
			t.Errorf("%s: reaped %v", when, res.Reaped)
		}
		if err := Stop(job); err != nil {
			t.Fatal(err)
		}
		if !processRunning(theirs) {
			t.Fatalf("%s: stopped someone else's process", when)
		}
	}
	check("its leader there")
	_ = leader.Process.Kill()
	_ = leader.Wait()
	check("its leader gone")
}

// noOtherReapers keeps Reap from this machine's real scopes, containers and
// VMs.
func noOtherReapers(t *testing.T) {
	bases, containers, macs, windows := cgroupBases, ReapContainers, ReapMacVMs, ReapWindowsVMs
	cgroupBases = func() []string { return nil }
	ReapContainers, ReapMacVMs, ReapWindowsVMs = nil, nil, nil
	t.Cleanup(func() { cgroupBases, ReapContainers, ReapMacVMs, ReapWindowsVMs = bases, containers, macs, windows })
}
