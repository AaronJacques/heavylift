//go:build !windows

package dataset

import (
	"io/fs"
	"os"
	"syscall"
)

// openFlags open a file to read it: a pipe swapped in for it doesn't block.
const openFlags = os.O_RDONLY | syscall.O_NONBLOCK

func stampOf(info fs.FileInfo) stamp {
	s := stamp{size: info.Size(), mtime: info.ModTime().UnixNano()}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		s.ctime, s.inode = ctimeOf(st), st.Ino
	}
	return s
}
