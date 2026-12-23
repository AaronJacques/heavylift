//go:build !windows

package simfleet

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// furnished is a machine with its folders and programs, that never joined.
func furnished(t *testing.T) (f *Fleet, dir string) {
	t.Helper()
	if err := untried(); err != nil {
		t.Skip(err)
	}
	takt, sim := programs(t)
	f = &Fleet{cfg: Config{Dir: t.TempDir(), Takt: takt, Sim: sim}}
	dir = computerDir(f.cfg.Dir, "laptop")
	must(t, f.furnish(dir))
	return f, dir
}

func refused(t testing.TB, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, refusedLog))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(raw)
}

// takt on a simulated machine asks its stand-ins, never this computer's own
// Tart, Linux VM or services. (Docker's way is in TestFleet's cancel.)
func TestMachineNeverReachesThisComputersOwn(t *testing.T) {
	f, dir := furnished(t)
	standIns := filepath.Join(dir, "home", ".local", "bin")
	for _, name := range []string{"tart", "docker", "launchctl", "sudo"} {
		sh := exec.Command("/bin/sh", "-c", "command -v "+name)
		sh.Env = environ(dir)
		if out, _ := sh.Output(); strings.TrimSpace(string(out)) != filepath.Join(standIns, name) {
			// Never go on: what follows would reach the real one.
			t.Fatalf("%s is %q on a simulated machine, not its stand-in", name, strings.TrimSpace(string(out)))
		}
	}
	for _, c := range []struct {
		way  string
		args []string
		want []string
	}{
		{"Tart's images", []string{"worker", "tidy-disk"}, []string{"tart list --source oci"}},
		{"Takt's Linux VM", []string{"worker", "tidy-disk"}, []string{"/now.takt.linuxvm\n"}},
		{"services", []string{"uninstall"}, []string{"/now.takt.coordinator\n", "/now.takt.worker\n", "/now.takt.linuxvm\n"}},
	} {
		if err := os.RemoveAll(filepath.Join(dir, refusedLog)); err != nil {
			t.Fatal(err)
		}
		out, err := f.CLI("laptop", c.args...).CombinedOutput()
		got := refused(t, dir)
		for _, want := range c.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: takt %s asked no stand-in for %q (%v):\n%s%s", c.way, strings.Join(c.args, " "), want, err, got, out)
			}
		}
	}
}
