//go:build !windows

package filelock

import (
	"os"
	"syscall"
)

func lock(f *os.File) error       { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX) }
func lockShared(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_SH) }
func tryLock(f *os.File) error    { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }
func unlock(f *os.File) error     { return syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }

// remove deletes the file while it is still held: who opened it before that
// sees, once they hold it, that it is gone.
func remove(path string, unlock func()) {
	_ = os.Remove(path)
	unlock()
}
