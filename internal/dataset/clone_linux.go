package dataset

import (
	"os"

	"golang.org/x/sys/unix"
)

// clone makes dst share src's room on the disk until either changes, which
// Btrfs and XFS can.
func clone(src, dst string) error {
	r, err := os.OpenFile(src, openFlags, 0)
	if err != nil {
		return err
	}
	defer r.Close()
	return cloneOpen(r, dst)
}

// cloneOpen is clone of a file that is open: nothing can take its place.
func cloneOpen(r *os.File, dst string) error {
	w, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	err = unix.IoctlFileClone(int(w.Fd()), int(r.Fd()))
	if closed := w.Close(); err == nil {
		err = closed
	}
	if err != nil {
		_ = os.Remove(dst)
	}
	return err
}
