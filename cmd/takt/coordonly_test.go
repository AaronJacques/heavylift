package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/sysinstall"
	"takt.now/takt/internal/worker"
)

// takt setup again keeps a coordinator-only Mac one; only --whole-machine
// gives it a worker. What contradicts the role is refused before anything
// changes.
func TestSetupKeepsACoordinatorOnly(t *testing.T) {
	var is, isnt paths.System
	is.Role = paths.RoleCoordinator
	for _, c := range []struct {
		args string
		sys  paths.System
		goos string
		only bool
		err  string
	}{
		{"--coordinator-only", isnt, "darwin", true, ""},
		{"--coordinator-only", is, "darwin", true, ""},
		{"", is, "darwin", true, ""},
		{"--no-agents", is, "darwin", true, ""},
		{"--coordinator", is, "darwin", true, ""},
		{"--whole-machine", is, "darwin", false, ""},
		{"--user", is, "darwin", false, "coordinator only"},
		{"", isnt, "darwin", false, ""},
		{"--whole-machine", isnt, "darwin", false, ""},
		{"--user", isnt, "darwin", false, ""},
		{"--coordinator-only", isnt, "linux", false, "for a Mac so far"},
		{"--coordinator-only", isnt, "windows", false, "for a Mac so far"},
		{"--coordinator-only --user", isnt, "darwin", false, "leave out"},
		{"--coordinator-only --whole-machine", is, "darwin", false, "leave out"},
		{"--coordinator-only --cache /c", isnt, "darwin", false, "leave out"},
		{"--coordinator-only --builds /b", isnt, "darwin", true, ""},
		{"--builds /b", is, "darwin", true, ""},
		{"--builds /b", isnt, "darwin", false, "goes with"},
		{"--builds /b --whole-machine", is, "darwin", false, "goes with"},
	} {
		fs := flag.NewFlagSet("setup", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		o := defineSetupFlags(fs)
		if err := fs.Parse(strings.Fields(c.args)); err != nil {
			t.Fatal(err)
		}
		only, err := o.onlyCoordinator(c.sys, c.goos)
		if only != c.only || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s, role %q, on %s: %v, %v", c.args, c.sys.Role, c.goos, only, err)
		}
	}
}

// Before sudo, setup says all it does to the Mac, and what it leaves alone.
func TestCoordinatorOnlyPlan(t *testing.T) {
	say, out := collect()
	p := setupPlan{goos: "darwin", system: true, role: roleNew, only: true, person: "ann", agents: []string{"Codex"}, clt: true, notes: []string{"FileVault is on"}}
	p.print(say, false)
	want := `Takt will set up this machine for everyone, from boot:
  · an account called takt, hidden, which runs Takt's coordinator
  · one LaunchDaemon, now.takt.coordinator, started at boot with no one logged in
  · the folders /var/db/takt, /Library/Caches/takt, /usr/local/lib/takt and ` + filepath.Dir(paths.SystemMarker()) + `
  · /usr/local/bin/takt, a link to the takt in /usr/local/lib/takt
  · you (ann) in the group takt, so you reach the coordinator
  · Apple's Command Line Tools, which the coordinator needs for git
It runs no jobs here: no worker, no Tart or VMs, no sudo rule, nothing for agents. Power settings and everything else on this Mac stay as they are, and sudo takt uninstall takes away what is listed here, except Apple's tools.
Note: FileVault is on.
sudo asks for your password once.
`
	if runtime.GOOS != "windows" && out.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", out, want)
	}
	p.runsJobs, p.moves, p.builds, p.leftovers = true, true, "/b", []string{"what its jobs left stays"}
	say, out = collect()
	p.print(say, true)
	if runtime.GOOS == "windows" {
		return
	}
	for _, line := range []string{"this Mac's worker, now.takt.worker, and its sudo rule removed", "your own Takt install moved into it, and its LaunchAgents removed", "what its jobs left stays",
		"the builds for the fleet's machines in /var/db/takt/builds, copied from /b"} {
		if !strings.Contains(out.String(), "· "+line+"\n") {
			t.Errorf("it lacks %q:\n%s", line, out)
		}
	}
}

// What setup replaces is in the list before the password too, on every Mac
// it sets up from boot.
func TestThePlanSaysWhatItReplaces(t *testing.T) {
	for _, only := range []bool{true, false} {
		say, out := collect()
		p := setupPlan{goos: "darwin", system: true, role: roleNew, only: only, replaces: []string{"the old takt replaced"}}
		p.print(say, false)
		if !strings.Contains(out.String(), "· the old takt replaced\n") {
			t.Errorf("coordinator only %v:\n%s", only, out)
		}
	}
}

// No way leads to a job or a worker on a coordinator-only machine: not
// takt run without its coordinator, which runs jobs in place elsewhere, and
// none of the commands an installer or a person joins a machine with.
func TestACoordinatorOnlyMachineRunsNothingItself(t *testing.T) {
	_, unreachable := coord.NewClient(t.TempDir()).Submit(context.Background(), model.Job{Command: "true"})
	here := []string{"coordinator"}
	if !runHereWithoutCoordinator(unreachable, model.Job{Here: true}, here) {
		t.Fatalf("elsewhere it runs in place: %v", unreachable)
	}
	dir := t.TempDir()
	t.Setenv("TAKT_SYSTEM_MARKER", filepath.Join(dir, "system.json"))
	t.Cleanup(paths.ReloadSystem)
	if err := paths.WriteSystem(paths.System{Account: "takt", Home: dir, State: filepath.Join(dir, "state"), Cache: dir, Bin: dir, Role: paths.RoleCoordinator}); err != nil {
		t.Fatal(err)
	}
	for _, j := range []model.Job{{}, {Here: true}, {PinMachine: "coordinator"}} {
		if runHereWithoutCoordinator(unreachable, j, here) {
			t.Errorf("%+v ran in place", j)
		}
	}
	cfg := link.WorkerConfig{URL: "https://192.0.2.1:7743", Token: "t", Pin: "sha256//x", Name: "coordinator"}
	if err := worker.Join(cfg); !errors.Is(err, sysinstall.ErrCoordinatorOnly) {
		t.Errorf("it joined a fleet: %v", err)
	}
	if err := joinOwnWorker(dir); !errors.Is(err, sysinstall.ErrCoordinatorOnly) {
		t.Errorf("its own worker joined: %v", err)
	}
	for _, args := range [][]string{
		{"worker", "join", "--url", cfg.URL, "--token", "t", "--pin", cfg.Pin},
		{"worker", "serve"},
		{"system", "join-self"},
		{"install-wizard", "--yes", "--join", "takt-join-x"},
		{"install-wizard", "--yes", "--coordinator"},
	} {
		if _, out, _ := runTakt(t, dir, args...); !strings.Contains(out, sysinstall.ErrCoordinatorOnly.Error()) {
			t.Errorf("takt %s: %s", strings.Join(args, " "), out)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(dir, "state")); len(left) != 0 {
		t.Errorf("it left %v", left)
	}
}

// system update takes --builds only where a coordinator serves them, and
// then even with the program it already runs.
func TestSystemUpdateTakesBuildsOnAMacCoordinator(t *testing.T) {
	for _, c := range []struct {
		goos        string
		coordinator bool
		want        string
	}{
		{"darwin", true, ""}, {"darwin", false, "no coordinator"}, {"linux", true, "for a Mac"},
	} {
		err := buildsWanted(installed{coordinator: c.coordinator}, c.goos)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s, coordinator %v: %v", c.goos, c.coordinator, err)
		}
	}
}
