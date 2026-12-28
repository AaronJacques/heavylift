//go:build !windows

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"takt.now/takt/internal/paths"
)

// Inside the VM. Its processes are found by the mark in their environment,
// which the host gave the takt that runs the job, and by their parents; its
// containers by their labels, as everywhere. All else there, other jobs and
// their builds, is left alone.

// vmStoppedFile is there once attempt key is not to run in this VM any more:
// a stop can overtake the job it is for.
func vmStoppedFile(key string) string {
	return filepath.Join(paths.DefaultCacheDir(), "vm-stopped", key)
}

// vmBegunFile is there once attempt key has begun in this VM.
//
// A job leaves this note first and looks for vmStoppedFile then; a stop leaves
// vmStoppedFile first and looks for this one then. So whichever comes second
// sees the other: no job runs of which a stop has said that it never began.
func vmBegunFile(key string) string {
	return filepath.Join(paths.DefaultCacheDir(), "vm-begun", key)
}

// betweenVMNotes runs between leaving the one note and looking for the other.
// Tests replace it.
var betweenVMNotes = func() {}

// leaveVMNote makes the empty file, vmBegunFile or vmStoppedFile of an
// attempt, and removes those of long ago. It is on the disk when this returns:
// a VM that goes down mustn't forget that a job began.
func leaveVMNote(file string) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	old, _ := os.ReadDir(dir)
	for _, e := range old {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > jobRecordMaxAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		return err
	}
	for _, name := range []string{file, dir} {
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		err = f.Sync()
		_ = f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// beginVMJob notes that attempt key begins in this VM, before anything of it
// runs. An error says that it must not: it was stopped, or can't be noted.
func beginVMJob(key string) error {
	if err := leaveVMNote(vmBegunFile(key)); err != nil {
		return fmt.Errorf("noting that it begins in the Linux VM: %w", err)
	}
	betweenVMNotes()
	if _, err := os.Stat(vmStoppedFile(key)); !os.IsNotExist(err) {
		_ = os.Remove(vmBegunFile(key))
		return errors.New("stopped before it began in the Linux VM")
	}
	return nil
}

// runVMStop is `takt worker vm-stop <job>-r<attempt>` inside the VM.
func runVMStop(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: takt worker vm-stop <job attempt>")
		return 2
	}
	job, attempt, ok := splitAttemptKey(args[0])
	if !ok {
		fmt.Fprintf(os.Stderr, "worker vm-stop: %q is no job attempt\n", args[0])
		return 2
	}
	never, err := stopVMJob(job, attempt)
	res := vmStopResult{Stopped: true, Never: never}
	if err != nil {
		res = vmStopResult{Left: err.Error()}
	}
	_ = json.NewEncoder(os.Stdout).Encode(res)
	return 0
}

// stopVMJob ends the attempt here and says whether it never began. Then
// nothing of it ever will: it finds vmStoppedFile.
func stopVMJob(job string, attempt int) (never bool, err error) {
	key := AttemptKey(job, attempt)
	if err := leaveVMNote(vmStoppedFile(key)); err != nil {
		return false, err
	}
	betweenVMNotes()
	// A takt from before vmBegunFile, which a machine may still have here just
	// after an update, left only the job's container.
	had, listed := vmContainers(job, attempt)
	StopContainers(job, attempt) // the job itself first, with its grace
	left := treeTargets(listProcs(), 0, 0).stopWith(kinNote{}, key).err()
	if err := errors.Join(left, vmContainersGone(job, attempt)); err != nil {
		return false, err
	}
	_, begun := os.Stat(vmBegunFile(key))
	return os.IsNotExist(begun) && listed == nil && len(had) == 0, nil
}

// vmContainers are the attempt's containers here, its sidecars' too.
func vmContainers(job string, attempt int) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	own, err := docker(ctx, "ps", "-aq", "--filter", "label=takt.job="+sanitizeUnit(job), "--filter", fmt.Sprintf("label=takt.attempt=%d", attempt))
	sidecars, err2 := docker(ctx, "ps", "-aq", "--filter", "label=com.docker.compose.project="+containerName(job, attempt))
	if err = errors.Join(err, err2); err != nil {
		return nil, fmt.Errorf("couldn't list its containers: %w", err)
	}
	return strings.Fields(own + " " + sidecars), nil
}

// vmContainersGone removes what came of the attempt while it was being
// stopped, and says when some of it stays.
func vmContainersGone(job string, attempt int) error {
	for try := 1; ; try++ {
		StopContainers(job, attempt)
		ids, err := vmContainers(job, attempt)
		if len(ids) > 0 {
			err = fmt.Errorf("still there: container %s", strings.Join(ids, ", "))
		}
		if err == nil || try == 3 {
			return err
		}
		time.Sleep(time.Second)
	}
}
