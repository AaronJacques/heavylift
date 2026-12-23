//go:build !taktsim

package paths

// DiskSpace is the free and total bytes of the disk dir is on; ok is false
// when dir can't be read.
func DiskSpace(dir string) (free, size uint64, ok bool) { return realDiskSpace(dir) }
