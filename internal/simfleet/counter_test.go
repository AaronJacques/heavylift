//go:build !windows

package simfleet

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCounterCountsRuns(t *testing.T) {
	dir := t.TempDir()
	script, file := filepath.Join(dir, "count.sh"), filepath.Join(dir, "count")
	if c, err := readCounter(file); err != nil || c.Starts != 0 {
		t.Fatalf("before it ran: %+v, %v", c, err)
	}
	if err := os.WriteFile(script, []byte(countScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script, file, "2", "3")
	cmd.Env = append(os.Environ(), "TAKT_JOB_ID=j1")
	out, _ := cmd.Output()
	if string(out) != "beat 1\nbeat 2\n" || cmd.ProcessState.ExitCode() != 3 {
		t.Fatalf("it said %q and exited %d", out, cmd.ProcessState.ExitCode())
	}
	c, err := readCounter(file)
	if err != nil || c.Starts != 1 || c.Beats != 2 || c.Ends != 1 || c.LastBeat.IsZero() {
		t.Fatalf("%+v, %v", c, err)
	}
	if len(c.Jobs) != 1 || c.Jobs[0] != "j1" || c.PIDs[0] != cmd.Process.Pid {
		t.Fatalf("job %v, process %v", c.Jobs, c.PIDs)
	}
}
