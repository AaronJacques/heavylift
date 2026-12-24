package dataset

import (
	"os"

	"golang.org/x/sys/unix"
)

// clone makes dst share src's room on the disk until either changes, which
// APFS can.
func clone(src, dst string) error { return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) }

// cloneOpen is clone of a file that is open: nothing can take its place.
func cloneOpen(src *os.File, dst string) error {
	return unix.Fclonefileat(int(src.Fd()), unix.AT_FDCWD, dst, unix.CLONE_NOFOLLOW)
}
