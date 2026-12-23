package sysinstall

import (
	"strings"
	"testing"
)

// Setup says what keeps a coordinator from coming back by itself, and
// nothing where nothing does.
func TestCoordinatorNotes(t *testing.T) {
	const desktop = "AC Power:\n sleep                0\n autorestart          "
	for _, c := range []struct {
		name      string
		fileVault bool
		pmset     string
		want      []string
	}{
		{"nothing in the way", false, desktop + "1\n", nil},
		{"FileVault", true, desktop + "1\n", []string{"FileVault is on"}},
		{"stays off", false, desktop + "0\n", []string{"sudo pmset -a autorestart 1"}},
		{"both", true, desktop + "0\n", []string{"FileVault is on", "sudo pmset -a autorestart 1"}},
		{"a Mac without the setting", false, "AC Power:\n sleep 1\n", nil},
	} {
		got := coordinatorNotes(c.fileVault, c.pmset)
		if len(got) != len(c.want) {
			t.Errorf("%s: %q", c.name, got)
			continue
		}
		for i := range got {
			if !strings.Contains(got[i], c.want[i]) {
				t.Errorf("%s: %q lacks %q", c.name, got[i], c.want[i])
			}
		}
	}
}
