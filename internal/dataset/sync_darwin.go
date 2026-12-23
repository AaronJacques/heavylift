package dataset

import (
	"os"
	"syscall"
)

// writeThrough hands a file's content to the drive, which may still hold it
// in its own cache. Sync would empty that whole cache for every small file,
// some 5 ms each time: flushDisk does so once for all of them.
func writeThrough(f *os.File) error { return syscall.Fsync(int(f.Fd())) }

// flushDisk puts all that was handed to the drive the file name is on in
// safety from a power cut.
func flushDisk(name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
