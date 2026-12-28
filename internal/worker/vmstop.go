package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Stopping a container job on a Mac or a Windows machine ends its runner
// there, which reaches nothing in the Linux VM: not the takt that runs the
// job in it, not a build, not the job's container. So the host notes every
// attempt it hands to the VM, and has the takt in there end those it stops
// (`takt worker vm-stop`, vmstop_unix.go). It never starts the VM for that:
// one that is down runs nothing. The note stays until the VM has answered,
// with the job's result or that all of it has ended, and Reap asks again. A
// runner that dies ends nothing in there either: whoever finds it gone has the
// job stopped the same way first (Attach).
//
// The call that hands a job over can fail before it reached the VM, and the
// host can't tell. The VM can: the takt there notes that a job begins before
// anything of it runs, and a stop looks for that note once it has left its
// own (vmstop_unix.go). Only a job without one never began, and may be started
// again. When the VM doesn't answer, the job may still run there.

// vmMark is in the runtime directory of an attempt handed to the VM, and
// names the takt there that runs it.
const vmMark = "in-vm"

// vmStopWait is how long the host waits for the VM to end an attempt:
// containers get StopGrace, and so do the processes after them.
const vmStopWait = 100 * time.Second

// vmRun runs argv in the machine's Linux VM and returns its output:
// errVMNotRunning when it is down. Each host sets its own.
var vmRun func(ctx context.Context, argv ...string) ([]byte, error)

// vmStopResult is what `takt worker vm-stop` answers.
type vmStopResult struct {
	Stopped bool   `json:"stopped"`
	Never   bool   `json:"never,omitempty"` // with Stopped: nothing of it began there, or will
	Left    string `json:"left,omitempty"`  // what still runs there, for people
}

// vmJobArgs is the command line that runs attempt key in the VM with the
// takt at bin. The mark finds its processes (kin.go).
func vmJobArgs(bin, key string) []string {
	return []string{"/usr/bin/env", runMarkEnv + "=" + key, bin, "worker", "vm-container"}
}

// handToVM has run give the job to the takt at bin in the VM. run says
// whether the VM answered with the job's result; without one the job may
// still run there, and is ended. The job is never handed over again here.
func handToVM(req ExecRequest, bin string, run func() (ExecResult, bool)) ExecResult {
	key := AttemptKey(req.JobID, req.Attempt)
	mark := filepath.Join(JobRuntimeDir(req.JobID, req.Attempt), vmMark)
	if fileExists(filepath.Dir(mark)) { // a job Takt runs without its worker has none
		if err := os.WriteFile(mark, []byte(bin), 0o600); err != nil {
			return ExecResult{ExitCode: 1, InfraError: "Linux VM: " + err.Error()}
		}
	}
	res, answered := run()
	if !answered {
		res.VMGone = res.InfraError != TimedOut // else it was stopped
		never, err := stopInVM(bin, key)
		if err != nil {
			if !errors.Is(err, errVMNotRunning) {
				res.InfraError += "; " + err.Error()
				res.MayRun = true
			}
			return res
		}
		res.NoRun = never && res.VMGone
	}
	_ = os.Remove(mark)
	return res
}

// stopInVM has the takt at bin in the VM end attempt key, and says whether
// that never began there.
func stopInVM(bin, key string) (never bool, err error) {
	if vmRun == nil {
		return false, errVMNotRunning
	}
	ctx, cancel := context.WithTimeout(context.Background(), vmStopWait)
	defer cancel()
	out, err := vmRun(ctx, bin, "worker", "vm-stop", key)
	var res vmStopResult
	switch {
	case errors.Is(err, errVMNotRunning):
		return false, err
	case json.Unmarshal(out, &res) == nil && res.Stopped:
		return res.Never, nil
	case res.Left != "":
		return false, errors.New(vmLeft + res.Left)
	}
	why := "no answer"
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		why = lastLine(string(exit.Stderr))
	} else if err != nil {
		why = err.Error()
	}
	return false, fmt.Errorf(vmUnconfirmed+" (%s)", why)
}

// What stopInVM's errors start with, of a job that may still run in the VM.
const (
	vmUnconfirmed = "couldn't confirm that it ended in the Linux VM"
	vmLeft        = "in the Linux VM: "
)

// MayStillRun says whether the job of r may still run in its machine's Linux
// VM. A worker from before MayRun says so only in its words.
func (r ExecResult) MayStillRun() bool {
	return r.MayRun || !r.NoRun && (strings.Contains(r.InfraError, "; "+vmUnconfirmed) || strings.Contains(r.InfraError, "; "+vmLeft))
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndex(s, "\n")+1:]
}

// stopMarked ends the attempt whose runtime directory is dir in the VM, if
// it was handed there and may still run.
func stopMarked(dir string) error {
	mark := filepath.Join(dir, vmMark)
	bin, err := os.ReadFile(mark)
	if err != nil {
		return nil
	}
	switch _, err := stopInVM(string(bin), filepath.Base(dir)); {
	case errors.Is(err, errVMNotRunning):
		return nil // the mark stays: its containers are still there once it runs
	case err != nil:
		return err
	}
	_ = os.Remove(mark)
	return nil
}

// stopAllMarked is stopMarked for all of dirs. A stopped runner no longer
// asks which data sets its job left in the VM, so this does.
func stopAllMarked(dirs []string) error {
	var errs []error
	for _, dir := range dirs {
		if !fileExists(filepath.Join(dir, vmMark)) {
			continue
		}
		errs = append(errs, stopMarked(dir))
		vmSetsMayHaveGone(context.Background())
	}
	return errors.Join(errs...)
}

// reapInVM is Reap for what runs in the VM of attempts whose runner on the
// host is gone. It returns those it ended.
func reapInVM(keep map[string]bool, grace time.Duration, owner string) (reaped []string) {
	marks, _ := filepath.Glob(filepath.Join(filepath.Dir(JobRuntimeDir("x", 0)), "*", vmMark))
	for _, mark := range marks {
		dir := filepath.Dir(mark)
		key := filepath.Base(dir)
		job, attempt, ok := splitAttemptKey(key)
		if !ok || keep[key] || !coordinatorJobID.MatchString(job) || !OwnsJob(job, owner) || attemptStartedWithin(job, attempt, grace, time.Now()) {
			continue
		}
		if stopAllMarked([]string{dir}) == nil && !fileExists(mark) {
			reaped = append(reaped, key)
		}
	}
	return reaped
}
