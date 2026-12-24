package dataset

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// clone makes dst share src's room on the disk until either changes, which
// APFS can.
func clone(src, dst string) error { return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) }

// cloneOpen is clone of a file that is open: nothing can take its place. A
// file locked in the Finder has a clone that is locked too, which nobody
// could finish or remove: dst isn't.
func cloneOpen(src *os.File, dst string) error {
	if err := unix.Fclonefileat(int(src.Fd()), unix.AT_FDCWD, dst, unix.CLONE_NOFOLLOW); err != nil {
		return err
	}
	info, err := os.Lstat(dst)
	if err != nil {
		return err
	}
	const locked = unix.UF_IMMUTABLE | unix.UF_APPEND
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Flags&locked != 0 {
		return unix.Chflags(dst, int(st.Flags&^locked)) // the others say how it is stored
	}
	return nil
}
