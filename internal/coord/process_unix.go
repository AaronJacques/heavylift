//go:build !windows

package coord

import (
	"errors"
	"os/exec"
	"syscall"
)

// processAlive says whether pid runs. On a system install the coordinator
// runs as its own account and its submitters as people: a process it may
// not signal (EPERM) still runs.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// killWithGroup has cmd's context end what cmd started too.
func killWithGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
