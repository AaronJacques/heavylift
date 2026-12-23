//go:build taktsim

package paths

import (
	"fmt"
	"os"
)

// DiskSpace is the disk of the simulated computer this process is on
// (internal/simfleet), whatever dir: the free and total bytes in the file
// TAKT_SIM_DISK names. A fleet's jobs mustn't depend on how full this
// computer is, nor tidy because of it. ok is false when that file can't be
// read. Without the variable it is the real disk.
func DiskSpace(dir string) (free, size uint64, ok bool) {
	file := os.Getenv("TAKT_SIM_DISK")
	if file == "" {
		return realDiskSpace(dir)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return 0, 0, false
	}
	n, _ := fmt.Sscan(string(raw), &free, &size)
	return free, size, n == 2
}
