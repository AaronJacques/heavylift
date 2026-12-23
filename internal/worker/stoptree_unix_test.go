//go:build !windows

package worker

import (
	"context"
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

// forkOn goes on forking, with a few dozen children at a time.
const forkOn = `while :; do sleep 60 & p="$p $!"; [ $((n += 1)) -lt 40 ] || { kill -9 $p; n=0 p=; } 2>/dev/null; done`

// restlessJob is a job that ignores TERM and goes on forking, so a KILL
// always meets a child being forked. It writes its own id to $1/job, and to
// $1/apart that of a child in a session of its own.
const restlessJob = `trap '' TERM
perl -MPOSIX -e 'setsid; open F, ">", shift; print F $$; close F; sleep 60' "%[1]s/apart" &
until [ -s "%[1]s/apart" ]; do sleep 0.01; done
echo $$ > "%[1]s/job"
%[2]s
%[3]s`

func jobPID(t *testing.T, dir, name string) int {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if raw, _ := os.ReadFile(filepath.Join(dir, name)); len(raw) > 0 {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				return pid
			}
		}
	}
	t.Fatalf("the job never wrote %s", name)
	return 0
}

// nothingLeft checks that the job's group and its child apart are gone.
func nothingLeft(t *testing.T, round, group, apart int) {
	t.Helper()
	for end := time.Now().Add(300 * time.Millisecond); ; time.Sleep(10 * time.Millisecond) { // init reaps the last of them
		inGroup, alone := syscall.Kill(-group, 0) == nil, apart > 0 && syscall.Kill(apart, 0) == nil
		if !inGroup && !alone {
			return
		}
		if time.Now().After(end) {
			_ = syscall.Kill(-group, syscall.SIGKILL)
			if apart > 0 {
				_ = syscall.Kill(apart, syscall.SIGKILL)
			}
			t.Fatalf("round %d: the job outlived its stop (its group %v, its child in another session %v)", round, inGroup, alone)
		}
	}
}

func shortStopGrace(t *testing.T) {
	old := stopGrace
	stopGrace = 50 * time.Millisecond
	t.Cleanup(func() { stopGrace = old })
}

// Exec kills a job over its cap whole, a child it is just forking included.
func TestExecKillsAForkingJobWhole(t *testing.T) {
	oldPoll := oomPollInterval
	oomPollInterval = time.Millisecond
	t.Cleanup(func() { oomPollInterval = oldPoll })
	oldScopes, oldDir := systemdScopes, jobCgroupDir
	systemdScopes = func() bool { return false }
	t.Cleanup(func() { systemdScopes, jobCgroupDir = oldScopes, oldDir })
	for i := range 40 {
		dir := t.TempDir()
		cg := fakeCgroup(t, filepath.Join(dir, "takt-kill-test-r0.scope"), 0)
		jobCgroupDir = func(string, string) string { return cg }
		// No child apart: a real cgroup has that one too.
		cmd := fmt.Sprintf(`echo $$ > %[1]s/job; (sleep 0.0%[2]d; echo "oom_kill 1" > %[3]s/memory.events) & %[4]s`, dir, i%10, cg, forkOn)
		// Without output to wait for, it returns when the job's shell ends.
		if res := Exec(context.Background(), ExecRequest{JobID: "kill-test", Command: cmd, WorkDir: dir, MemMB: 4096}, nil); res.ExitCode != 137 {
			t.Fatalf("round %d: %+v", i, res)
		}
		nothingLeft(t, i, jobPID(t, dir, "job"), 0)
	}
}

// A cancelled or timed out job is gone, all of it, once Exec returns: its
// runner ends then, and nothing would kill what is left.
func TestExecCancelEndsTheWholeTree(t *testing.T) {
	shortStopGrace(t)
	oldScopes := systemdScopes
	systemdScopes = func() bool { return false }
	t.Cleanup(func() { systemdScopes = oldScopes })
	for i := range 20 {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			Exec(ctx, ExecRequest{JobID: "cancel-test", Command: fmt.Sprintf(restlessJob, dir, "", forkOn), WorkDir: dir}, nil)
		}()
		group, apart := jobPID(t, dir, "job"), jobPID(t, dir, "apart")
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("Exec didn't return")
		}
		nothingLeft(t, i, group, apart)
	}
}

// Stopping a job by its runtime folder, as takt cancel does on a Mac, ends
// what it started since the stop began and what its runner's end orphaned.
func TestStopEndsTheWholeTree(t *testing.T) {
	shortStopGrace(t)
	for i := range 20 {
		dir := t.TempDir()
		// The runner ends at TERM; its job, in a group of its own, doesn't,
		// and leaves its group for the runner's session.
		late := fmt.Sprintf(`(sleep 0.02; perl -MPOSIX -e 'setpgid 0, 0; open F, ">", shift; print F $$; close F; $SIG{TERM} = "IGNORE"; sleep 60' "%s/late") &`, dir)
		job := filepath.Join(dir, "job.sh")
		if err := os.WriteFile(job, fmt.Appendf(nil, restlessJob, dir, late, forkOn), 0o600); err != nil {
			t.Fatal(err)
		}
		runner := exec.Command("perl", "-e", `if (!fork) { setpgrp; exec "sh", shift } sleep 60`, job)
		detachProcess(runner)
		if err := runner.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { _ = runner.Wait() }()
		if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(runner.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
		group, apart := jobPID(t, dir, "job"), jobPID(t, dir, "apart")
		stopRuntimeDirProcesses(dir)
		nothingLeft(t, i, group, apart)
		if raw, _ := os.ReadFile(filepath.Join(dir, "late")); len(raw) > 0 {
			nothingLeft(t, i, jobPID(t, dir, "late"), 0)
		}
	}
}

// A process of the job can end at TERM, and its number go to someone else's
// before KILL is due: that one, its group and its children are left alone.
func TestStopLeavesAReusedNumberAlone(t *testing.T) {
	shortStopGrace(t)
	start := func(script string) (int, string) {
		t.Helper()
		dir := t.TempDir()
		cmd := exec.Command("sh", "-c", daemon+script)
		cmd.Env = append(os.Environ(), "D="+dir)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { _ = cmd.Wait() }()
		t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
		return cmd.Process.Pid, dir
	}
	job, jobDir := start("trap '' TERM; daemon child; while :; do sleep 1; done")
	theirs, dir := start("trap '' TERM; daemon member; daemon apart apart; while :; do sleep 1; done")
	child, member, apart := jobPID(t, jobDir, "child"), jobPID(t, dir, "member"), jobPID(t, dir, "apart")
	t.Cleanup(func() { _ = syscall.Kill(apart, syscall.SIGKILL) })

	procs := listProcs()
	targets := treeTargets(procs, job, 0)
	// What had their number before was the job's, with a group of its own.
	had := procs[theirs]
	had.start = "Sun Nov 29 08:00:01 2026"
	targets.add(had)
	targets.stop(stopGrace)

	if processRunning(job) || processRunning(child) {
		t.Error("the job outlived its stop")
	}
	for name, pid := range map[string]int{"process": theirs, "group": member, "child": apart} {
		if !processRunning(pid) {
			t.Errorf("killed someone else's %s", name)
		}
	}
}

// Linux's ps can say a start a second off from one time to the next.
func TestSameStart(t *testing.T) {
	const at = "Sun Nov 29 08:00:01 2026"
	for other, want := range map[string]bool{at: true, "Sun Nov 29 08:00:02 2026": true, "Sun Nov 29 08:00:04 2026": false, "": false} {
		if got := sameStart(at, other); got != want {
			t.Errorf("%q: %v", other, got)
		}
	}
}

// A session is over once its number is another process's.
func TestStopForgetsASessionThatIsOver(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 60 & wait")
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	time.Sleep(300 * time.Millisecond) // its child is there
	if got := treeTargets(listProcs(), 0, cmd.Process.Pid).pids; len(got) != 0 {
		t.Fatalf("took %v of someone else's session", got)
	}
}

// A runner that stops its job looks through its own session, where its
// helpers are too, such as the ps that watches the job's memory.
func TestStopLeavesTheRunnersHelpersAlone(t *testing.T) {
	if os.Getenv("TAKT_TEST_LEADS") != "" { // the runner
		helper := exec.Command("sleep", "60")
		if err := helper.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = helper.Process.Kill(); _ = helper.Wait() }()
		dir := t.TempDir()
		job := exec.Command("sh", "-c", daemon+orphan)
		job.Env = append(os.Environ(), "D="+dir)
		if err := job.Run(); err != nil {
			t.Fatal(err)
		}
		left := jobPID(t, dir, "orphan")
		defer func() { _ = syscall.Kill(left, syscall.SIGKILL) }()
		if got := treeTargets(listProcs(), 0, os.Getpid()).pids; !slices.Equal(got, []int{left}) {
			t.Fatalf("took %v: the job's is %d, the helper %d", got, left, helper.Process.Pid)
		}
		return
	}
	runner := exec.Command(os.Args[0], "-test.run=^TestStopLeavesTheRunnersHelpersAlone$")
	runner.Env = append(os.Environ(), "TAKT_TEST_LEADS=1", "TAKT_HERE_SHELL_HELPER=1")
	detachProcess(runner)
	if out, err := runner.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
