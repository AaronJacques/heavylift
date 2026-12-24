package sysinstall

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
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

// Another program named takt is never replaced, neither in /usr/local/bin,
// where the install needs the name, nor in the person's own folder. A takt
// is, a link to one and one to a takt that is gone included, and setup says
// so first.
func TestAnotherProgramIsNeverReplaced(t *testing.T) {
	only := Options{CoordinatorOnly: true}
	m := newFakeMac(t)
	own := filepath.Join(m.home(), ".local", "bin", "takt")
	m.write(cliLink, "a metronome")
	m.refuses(only, "is another program, not Takt")
	m.refuses(Options{RunsJobs: true, Coordinator: true}, "is another program, not Takt")
	if err := linkCLI(m.exe, cliLink); err == nil || m.read(cliLink) != "a metronome" {
		t.Errorf("replaced: %v", err)
	}
	if err := os.Remove(cliLink); err != nil {
		t.Fatal(err)
	}
	m.write(filepath.Join(m.root, "opt", "takt"), "a metronome")
	if err := os.Symlink(filepath.Join(m.root, "opt", "takt"), cliLink); err != nil {
		t.Fatal(err)
	}
	m.refuses(only, "is another program, not Takt")
	if err := os.Remove(cliLink); err != nil {
		t.Fatal(err)
	}

	m.write(cliLink, "takt.now/takt/ of last year")
	m.write(own, "a metronome")
	said := strings.Join(Replaces(ann), "\n")
	if !strings.Contains(said, cliLink+" now replaced") || strings.Contains(said, own) {
		t.Errorf("setup says:\n%s", said)
	}
	res, err := m.install(only)
	if err != nil {
		t.Fatal(err)
	}
	if notes := strings.Join(res.Notes, "\n"); m.read(own) != "a metronome" || !strings.Contains(notes, own+" is another program") {
		t.Errorf("%s holds %q; notes:\n%s", own, m.read(own), notes)
	}
	if to, _ := os.Readlink(cliLink); to != filepath.Join(m.sys.Bin, "takt") {
		t.Errorf("the command is a link to %q", to)
	}

	if err := os.Remove(own); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(m.root, "gone", "takt"), own); err != nil {
		t.Fatal(err)
	}
	if said := Replaces(ann); len(said) != 1 || !strings.Contains(said[0], own+", an earlier takt, replaced by a link") {
		t.Errorf("set up already, setup says %q", said)
	}
	if _, err := m.install(only); err != nil {
		t.Fatal(err)
	}
	if to, _ := os.Readlink(own); to != cliLink {
		t.Errorf("%s is a link to %q", own, to)
	}
	if said := Replaces(ann); len(said) != 0 {
		t.Errorf("with all in place, setup says %q", said)
	}
}

// Folders that aren't Takt's alone are in the list too when it makes them.
func TestSetupSaysWhichFoldersStay(t *testing.T) {
	m := newFakeMac(t)
	if err := os.Remove(filepath.Dir(cliLink)); err != nil {
		t.Fatal(err)
	}
	want := []string{"the folder " + filepath.Dir(cliLink) + ", which stays after takt uninstall", "the folder " + filepath.Dir(m.sys.Bin) + ", which stays after takt uninstall"}
	if said := Replaces(ann); !slices.Equal(said, want) {
		t.Errorf("setup says %q, want %q", said, want)
	}
}

// A build that is no release's takes the coordinator's builds for the other
// machines from it when it comes without its own. An update and a setup
// refuse that, with the command that brings them.
func TestAnUpdateKeepsTheOtherMachinesBuilds(t *testing.T) {
	was := model.BuildVersion
	t.Cleanup(func() { model.BuildVersion = was })
	model.BuildVersion = "0.4.0+bbbbbbbb"
	only := Options{CoordinatorOnly: true}
	m := newFakeMac(t)
	m.wasWorker("https://127.0.0.1:7743")
	served := filepath.Join(m.sys.Home, "builds")
	m.write(filepath.Join(served, "takt-windows-amd64.exe"), "old")
	m.write(filepath.Join(served, "VERSION"), "0.4.0+aaaaaaaa\n")
	m.refuses(Options{}, `system update --builds "$PWD"`)
	m.refuses(Options{Coordinator: true, RunsJobs: true}, "builds of 0.4.0+aaaaaaaa, and this takt is 0.4.0+bbbbbbbb")
	m.refuses(only, `setup --coordinator-only --builds "$PWD"`)

	// With them, or as a release, whose builds it fetches, it goes on.
	src := filepath.Join(m.root, "new-builds")
	m.write(filepath.Join(src, "takt-windows-amd64.exe"), "new")
	m.write(filepath.Join(src, "VERSION"), model.BuildVersion)
	if err := Refusal(Options{Builds: src, Person: ann}); err != nil {
		t.Errorf("with its builds: %v", err)
	}
	model.BuildVersion = "0.4.1"
	if err := Refusal(Options{Person: ann}); err != nil {
		t.Errorf("a release: %v", err)
	}
	model.BuildVersion = "0.4.0+bbbbbbbb"
	if _, err := m.install(Options{CoordinatorOnly: true, Builds: src}); err != nil {
		t.Fatal(err)
	}
	if got := m.read(filepath.Join(served, "takt-windows-amd64.exe")); got != "new" {
		t.Errorf("it serves %q", got)
	}
	// Now they are this version's, and setup again needs none.
	if res, err := m.install(only); err != nil || strings.Contains(strings.Join(res.Notes, "\n"), "no release's") {
		t.Errorf("setup again: %v, %q", err, res.Notes)
	}
}

// The builds of a person's own coordinator move with it.
func TestAMovedCoordinatorKeepsTheOtherMachinesBuilds(t *testing.T) {
	m := newFakeMac(t)
	m.write(filepath.Join(m.home(), ".local", "share", "takt", "bin", "takt-linux-amd64"), "old")
	m.refuses(Options{CoordinatorOnly: true}, "builds of an unknown version")
}

// A new coordinator with a build of its own and none for the others is let
// in: no machine loses anything. Setup says what it lacks.
func TestANewCoordinatorSaysItHasNoBuilds(t *testing.T) {
	m := newFakeMac(t)
	o := Options{CoordinatorOnly: true, Person: ann}
	if notes := strings.Join(CoordinatorNotes(o), "\n"); !strings.Contains(notes, "other machines can't join or update until") {
		t.Errorf("before the password: %q", notes)
	}
	if res, err := m.install(o); err != nil || !strings.Contains(strings.Join(res.Notes, "\n"), "other machines can't join or update until") {
		t.Errorf("%v, %q", err, res.Notes)
	}
}

// aJobStarts is a script that has the worker take a job, as this test's
// process, while the install runs.
func (m *fakeMac) aJobStarts() string {
	ready := filepath.Join(m.root, "job")
	m.write(filepath.Join(ready, "req.json"), `{"job_id":"20260102-030405-0a1b2c3d","attempt":1}`)
	m.write(filepath.Join(ready, "pid"), strconv.Itoa(os.Getpid()))
	jobs := filepath.Join(m.sys.Cache, "jobs")
	return "[ -d '" + ready + "' ] && /bin/mkdir -p '" + jobs + "' && /bin/mv '" + ready + "' '" + jobs + "/20260102-030405-0a1b2c3d-r1'"
}

// A job that starts between the look for jobs and the worker's end keeps the
// Mac a worker: the install refuses, and the worker goes on.
func TestAJobThatStartsMeanwhileKeepsItsWorker(t *testing.T) {
	m := newFakeMac(t)
	m.wasWorker("https://127.0.0.1:7743")
	m.program("launchctl", `case "$*" in "bootout system/`+WorkerLabel+`") `+m.aJobStarts()+`;; print*) exit 1;; esac`)
	if _, err := m.install(Options{CoordinatorOnly: true}); err == nil || !strings.Contains(err.Error(), "1 job(s) still run here, 20260102-030405-0a1b2c3d first") {
		t.Errorf("refused with %v", err)
	}
	if !exists(filepath.Join(m.sys.State, "worker.json")) || !exists(DaemonPlistPath(WorkerLabel)) || exists(cliLink) {
		t.Error("it changed the Mac")
	}
	if log := m.log(); !strings.HasSuffix(log, "launchctl bootstrap system "+DaemonPlistPath(WorkerLabel)+"\n") {
		t.Errorf("the worker wasn't started again:\n%s", log)
	}
}

// So does an install that fails before the Mac has its new role.
func TestAFailedInstallKeepsTheWorker(t *testing.T) {
	m := newFakeMac(t)
	m.wasWorker("https://127.0.0.1:7743")
	if err := os.Remove(m.exe); err != nil {
		t.Fatal(err)
	}
	if _, err := m.install(Options{CoordinatorOnly: true}); err == nil {
		t.Fatal("installed a program that isn't there")
	}
	if log := m.log(); !strings.HasSuffix(log, "launchctl bootstrap system "+DaemonPlistPath(WorkerLabel)+"\n") {
		t.Errorf("the worker wasn't started again:\n%s", log)
	}
}

// The Linux VM outlives the worker that would stop it, so the install does.
// Its images stay, and setup says so first.
func TestTheLinuxVMStopsWithItsWorker(t *testing.T) {
	m := newFakeMac(t)
	m.wasWorker("https://127.0.0.1:7743")
	tart, images := filepath.Join(m.sys.Home, ".local", "bin", "tart"), filepath.Join(m.sys.Home, ".tart")
	m.write(tart, "")
	m.write(filepath.Join(images, "vms", "takt-linux", "disk.img"), "")
	m.write(filepath.Join(m.home(), ".tart", "vms", "mine", "disk.img"), "")
	said := Leftovers(ann)
	if len(said) != 2 || !strings.Contains(said[0], images) || !strings.HasPrefix(said[1], filepath.Join(m.home(), ".tart")+" stays") {
		t.Errorf("setup says %q", said)
	}
	if _, err := m.install(Options{CoordinatorOnly: true}); err != nil {
		t.Fatal(err)
	}
	log := m.log()
	worker, vm := strings.Index(log, "launchctl bootout system/"+WorkerLabel), strings.Index(log, "sudo -n -u takt -H "+tart+" stop takt-linux")
	if worker < 0 || vm < worker {
		t.Errorf("the VM wasn't stopped after the worker:\n%s", log)
	}
}

// takt uninstall finds what an install that failed halfway left, by its
// marker. An install of the person's own is still theirs until it has moved.
func TestAFailedInstallCanBeUninstalled(t *testing.T) {
	for _, moves := range []bool{false, true} {
		m := newFakeMac(t)
		m.program("dseditgroup", "exit 1") // just after the account is made
		if moves {
			m.write(filepath.Join(m.home(), "Library", "LaunchAgents", WorkerLabel+".plist"), "")
		}
		if _, err := m.install(Options{CoordinatorOnly: true}); err == nil {
			t.Fatal("installed without the group")
		}
		paths.ReloadSystem()
		if _, found := paths.SystemInstall(); found == moves {
			t.Errorf("with an install of the person's own %v: uninstall finds it %v", moves, found)
		}
	}
	m := newFakeMac(t)
	m.write(filepath.Join(m.home(), "Library", "LaunchAgents", WorkerLabel+".plist"), "")
	if err := os.Remove(m.exe); err != nil {
		t.Fatal(err)
	}
	if _, err := m.install(Options{CoordinatorOnly: true}); err == nil {
		t.Fatal("installed a program that isn't there")
	}
	paths.ReloadSystem()
	if _, found := paths.SystemInstall(); !found {
		t.Error("after the move, uninstall finds nothing")
	}
}

// Builds that can't be put in place don't leave the fleet without its
// coordinator.
func TestACoordinatorStartsAgainWithoutItsNewBuilds(t *testing.T) {
	m := newFakeMac(t)
	m.wasWorker("https://127.0.0.1:7743")
	src := filepath.Join(m.root, "new-builds")
	m.write(filepath.Join(src, "takt-linux-amd64"), "new")
	m.write(filepath.Join(src, "VERSION"), model.BuildVersion)
	m.program("launchctl", `case "$*" in print*) exit 1;; "bootout system/`+CoordinatorLabel+`") /bin/chmod 555 '`+m.sys.Home+`';; esac`)
	_, err := m.install(Options{Builds: src})
	if cerr := os.Chmod(m.sys.Home, 0o755); cerr != nil {
		t.Fatal(cerr)
	}
	if err == nil || !strings.Contains(err.Error(), "the fleet's builds") {
		t.Fatalf("it ended with %v", err)
	}
	if log := m.log(); !strings.HasSuffix(log, "launchctl bootstrap system "+DaemonPlistPath(CoordinatorLabel)+"\n") {
		t.Errorf("the coordinator wasn't started again:\n%s", log)
	}
}
