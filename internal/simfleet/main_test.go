//go:build !windows

package simfleet

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	if dir := os.Getenv(runnerEnv); dir != "" {
		actAsRunner(dir)
		return
	}
	os.Exit(m.Run())
}
