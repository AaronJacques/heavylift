//go:build !darwin && !windows

package simfleet

import (
	"os"
	"strconv"
)

// workingDir is the folder a process of this user is in, "" when the kernel
// won't say.
func workingDir(pid int) string {
	dir, _ := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
	return dir
}
