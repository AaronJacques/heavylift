package dataset

import "golang.org/x/sys/unix"

// clone makes dst share src's room on the disk until either changes, which
// APFS can.
func clone(src, dst string) error { return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) }
