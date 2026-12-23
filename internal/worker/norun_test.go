package worker

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// A worker asked for a run it doesn't have says whether it ever took its
// start: only one it never took may start again.
func TestAttachSaysWhetherTheRunEverStarted(t *testing.T) {
	home := t.TempDir()
	for _, v := range []string{"HOME", "LOCALAPPDATA", "XDG_CACHE_HOME"} {
		t.Setenv(v, home)
	}
	const id = "20261201-190411-d0c5fd09"
	if err := os.MkdirAll(JobRuntimeDir(id, 1), 0o700); err != nil {
		t.Fatal(err)
	}
	for attempt, never := range []bool{true, false} {
		res, ok := Attach(context.Background(), id, attempt, 0, io.Discard)
		if !ok || res.InfraError != RunnerGone || res.NoRun != never {
			t.Errorf("attempt %d: %v %+v, want NoRun %v", attempt, ok, res, never)
		}
		if state := StateOfRun(id, attempt); (state == RunNone) != never || state != RunNone && state != RunLost {
			t.Errorf("attempt %d is %s", attempt, state)
		}
	}
}

// A disk short of space takes an ended run's record soon after its end.
// The machine still knows that the run was there: a job started again
// because of that would do its work (a deploy) twice. What is left of the
// record is an empty file, which goes too once nobody can ask any more.
func TestATidiedRunIsNotOneThatNeverStarted(t *testing.T) {
	home := t.TempDir()
	for _, v := range []string{"HOME", "LOCALAPPDATA", "XDG_CACHE_HOME"} {
		t.Setenv(v, home)
	}
	const id = "20261201-190411-d0c5fd09"
	dir := JobRuntimeDir(id, 0)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	// On Windows only a process named takt counts as a runner.
	if state := StateOfRun(id, 0); state != RunGoing && runtime.GOOS != "windows" {
		t.Errorf("a run with a live runner is %s", state)
	}
	writeResultFile(dir, ExecResult{})
	if state := StateOfRun(id, 0); state != RunEnded {
		t.Errorf("a run with its result is %s", state)
	}
	if err := os.Remove(filepath.Join(dir, "pid")); err != nil {
		t.Fatal(err)
	}
	ask := func() ExecResult {
		t.Helper()
		res, ok := Attach(context.Background(), id, 0, 0, io.Discard)
		if !ok {
			t.Fatal("no answer")
		}
		return res
	}
	if res := ask(); res.ExitCode != 0 || res.InfraError != "" {
		t.Fatalf("got %+v", res)
	}
	tidy := func(after time.Duration) {
		e := &tidyEnv{now: time.Now().Add(after), root: t.TempDir(), jobs: filepath.Dir(dir), cacheDisk: fakeDisk(gb, 100*gb, gb)}
		runTidy(context.Background(), []tidyStep{{"checkouts", e.checkoutItems}}, io.Discard)
	}
	tidy(11 * time.Minute)
	left, err := os.ReadDir(filepath.Dir(dir))
	if err != nil || len(left) != 1 || left[0].IsDir() {
		t.Fatalf("left %v %v, want the mark alone", left, err)
	}
	if info, _ := left[0].Info(); info.Size() != 0 {
		t.Errorf("the mark has %d bytes", info.Size())
	}
	if res := ask(); res.InfraError != RunnerGone || res.NoRun {
		t.Errorf("once tidied: %+v, want a run that was there", res)
	}
	tidy(6 * 24 * time.Hour) // still short of space, and nothing to gain here
	if res := ask(); res.NoRun {
		t.Error("the mark went before its time")
	}
	tidy(8 * 24 * time.Hour)
	if left, _ := os.ReadDir(filepath.Dir(dir)); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}
