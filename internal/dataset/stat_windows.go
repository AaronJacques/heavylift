package dataset

import (
	"io/fs"
	"os"
	"syscall"
)

const openFlags = os.O_RDONLY

// stampOf: Windows tells when a file was created, not when its times were
// last changed, so a change that keeps the size and puts the time back goes
// unseen here.
func stampOf(info fs.FileInfo) stamp {
	s := stamp{size: info.Size(), mtime: info.ModTime().UnixNano()}
	if d, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		s.ctime = d.CreationTime.Nanoseconds()
	}
	return s
}
