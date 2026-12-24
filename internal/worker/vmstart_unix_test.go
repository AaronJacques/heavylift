//go:build !windows

package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// On a system install the runner of the first container job starts the Linux
// VM as a child of its own. Stopping that job ends its runner and what else
// it started, never the VM: other jobs run in it. The next job, which may
// come before the VM answers, starts no second one.
func TestStopLeavesTheLinuxVMTheJobStarted(t *testing.T) {
	const self = "^TestStopLeavesTheLinuxVMTheJobStarted$"
	job := ownJob("stop-vmstarter")
	if os.Getenv("TAKT_TEST_STARTS_VM") != "" { // the job's runner
		if err := startLinuxVMDetached(); err != nil {
			t.Fatal(err)
		}
		if err := exec.Command("sh", "-c", `echo $$ > "$D/exec.new"; mv "$D/exec.new" "$D/exec"; exec sleep 120`).Run(); err != nil {
			t.Log(err)
		}
		os.Exit(0)
	}
	dir, home := t.TempDir(), t.TempDir()
	t.Setenv("D", dir)
	t.Setenv("HOME", home)
	t.Setenv("TAKT_CACHE_DIR", filepath.Join(home, "cache"))
	tart := filepath.Join(home, ".local", "bin", "tart")
	if err := os.MkdirAll(filepath.Dir(tart), 0o755); err != nil {
		t.Fatal(err)
	}
	// Its tart runs a helper, as Tart does softnet.
	if err := os.WriteFile(tart, []byte("#!/bin/sh\necho \"$@\" >> $D/calls\nsleep 120 &\necho $! > $D/helper\necho $$ > $D/vm\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	shortStopGrace(t)
	run := JobRuntimeDir(job, 0)
	if err := os.MkdirAll(run, 0o755); err != nil {
		t.Fatal(err)
	}
	runner := exec.Command(os.Args[0], "-test.run="+self)
	runner.Env = append(os.Environ(), "TAKT_TEST_STARTS_VM=1", "TAKT_HERE_SHELL_HELPER=1")
	runner.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := runner.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = runner.Wait() }()
	if err := os.WriteFile(filepath.Join(run, "pid"), []byte(strconv.Itoa(runner.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}
	vm, helper := jobPID(t, dir, "vm"), jobPID(t, dir, "helper")
	t.Cleanup(func() {
		for _, pid := range []int{runner.Process.Pid, vm, helper} {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	jobPID(t, dir, "exec")
	if p := listProcs()[vm]; p.ppid != runner.Process.Pid {
		t.Fatalf("%+v isn't the runner's: this shows nothing", p)
	}

	if err := StopAttempt(job, 0); err != nil {
		t.Errorf("the stop says %v", err)
	}
	ended(t, runner.Process.Pid)
	gone(t, dir, "exec")
	if !processRunning(vm) || !processRunning(helper) {
		t.Fatalf("the stop ended the VM: it runs %v, its helper %v", processRunning(vm), processRunning(helper))
	}

	if err := startLinuxVMDetached(); err != nil {
		t.Fatal(err)
	}
	if got := readPID(linuxVMPidFile()); got != vm {
		t.Errorf("the next job started the VM again: process %d, was %d", got, vm)
	}

	// Its number can be another process's once it is down.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(linuxVMPidFile(), old, old); err != nil {
		t.Fatal(err)
	}
	if got := linuxVMPID(listProcs()); got != 0 {
		t.Errorf("took process %d for the VM", got)
	}
}
