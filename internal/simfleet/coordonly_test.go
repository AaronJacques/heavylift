//go:build !windows

package simfleet

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/sysinstall"
)

// The coordinator's computer runs the coordinator and nothing else, as an
// always-on Mac does. The PC sleeps, and the laptop, which couldn't wake it
// from where it is, sends a job: the coordinator wakes the PC itself, once,
// though it has no worker that says which network it is on.
func TestACoordinatorWithoutAWorkerWakesForARemoteJob(t *testing.T) {
	f := start(t, Config{CoordinatorOnly: true}, WinPC(), Laptop())
	must(t, f.Sleep("win-pc"))
	eventually(t, patience, "sign that the PC is gone", func() bool {
		m, err := f.Machine("win-pc")
		must(t, err)
		return m.Asleep() && !m.Online
	})
	r := submit(t, f, "laptop", "wakes", 3)
	ranOnce(t, f, r, "wakes", 3)
	if w := f.Wakes(); len(w) != 1 || w[0].MAC != WinPC().Probe.Power.MAC {
		t.Fatalf("woken %v, want once at %s", w, WinPC().Probe.Power.MAC)
	}
	if log := f.Log(""); strings.Contains(log, "sends the wake packet") {
		t.Errorf("another machine sent the packet:\n%s", log)
	}

	t.Run("RunsNothingItself", func(t *testing.T) {
		st, err := f.status()
		must(t, err)
		if len(st.Machines) != 2 {
			t.Errorf("the fleet lists %d machines, want the PC and the laptop", len(st.Machines))
		}
		// What it submits runs elsewhere.
		ranOnce(t, f, submit(t, f, "", "sent", 2), "sent", 2)
		dir := filepath.Join(computerDir(f.cfg.Dir, ""), "home", "sent")
		here := func(args ...string) string {
			cmd := f.CLI("", append(args, "--", "touch", "ran-here")...)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Errorf("takt %s was taken:\n%s", strings.Join(args, " "), out)
			}
			return string(out)
		}
		for _, args := range [][]string{{"run", "--here"}, {"run", "--feature", "local"}} {
			if out := here(args...); !strings.Contains(out, sysinstall.ErrCoordinatorOnly.Error()) {
				t.Errorf("takt %s: %s", strings.Join(args, " "), out)
			}
		}
		for _, name := range []string{"local", "coordinator"} {
			here("run", "--machine", name)
		}
		must(t, f.PowerOff(""))
		here("run")
		here("run", "--here")
		if _, err := os.Stat(filepath.Join(dir, "ran-here")); !os.IsNotExist(err) {
			t.Errorf("a job ran on the coordinator's computer: %v", err)
		}
		must(t, f.Boot(""))
		must(t, f.WaitOnline(context.Background(), "win-pc"))
	})
}
