package sysinstall

import (
	"os"
	"path/filepath"
	"testing"

	"takt.now/takt/internal/paths"
)

// A coordinator-only Mac has no sudo rule, whatever it was before.
func TestNoSudoRuleOnACoordinatorOnlyMac(t *testing.T) {
	rule := filepath.Join(t.TempDir(), "sudoers.d", "takt")
	sys := paths.SystemLayout("darwin")
	sys.Users = []string{"ann"}
	if err := writeSudoers(rule, sys); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rule); err != nil {
		t.Fatal(err)
	}
	sys.Role = paths.RoleCoordinator
	for range 2 { // the rule goes, and then there is none to remove
		if err := writeSudoers(rule, sys); err != nil {
			t.Fatal(err)
		}
		if left, err := os.ReadDir(filepath.Dir(rule)); err != nil || len(left) != 0 {
			t.Fatalf("left %v, %v", left, err)
		}
	}
}
