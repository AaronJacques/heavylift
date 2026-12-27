package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// An agent session hears of the version skew once, from its first takt
// command, not from each; another session hears it too, and a person at a
// terminal (no session) every time.
func TestFirstInSession(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "said")
	now := time.Now()
	line := "takt: the coordinator runs 9.9.9, this is 1.0.0"
	if !firstInSession(dir, "agent 1", line, now) {
		t.Fatal("the first time is new")
	}
	if firstInSession(dir, "agent 1", line, now) {
		t.Error("the same session was told again")
	}
	if !firstInSession(dir, "agent 2", line, now) {
		t.Error("another session wasn't told")
	}
	if !firstInSession(dir, "agent 1", "takt: the coordinator runs 9.9.10, this is 1.0.0", now) {
		t.Error("a new version wasn't told")
	}
	if !firstInSession(dir, "", line, now) || !firstInSession(dir, "", line, now) {
		t.Error("without a session, every time is the first")
	}
	// A day later the mark is stale: say it again.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		old := now.Add(-25 * time.Hour)
		_ = os.Chtimes(filepath.Join(dir, e.Name()), old, old)
	}
	if !firstInSession(dir, "agent 1", line, now) {
		t.Error("a day-old mark still silenced it")
	}
}

func TestHandBackSaysWhyAndWhatToDo(t *testing.T) {
	got := handBackText("j1", "waits for laptop to run jobs again", queuedFate(model.Job{}, true))
	for _, want := range []string{"cancelled once nobody has waited for it for 24 hours", "j1 is still queued", "waits for laptop to run jobs again", "exit 75", "takt wait j1 for its result", "takt logs j1 for its output", "takt cancel j1"} {
		if !strings.Contains(got, want) {
			t.Errorf("hand-back text lacks %q:\n%s", want, got)
		}
	}
	// Only a job of this command's, or of another machine's, has that end.
	for name, j := range map[string]model.Job{"detached": {Detached: true}, "another takt run's": {SubmitterPID: 4711}} {
		if got := queuedFate(j, false); strings.Contains(got, "cancelled") {
			t.Errorf("%s: %s", name, got)
		}
	}
}
