//go:build !windows

package simfleet

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseChanges(t *testing.T) {
	change, err := parseChanges([]string{"cpu=50", "mem=8192", "gpu=95", "vram=9000", "temp=83", "disk=20", "wakes=off"})
	if err != nil {
		t.Fatal(err)
	}
	m := WinPC()
	change(&m)
	p, g := m.now(), m.Probe.GPUs[0]
	if p.CPUUsePct != 50 || p.Load1 != 8 || p.MemAvailMB != 24<<10 || g.UtilPct != 95 || g.MemUsedMB != 9000 || g.TempC != 83 || p.FreeDiskGB != 20 || p.WorkDisk.FreeBytes != 20<<30 || !m.IgnoresWake {
		t.Fatalf("%+v", m)
	}
	none := Machine{}
	change(&none) // no card, no disk: nothing to change there
	for _, bad := range [][]string{nil, {"gpu"}, {"gpu=hot"}, {"gpu=-1"}, {"fan=3"}, {"wakes=1"}} {
		if _, err := parseChanges(bad); err == nil {
			t.Errorf("%q was understood", bad)
		}
	}
}

// A folder no fleet made keeps what is in it.
func TestFleetFolderIsNeverSomeoneElses(t *testing.T) {
	dir, err := os.MkdirTemp("", "sim")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	kept := filepath.Join(dir, "thesis.txt")
	if err := os.WriteFile(kept, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareDir(dir); err == nil || !strings.Contains(err.Error(), "no simulated fleet made it") {
		t.Errorf("prepareDir: %v", err)
	}
	if err := down(dir, os.Stdout); err == nil {
		t.Error("down removed a folder that is no fleet's")
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, marker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareDir(dir); err != nil {
		t.Fatalf("a fleet's own old folder: %v", err)
	}
	if _, err := os.Stat(kept); err == nil {
		t.Error("the old fleet's files are still there")
	}
	long := filepath.Join(dir, strings.Repeat("x", 100))
	if _, err := prepareDir(long); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("a folder too long for a socket: %v", err)
	}
}

// Nothing of a computer's environment points outside its folder, and a
// machine is never taken for the coordinator's computer, whatever its name.
func TestEnvironStaysInTheFolder(t *testing.T) {
	t.Setenv("TAKT_STATE_DIR", "/real/state")
	for _, machine := range []string{"", "c", "win-pc"} {
		dir := computerDir("/f", machine)
		state, tart := false, false
		for _, kv := range environ(dir) {
			name, value, _ := strings.Cut(kv, "=")
			if (name == "HOME" || strings.HasSuffix(name, "_HOME") || strings.HasSuffix(name, "DIR") || strings.HasSuffix(name, "_BIN")) && !strings.HasPrefix(value, dir+"/") {
				t.Errorf("%q has %s", machine, kv)
			}
			state = state || name == "TAKT_STATE_DIR"
			tart = tart || name == "TART_HOME"
		}
		if !tart {
			t.Errorf("%q leaves Tart this computer's own VMs", machine)
		}
		if state != (machine == "") {
			t.Errorf("%q has a coordinator's state folder: %v", machine, state)
		}
	}
}
