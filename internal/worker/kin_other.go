//go:build !darwin && !windows

package worker

import (
	"bytes"
	"os"
	"strconv"

	"takt.now/takt/internal/darwinproc"
)

// Linux doesn't say who started a process whose parent has ended. It shows
// every program's environment, which tells as much.
func systemBirths() ([]darwinproc.Birth, error) { return nil, nil }

func procEnv(pid int) [][]byte {
	raw, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
	return bytes.Split(raw, []byte{0})
}

// procPath is only asked where systemBirths says something.
func procPath(int) string { return "" }
