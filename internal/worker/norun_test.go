package worker

import (
	"context"
	"io"
	"os"
	"testing"
)

// A worker asked for a run it doesn't have says whether it ever took its
// start: only one it never took may start again.
func TestAttachSaysWhetherTheRunEverStarted(t *testing.T) {
	home := t.TempDir()
	for _, v := range []string{"HOME", "LOCALAPPDATA", "XDG_CACHE_HOME"} {
		t.Setenv(v, home)
	}
	const id = "20261201-190411-d0c5fd09"
	if err := os.MkdirAll(JobRuntimeDir(id, 1), 0o700); err != nil {
		t.Fatal(err)
	}
	for attempt, never := range []bool{true, false} {
		res, ok := Attach(context.Background(), id, attempt, 0, io.Discard)
		if !ok || res.InfraError != RunnerGone || res.NoRun != never {
			t.Errorf("attempt %d: %v %+v, want NoRun %v", attempt, ok, res, never)
		}
	}
}
