package sysinstall

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/paths"
)

// fakeMac is a Mac that Install runs on without an administrator: all it
// writes is in one folder, and the programs that would change the real Mac
// only say in log that they ran. Nothing else is on the PATH.
type fakeMac struct {
	t    *testing.T
	root string
	sys  paths.System // where the install goes
	exe  string       // a takt to install
}

// ann is the person who runs setup.
const ann = "ann"

func newFakeMac(t *testing.T) *fakeMac {
	root := t.TempDir()
	m := &fakeMac{t: t, root: root, exe: filepath.Join(root, "download", "takt"), sys: paths.System{Account: "takt",
		Home: filepath.Join(root, "db"), State: filepath.Join(root, "db", "state"), Cache: filepath.Join(root, "caches", "takt"), Bin: filepath.Join(root, "lib", "takt")}}
	wasLayout, wasCLI, wasSudoers, wasDaemons, wasEUID := macLayout, cliLink, sudoersPath, daemonDir, euid
	macLayout, euid = func() paths.System { return m.sys }, func() int { return 0 }
	cliLink, sudoersPath, daemonDir = filepath.Join(root, "bin", "takt"), filepath.Join(root, "sudoers", "takt"), filepath.Join(root, "daemons")
	t.Cleanup(func() {
		macLayout, cliLink, sudoersPath, daemonDir, euid = wasLayout, wasCLI, wasSudoers, wasDaemons, wasEUID
		paths.ReloadSystem()
	})
	t.Setenv("TAKT_SYSTEM_MARKER", filepath.Join(root, "etc", "system.json"))
	paths.ReloadSystem()
	t.Setenv("HOME", m.home())
	t.Setenv("PATH", filepath.Join(root, "programs"))
	for _, dir := range []string{m.home(), daemonDir, filepath.Dir(cliLink)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m.write(m.exe, "a takt built from takt.now/takt/cmd")
	for _, name := range []string{"dseditgroup", "chmod", "sudo", "visudo", "pmset", "fdesetup"} {
		m.program(name, "")
	}
	m.program("launchctl", `[ "$1" != print ]`) // what was booted out is gone
	m.program("id", `case "$1" in -u) echo `+strconv.Itoa(os.Getuid())+`;; -g) echo `+strconv.Itoa(os.Getgid())+`;; esac`)
	m.program("dscl", `echo "NFSHomeDirectory: `+m.home()+`"`)
	return m
}

func (m *fakeMac) home() string { return filepath.Join(m.root, "home", ann) }

func (m *fakeMac) write(path, text string) {
	m.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		m.t.Fatal(err)
	}
}

// program puts one on the PATH that logs its arguments and then runs script.
func (m *fakeMac) program(name, script string) {
	m.write(filepath.Join(m.root, "programs", name), "#!/bin/sh\necho \"${0##*/} $*\" >>'"+filepath.Join(m.root, "log")+"'\n"+script+"\n")
}

func (m *fakeMac) log() string { return m.read(filepath.Join(m.root, "log")) }

func (m *fakeMac) read(path string) string {
	raw, _ := os.ReadFile(path)
	return string(raw)
}

// wasWorker makes it a Mac that has its whole fleet to itself: a coordinator
// and a worker of its own, joined at url.
func (m *fakeMac) wasWorker(url string) {
	m.t.Helper()
	if err := paths.WriteSystem(m.sys); err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(paths.ReloadSystem)
	if err := os.MkdirAll(m.sys.State, 0o755); err != nil {
		m.t.Fatal(err)
	}
	_, pin, err := link.LoadOrCreateCert(m.sys.State)
	if err != nil {
		m.t.Fatal(err)
	}
	for _, label := range []string{WorkerLabel, CoordinatorLabel} {
		m.write(DaemonPlistPath(label), "")
	}
	m.joined(url, pin)
}

func (m *fakeMac) joined(url, pin string) {
	m.write(filepath.Join(m.sys.State, "worker.json"), `{"url":"`+url+`","pin":"`+pin+`","token":"t","name":"mini"}`)
}

func (m *fakeMac) install(o Options) (Result, error) {
	o.Person, o.Exe = ann, m.exe
	_, res, err := Install(o)
	return res, err
}

// refuses checks that o is refused for a reason that says why, before
// anything changed, and that setup knew without an administrator.
func (m *fakeMac) refuses(o Options, why string) {
	m.t.Helper()
	before := m.holds()
	o.Person = ann
	if err := Refusal(o); err == nil || !strings.Contains(err.Error(), why) {
		m.t.Errorf("before the password: %v, want %q", err, why)
	}
	if _, err := m.install(o); err == nil || !strings.Contains(err.Error(), why) {
		m.t.Errorf("refused with %v, want %q", err, why)
	}
	if after := m.holds(); after != before {
		m.t.Errorf("it changed the Mac from\n%s\nto\n%s", before, after)
	}
}

// holds lists all files but the log.
func (m *fakeMac) holds() string {
	var out []string
	_ = filepath.WalkDir(m.root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && p != filepath.Join(m.root, "log") {
			target, _ := os.Readlink(p)
			out = append(out, strings.TrimPrefix(p, m.root)+" "+target+" "+m.read(p))
		}
		return nil
	})
	return strings.Join(out, "\n")
}

// A new coordinator-only Mac gets its one daemon and the command, and a Mac
// that ran jobs loses its worker.
func TestInstallACoordinatorOnlyMac(t *testing.T) {
	for _, before := range []string{"new", "a worker too"} {
		t.Run(before, func(t *testing.T) {
			m := newFakeMac(t)
			if before != "new" {
				m.wasWorker("https://127.0.0.1:7743")
				m.write(sudoersPath, "rule")
			}
			if _, err := m.install(Options{CoordinatorOnly: true}); err != nil {
				t.Fatal(err)
			}
			paths.ReloadSystem()
			if sys, ok := paths.SystemInstall(); !ok || !sys.CoordinatorOnly() || sys.LinkPeers != "local" {
				t.Errorf("installed %+v, %v", sys, ok)
			}
			if !strings.Contains(m.read(DaemonPlistPath(CoordinatorLabel)), "<string>--link-peers</string><string>local</string>") {
				t.Error("no coordinator that serves its own networks")
			}
			for _, p := range []string{DaemonPlistPath(WorkerLabel), sudoersPath, filepath.Join(m.sys.State, "worker.json")} {
				if exists(p) {
					t.Errorf("%s is there", p)
				}
			}
			if to, _ := os.Readlink(cliLink); to != filepath.Join(m.sys.Bin, "takt") {
				t.Errorf("the command is a link to %q", to)
			}
			if log := m.log(); !strings.Contains(log, "launchctl bootstrap system "+DaemonPlistPath(CoordinatorLabel)) || strings.Contains(log, "bootstrap system "+DaemonPlistPath(WorkerLabel)) {
				t.Errorf("it ran\n%s", log)
			}
		})
	}
}

// A worker behind a tunnel dials loopback, as a coordinator's own does. It
// is another fleet's all the same: its credential would be lost here, and it
// would stay in that fleet's list for good.
func TestATunneledWorkerIsAnotherFleets(t *testing.T) {
	m := newFakeMac(t)
	m.wasWorker("https://127.0.0.1:7743")
	m.joined("https://127.0.0.1:17743", "sha256//someone-else")
	m.refuses(Options{CoordinatorOnly: true}, "takt uninstall takes it out of that fleet first")

	// Without the right to read this Mac's key, setup can't tell yet, and
	// leaves it to the install.
	key := filepath.Join(m.sys.State, "link-key.pem")
	if err := os.Chmod(key, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(key); errors.Is(err, os.ErrPermission) {
		if err := Refusal(Options{CoordinatorOnly: true, Person: ann}); err != nil {
			t.Errorf("before the password: %v", err)
		}
	}
}

// link_peers is edited by hand. A value takt serve would refuse at every
// start is refused while someone looks.
func TestAnUnknownLinkPeersIsRefused(t *testing.T) {
	m := newFakeMac(t)
	m.wasWorker("https://127.0.0.1:7743")
	sys := m.sys
	sys.Role, sys.LinkPeers = paths.RoleCoordinator, "all"
	if err := paths.WriteSystem(sys); err != nil {
		t.Fatal(err)
	}
	m.refuses(Options{CoordinatorOnly: true}, `is "all": make it "any" or "local"`)
	m.refuses(Options{}, `is "all"`) // an update
}
