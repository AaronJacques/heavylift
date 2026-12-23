//go:build !windows

package worker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A child forked while its group is being killed goes too.
func TestKillGroupTakesAChildBeingForked(t *testing.T) {
	for i := range 40 {
		up := filepath.Join(t.TempDir(), "up")
		cmd := exec.Command("sh", "-c", "echo x > "+up+"; sleep 5")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		for {
			if st, err := os.Stat(up); err == nil && st.Size() > 0 {
				break
			}
			time.Sleep(50 * time.Microsecond)
		}
		time.Sleep(time.Duration(i%8) * 200 * time.Microsecond)
		go cmd.Wait()
		killGroup(cmd.Process.Pid)
		time.Sleep(20 * time.Millisecond)
		if syscall.Kill(-cmd.Process.Pid, 0) == nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			t.Fatalf("round %d: a child outlived its group", i)
		}
	}
}

// So does one forked while a job that ignored TERM is killed, its grace up.
func TestTermThenKillTakesAChildBeingForked(t *testing.T) {
	for i := range 20 {
		dir := t.TempDir()
		cmd := exec.Command("sh", "-c", fmt.Sprintf("trap '' TERM; echo $$ > %s/job; %s", dir, forkOn))
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		group := jobPID(t, dir, "job")
		if err := termThenKillAfter(-group, time.Duration(10+i)*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait() // killed
		nothingLeft(t, i, group, 0)
	}
}
