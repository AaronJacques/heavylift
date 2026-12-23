package coord

import (
	"errors"
	"path/filepath"
	"testing"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/sysinstall"
	"takt.now/takt/internal/worker"
)

// becomeCoordinatorOnly makes this process see a Mac set up as a
// coordinator only.
func becomeCoordinatorOnly(t *testing.T) {
	t.Helper()
	t.Setenv("TAKT_SYSTEM_MARKER", filepath.Join(t.TempDir(), "system.json"))
	t.Cleanup(paths.ReloadSystem)
	if err := paths.WriteSystem(paths.System{Account: "takt", Home: "/h", State: "/s", Cache: "/c", Bin: "/b", Role: paths.RoleCoordinator}); err != nil {
		t.Fatal(err)
	}
}

// A coordinator-only machine lists no worker of its own, not the one it had
// either, takes none, and refuses a job that is to run on it.
func TestACoordinatorOnlyRefusesItsOwnWorker(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	linkWorker(t, c, "coordinator", true)
	linkWorker(t, c, "win-pc", false)
	if got := c.displayName(); got != "coordinator" {
		t.Fatalf("it goes by %q", got)
	}

	becomeCoordinatorOnly(t)
	if err := c.ForgetOwnWorker(); err != nil {
		t.Fatal(err)
	}
	ms, err := c.store.ListMachines()
	if err != nil || len(ms) != 1 || ms[0].Name != "win-pc" {
		t.Fatalf("the fleet lists %v, %v", ms, err)
	}
	if err := c.ForgetOwnWorker(); err != nil {
		t.Fatalf("with none left: %v", err)
	}
	if got := c.displayName(); got != worker.DefaultMachineName() {
		t.Fatalf("it goes by %q without a worker", got)
	}
	if _, err := c.joinSelf("coordinator"); !errors.Is(err, sysinstall.ErrCoordinatorOnly) {
		t.Errorf("its own worker may join: %v", err)
	}
	if _, err := c.Submit(model.Job{Command: "true", Here: true}); !errors.Is(err, sysinstall.ErrCoordinatorOnly) {
		t.Errorf("--here: %v", err)
	}
	if _, err := c.Submit(model.Job{Command: "true", PinMachine: "coordinator"}); err == nil {
		t.Error("--machine coordinator was taken")
	}
}
