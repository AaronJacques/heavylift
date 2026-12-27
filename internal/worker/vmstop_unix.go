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

// noteVMStopped writes vmStoppedFile, and removes those of long ago.
func noteVMStopped(key string) error {
	file := vmStoppedFile(key)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	old, _ := os.ReadDir(filepath.Dir(file))
	for _, e := range old {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > jobRecordMaxAge {
			_ = os.Remove(filepath.Join(filepath.Dir(file), e.Name()))
		}
	}
	return os.WriteFile(file, nil, 0o644)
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
	res := vmStopResult{Stopped: true}
	if err := stopVMJob(job, attempt); err != nil {
		res = vmStopResult{Left: err.Error()}
	}
	_ = json.NewEncoder(os.Stdout).Encode(res)
	return 0
}

func stopVMJob(job string, attempt int) error {
	key := AttemptKey(job, attempt)
	if err := noteVMStopped(key); err != nil {
		return err
	}
	StopContainers(job, attempt) // the job itself first, with its grace
	left := treeTargets(listProcs(), 0, 0).stopWith(kinNote{}, key).err()
	return errors.Join(left, vmContainersGone(job, attempt))
}

// vmContainersGone removes what came of the attempt while it was being
// stopped, and says when some of it stays.
func vmContainersGone(job string, attempt int) error {
	for try := 1; ; try++ {
		StopContainers(job, attempt)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		own, err := docker(ctx, "ps", "-aq", "--filter", "label=takt.job="+sanitizeUnit(job), "--filter", fmt.Sprintf("label=takt.attempt=%d", attempt))
		sidecars, err2 := docker(ctx, "ps", "-aq", "--filter", "label=com.docker.compose.project="+containerName(job, attempt))
		cancel()
		if err = errors.Join(err, err2); err != nil {
			err = fmt.Errorf("couldn't list its containers: %w", err)
		} else if ids := strings.Fields(own + " " + sidecars); len(ids) > 0 {
			err = fmt.Errorf("still there: container %s", strings.Join(ids, ", "))
		}
		if err == nil || try == 3 {
			return err
		}
		time.Sleep(time.Second)
	}
}
