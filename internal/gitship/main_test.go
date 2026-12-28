package gitship

import (
	"os"
	"testing"
)

// The tests' repositories go by Git's own defaults, not by the settings of
// the machine or the person: Git for Windows sets core.autocrlf for all.
func TestMain(m *testing.M) {
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Exit(m.Run())
}
