//go:build !windows

package simfleet

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// failing is a test that notes how Start ended it.
type failing struct {
	testing.TB
	skipped, failed bool
}

func (f *failing) Helper()      {}
func (f *failing) Skip(...any)  { f.skipped = true; runtime.Goexit() }
func (f *failing) Fatal(...any) { f.failed = true; runtime.Goexit() }

// startWith runs Start with these programs, in a temporary folder of its
// own, and returns what it left there.
func startWith(t *testing.T, programs *builds) (f *failing, left []string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	old := built
	built = programs
	defer func() { built = old }()
	f = &failing{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		Start(f)
	}()
	<-done
	left, _ = filepath.Glob(filepath.Join(tmp, "*"))
	return f, left
}

func TestStartBuildsNothingWhereNoFleetRuns(t *testing.T) {
	old := hostOS
	hostOS = "linux"
	defer func() { hostOS = old }()
	t.Setenv("TAKT_SIMFLEET", "")
	programs := &builds{}
	if f, left := startWith(t, programs); !f.skipped || programs.dir != "" || len(left) > 0 {
		t.Fatalf("skipped %v, built in %q, left %v", f.skipped, programs.dir, left)
	}
}

func TestStartLeavesNoFolderWhenItFails(t *testing.T) {
	if err := untried(); err != nil {
		t.Skip(err)
	}
	none := filepath.Join(t.TempDir(), "none")
	programs := &builds{takt: os.DevNull, sim: none}
	programs.Do(func() {}) // built already, and no program
	if f, left := startWith(t, programs); !f.failed || len(left) > 0 {
		t.Fatalf("failed %v, left %v", f.failed, left)
	}
}
