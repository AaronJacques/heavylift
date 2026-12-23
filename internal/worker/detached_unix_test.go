//go:build !windows

package worker

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// After its machine restarted, a run's number may be another process's. The
// run is lost all the same: the coordinator waited for that process otherwise.
func TestARunWhoseNumberIsSomeoneElsesIsLost(t *testing.T) {
	home := t.TempDir()
	for _, v := range []string{"HOME", "LOCALAPPDATA", "XDG_CACHE_HOME"} {
		t.Setenv(v, home)
	}
	const id = "20261201-190411-d0c5fd09"
	dir := JobRuntimeDir(id, 0)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Process.Kill(); _ = other.Wait() }()
	now := time.Now()
	for name, at := range map[string]time.Time{"pid": now.Add(-2 * time.Hour), aliveFile: now.Add(-time.Hour)} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(strconv.Itoa(other.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if state := StateOfRun(id, 0); state != RunLost {
		t.Errorf("it is %s", state)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if res, ok := Attach(ctx, id, 0, 0, io.Discard); !ok || res.InfraError != RunnerGone || res.NoRun {
		t.Errorf("attached to it: %v %+v", ok, res)
	}
	// One that went quiet, as on a Mac that slept, and is still there.
	if err := os.Chtimes(filepath.Join(dir, "pid"), now, now); err != nil {
		t.Fatal(err)
	}
	if state := StateOfRun(id, 0); state != RunGoing {
		t.Errorf("the quiet runner is %s", state)
	}
}
