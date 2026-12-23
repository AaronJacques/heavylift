//go:build !windows

package worker

import (
	"syscall"
	"time"
)

// termThenKill sends pid (a process group when negative) TERM, and KILL
// StopGrace later if it is still there, so a job's traps and cleanup run
// before it is killed.
func termThenKill(pid int) error {
	return termThenKillAfter(pid, StopGrace)
}

func termThenKillAfter(pid int, grace time.Duration) error {
	err := syscall.Kill(pid, syscall.SIGTERM)
	go func() {
		deadline := time.Now().Add(grace)
		for time.Now().Before(deadline) {
			if syscall.Kill(pid, 0) != nil {
				return // gone
			}
			time.Sleep(100 * time.Millisecond)
		}
		if pid < 0 {
			killGroup(-pid)
			return
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}()
	return err
}

// killGroupWait is how long killGroup goes on killing a group.
const killGroupWait = time.Second

// killGroup kills the process group pgid until none of it is left: on macOS
// one kill of a group misses a child being forked at that moment, which then
// runs on in the group.
func killGroup(pgid int) {
	for end := time.Now().Add(killGroupWait); syscall.Kill(-pgid, syscall.SIGKILL) != syscall.ESRCH && time.Now().Before(end); {
		time.Sleep(2 * time.Millisecond)
	}
}
