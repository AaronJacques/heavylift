//go:build !windows

package simfleet

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// Config is where a fleet lives and what it runs.
type Config struct {
	Dir       string // its folder: everything it writes is in here
	Takt, Sim string // cmd/takt and cmd/takt-sim, both built with the taktsim tag (see Build)
	Web       string // where the dashboard is served, "" for nowhere
	// CoordinatorOnly has the coordinator's computer be one that was set up
	// with takt setup --coordinator-only.
	CoordinatorOnly bool
}

// Fleet is a running fleet.
type Fleet struct {
	cfg   Config
	sink  *Sink
	coord *node
	nodes map[string]*node // the machines, by name
	order []string

	linkAddr string // the coordinator's, the same after a restart

	hold     *os.File // its folder's marker, locked: see holdFolder
	guard    *exec.Cmd
	guardPin io.Closer // the guard ends the fleet once this closes
	once     sync.Once
	closeErr error
}

// node is a computer of the fleet: a machine, or the coordinator's.
type node struct {
	dir   string // bin, home, tmp and its log
	proxy *Proxy // a machine's network
	mac   string

	mu    sync.Mutex
	cmd   *exec.Cmd // its worker, or the coordinator
	ended chan struct{}
	state string // on, asleep or off
}

const (
	on     = "on"
	asleep = "asleep"
	off    = "off"

	// marker names a folder as a fleet's, which it may empty.
	marker = "simulated-fleet"
	// startWait is how long a coordinator or a worker gets to come up on a
	// busy computer.
	startWait = 60 * time.Second
	// maxSocketPath is the shortest limit an OS sets on a socket's path.
	maxSocketPath = 103
)

var machineName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)

// Run starts a fleet and returns once every machine is online. Close ends it.
func Run(ctx context.Context, cfg Config, machines ...Machine) (f *Fleet, err error) {
	if err := untried(); err != nil {
		return nil, err
	}
	var hold *os.File
	if cfg.Dir, hold, err = prepareDir(cfg.Dir); err != nil {
		return nil, err
	}
	f = &Fleet{cfg: cfg, hold: hold, nodes: map[string]*node{}, coord: &node{dir: filepath.Join(cfg.Dir, "c"), state: off}}
	defer func() {
		if err != nil {
			err = errors.Join(err, f.Close())
			f = nil
		}
	}()
	if f.sink, err = NewSink(f.woken); err != nil {
		return f, err
	}
	if err = f.startGuard(); err != nil {
		return f, err
	}
	if err = f.furnish(f.coord.dir); err != nil {
		return f, err
	}
	if err = writeDisk(f.coord.dir, disk(300, 500)); err != nil {
		return f, err
	}
	if cfg.CoordinatorOnly {
		if err = writeRole(f.coord.dir); err != nil {
			return f, err
		}
	}
	if err = f.startCoordinator(ctx); err != nil {
		return f, err
	}
	for _, m := range machines {
		if err = f.join(ctx, m); err != nil {
			return f, fmt.Errorf("%s: %w", m.Name, err)
		}
	}
	return f, nil
}

// ErrUntried is Run's answer where no fleet has run yet.
var ErrUntried = errors.New("a simulated fleet has only been run on macOS so far; TAKT_SIMFLEET=on tries it here")

// hostOS is this computer's; tests replace it.
var hostOS = runtime.GOOS

// untried is ErrUntried where that holds, unless someone asked to try.
func untried() error {
	if hostOS != "darwin" && os.Getenv("TAKT_SIMFLEET") != "on" {
		return ErrUntried
	}
	return nil
}

// prepareDir makes dir an empty folder for a fleet, and returns its real
// path and its marker, held. It empties only a folder a fleet left behind.
func prepareDir(dir string) (string, *os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", nil, err
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return "", nil, err
	}
	if sock := filepath.Join(dir, "c", "state", "coord.sock"); len(sock) > maxSocketPath {
		return "", nil, fmt.Errorf("%s is too long a path for the coordinator's socket: use a folder at most %d bytes long", dir, maxSocketPath-len("/c/state/coord.sock"))
	}
	if err := removeFleet(dir); err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", nil, err
	}
	hold, err := holdFolder(dir, os.O_CREATE)
	if err != nil {
		return "", nil, err
	}
	_, err = fmt.Fprintln(hold, os.Getpid())
	return dir, hold, err
}

// errHeld is holdFolder's answer while a fleet has the folder.
var errHeld = errors.New("end it first")

// holdFolder opens and locks the marker of the fleet folder dir. A fleet
// holds it as long as the process that runs it or its guard lives, so its
// folder is taken even when every machine in it is off.
func holdFolder(dir string, create int) (*os.File, error) {
	path := filepath.Join(dir, marker)
	hold, err := os.OpenFile(path, os.O_RDWR|create, 0o600)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(hold.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		// The lock of a marker someone removed meanwhile holds nothing.
		var mine, there os.FileInfo
		if mine, err = hold.Stat(); err == nil {
			if there, err = os.Stat(path); err == nil && os.SameFile(mine, there) {
				return hold, nil
			}
		}
	}
	pid, _ := io.ReadAll(hold)
	hold.Close()
	return nil, fmt.Errorf("the fleet in %s still runs (process %s): %w", dir, strings.TrimSpace(string(pid)), errHeld)
}

// removeFleet removes the folder of a fleet that has ended. An empty folder
// goes too; one with anything else in it stays, and is an error.
func removeFleet(dir string) error {
	left, err := os.ReadDir(dir)
	if os.IsNotExist(err) || err == nil && len(left) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dir, marker)); err != nil {
		return fmt.Errorf("%s isn't empty, and no simulated fleet made it", dir)
	}
	hold, err := holdFolder(dir, 0)
	if err != nil {
		return err
	}
	defer hold.Close()
	computers, err := computerDirs(dir)
	if err != nil {
		return err
	}
	for _, c := range computers {
		pids, _, err := machineProcs(c)
		if err != nil {
			return err
		}
		if len(pids) > 0 {
			return fmt.Errorf("the fleet in %s still runs (processes %v): end it first", dir, pids)
		}
	}
	return os.RemoveAll(dir)
}

// computerDirs are the folders of the computers of the fleet in dir, the
// coordinator's first.
func computerDirs(dir string) ([]string, error) {
	dirs := []string{computerDir(dir, "")}
	machines, err := os.ReadDir(filepath.Join(dir, "m"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, m := range machines {
		dirs = append(dirs, computerDir(dir, m.Name()))
	}
	return dirs, nil
}

// EndProcesses ends every process of the fleet in dir, whoever started it.
// The coordinator goes first: it does nothing about the others' end.
func EndProcesses(dir string) error {
	computers, err := computerDirs(dir)
	errs := []error{err}
	for _, c := range computers {
		errs = append(errs, powerCut(c))
	}
	return errors.Join(errs...)
}

// Guard ends the fleet in dir once in closes: when the process that runs the
// fleet is gone, however it went.
func Guard(dir string, in io.Reader) error {
	_, _ = io.Copy(io.Discard, in)
	return EndProcesses(dir)
}

func (f *Fleet) startGuard() error {
	cmd := exec.Command(f.cfg.Sim, "guard", f.cfg.Dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // a Ctrl-C isn't for it
	cmd.ExtraFiles = []*os.File{f.hold}                  // the folder is taken until it is done
	pin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	f.guard, f.guardPin = cmd, pin
	return nil
}

// furnish gives a computer its folders and its own copies of the programs.
func (f *Fleet) furnish(dir string) error {
	for _, d := range []string{"bin", "home", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return err
		}
	}
	if err := linkOrCopy(f.cfg.Takt, filepath.Join(dir, "bin", "takt")); err != nil {
		return err
	}
	if err := linkOrCopy(f.cfg.Sim, filepath.Join(dir, "bin", "takt-sim")); err != nil {
		return err
	}
	return refuse(dir)
}

// hostOnly are the programs that reach what this computer has one of,
// whatever the home: its VMs and their images (Tart's, and in them Takt's
// Linux VM), its Docker, its services, and all of it as root.
var hostOnly = []string{"tart", "docker", "launchctl", "sudo"}

// refusedLog is where a computer's stand-ins say what they refused.
const refusedLog = "refused"

// refuse gives a computer stand-ins for hostOnly that only refuse. They are
// where Takt looks before anywhere else: in ~/.local/bin, which it tries
// first for Tart and puts first on a job's PATH, and environ on every other.
func refuse(dir string) error {
	bin := filepath.Join(dir, "home", ".local", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		return err
	}
	for _, name := range hostOnly {
		script := fmt.Sprintf("#!/bin/sh\necho \"%s $*\" >>'%s'\necho '%s: a simulated computer never reaches the real one' >&2\nexit 1\n",
			name, strings.ReplaceAll(filepath.Join(dir, refusedLog), "'", `'\''`), name)
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			return err
		}
	}
	return nil
}

// environ is the whole environment of a computer's processes: nothing of
// this process's own reaches them.
func environ(dir string) []string {
	bin, home := filepath.Join(dir, "bin"), filepath.Join(dir, "home")
	env := []string{
		"PATH=" + filepath.Join(home, ".local", "bin") + ":" + bin + ":/usr/bin:/bin:/usr/sbin:/sbin", // hostOnly's stand-ins first
		"HOME=" + home,
		"TMPDIR=" + filepath.Join(dir, "tmp"),
		"TAKT_SYSTEM_MARKER=none", // never this computer's own Takt
		"TAKT_WINDOWS_VMS=off",
		"TAKT_SIM_DISK=" + filepath.Join(dir, diskFile),
		"DOCKER_HOST=unix:///nonexistent/docker.sock", // nor its Docker, which a runner tidies
		"TART_HOME=" + filepath.Join(home, ".tart"),   // nor its VMs: Tart goes by the user, not by HOME
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
	}
	if filepath.Base(filepath.Dir(dir)) != "m" { // the coordinator's computer
		if _, err := os.Stat(roleFile(dir)); err == nil {
			env = append(env, "TAKT_SYSTEM_MARKER="+roleFile(dir)) // the last one counts
		}
		return append(env, "TAKT_STATE_DIR="+filepath.Join(dir, "state"), "TAKT_CACHE_DIR="+filepath.Join(dir, "cache"))
	}
	return append(env, "TAKT_WORKER_BIN="+filepath.Join(bin, "takt"), "TAKT_LINUX_NATIVE=1")
}

// roleFile is a coordinator-only computer's system.json.
func roleFile(dir string) string { return filepath.Join(dir, "system.json") }

func writeRole(dir string) error {
	data, err := json.Marshal(paths.System{Account: "takt", Home: filepath.Join(dir, "home"), State: filepath.Join(dir, "state"),
		Cache: filepath.Join(dir, "cache"), Bin: filepath.Join(dir, "bin"), Role: paths.RoleCoordinator})
	if err != nil {
		return err
	}
	return os.WriteFile(roleFile(dir), data, 0o600)
}

// computerDir is the folder of a machine of the fleet in dir, or of the
// coordinator's computer for "".
func computerDir(dir, machine string) string {
	if machine == "" {
		return filepath.Join(dir, "c")
	}
	return filepath.Join(dir, "m", machine)
}

// CLI is takt run on a machine, or on the coordinator's computer for "",
// from its home.
func (f *Fleet) CLI(machine string, args ...string) *exec.Cmd {
	dir := computerDir(f.cfg.Dir, machine)
	cmd := exec.Command(filepath.Join(dir, "bin", "takt"), args...)
	cmd.Env, cmd.Dir = environ(dir), filepath.Join(dir, "home")
	return cmd
}

func (f *Fleet) takt(machine string, args ...string) (string, error) {
	var stderr strings.Builder
	cmd := f.CLI(machine, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("takt %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// start runs the computer's service, its output added to its log.
func (n *node) start(cmd *exec.Cmd) error {
	log, err := os.OpenFile(filepath.Join(n.dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // what it leaves behind is in its session
	if err := cmd.Start(); err != nil {
		return err
	}
	ended := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(ended)
	}()
	n.cmd, n.ended, n.state = cmd, ended, on
	return nil
}

// tail is the end of the computer's log, for an error.
func (n *node) tail() string {
	raw, _ := os.ReadFile(filepath.Join(n.dir, "log"))
	if len(raw) > 2000 {
		raw = raw[len(raw)-2000:]
	}
	return string(raw)
}

// until asks ok again and again until it says yes, the service of n ends,
// or startWait has passed.
func (n *node) until(ctx context.Context, what string, ok func() error) error {
	ctx, cancel := context.WithTimeout(ctx, startWait)
	defer cancel()
	for {
		err := ok()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w\n%s", what, err, n.tail())
		case <-n.ended:
			return fmt.Errorf("%s: its process ended\n%s", what, n.tail())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (f *Fleet) startCoordinator(ctx context.Context) error {
	addr := f.linkAddr
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	args := []string{"serve", "--link", addr, "--web", f.cfg.Web}
	if f.cfg.CoordinatorOnly {
		args = append(args, "--link-peers", "local")
	}
	cmd := f.CLI("", args...)
	cmd.Env = append(cmd.Env, "TAKT_LINK_HOSTS=127.0.0.1", "TAKT_NO_ADVERTISE=1", "TAKT_SIM_WAKE="+f.sink.Addr())
	if err := f.coord.start(cmd); err != nil {
		return err
	}
	return f.coord.until(ctx, "the coordinator didn't come up", func() error {
		if f.linkAddr != "" {
			_, err := f.status()
			return err
		}
		cfg, err := f.joinConfig()
		if err == nil {
			f.linkAddr = strings.TrimPrefix(cfg.URL, "https://")
		}
		return err
	})
}

var joinLine = regexp.MustCompile(`(?m)^takt worker join --url '(https://127\.0\.0\.1:[1-9][0-9]*)' --urls '[^']*' --pin '([^']+)' --token (\S+)`)

// joinConfig is what a machine's join line would leave there. takt worker
// join itself would set up a service on this computer.
func (f *Fleet) joinConfig() (cfg link.WorkerConfig, err error) {
	out, err := f.takt("", "join-command")
	if err != nil {
		return cfg, err
	}
	m := joinLine.FindStringSubmatch(out)
	if m == nil {
		return cfg, errors.New("takt join-command printed no line for a machine with takt installed")
	}
	return link.WorkerConfig{URL: m[1], Pin: m[2], Token: m[3]}, nil
}

func (f *Fleet) join(ctx context.Context, m Machine) error {
	if !machineName.MatchString(m.Name) || f.nodes[m.Name] != nil {
		return errors.New("a machine needs a name of its own, of small letters, digits and dashes")
	}
	n := &node{dir: computerDir(f.cfg.Dir, m.Name), state: off}
	if err := f.furnish(n.dir); err != nil {
		return err
	}
	if m.Probe.Power != nil {
		n.mac = m.Probe.Power.MAC
	}
	if err := writeMachine(n.dir, m); err != nil {
		return err
	}
	cfg, err := f.joinConfig()
	if err != nil {
		return err
	}
	if n.proxy, err = NewProxy(f.linkAddr); err != nil {
		return err
	}
	f.nodes[m.Name] = n
	f.order = append(f.order, m.Name)
	cfg.Name, cfg.URL = m.Name, "https://"+n.proxy.Addr()
	if err := writeLinkConfig(filepath.Join(n.dir, "home"), cfg); err != nil {
		return err
	}
	if err := f.Boot(m.Name); err != nil {
		return err
	}
	if err := f.WaitOnline(ctx, m.Name); err != nil {
		return err
	}
	if m.LinuxVM {
		if _, err := f.takt("", "machine", "set", m.Name, "--linux-vm", "on"); err != nil {
			return err
		}
		// Its features came back with the next probe, not with the setting.
		return n.until(ctx, "its Linux VM didn't come on", func() error {
			got, err := f.Machine(m.Name)
			if err == nil && !got.HasFeature("linux-vm") {
				err = fmt.Errorf("it offers %v", got.Features)
			}
			return err
		})
	}
	return nil
}

func (f *Fleet) node(machine string) (*node, error) {
	if machine == "" {
		return f.coord, nil
	}
	if n := f.nodes[machine]; n != nil {
		return n, nil
	}
	return nil, fmt.Errorf("no machine named %q in this fleet (%s)", machine, strings.Join(f.order, ", "))
}

// machine is node for what the coordinator's computer can't do.
func (f *Fleet) machine(name string) (*node, error) {
	if name == "" {
		return nil, errors.New("name a machine: the coordinator's own computer never sleeps or changes")
	}
	return f.node(name)
}

// status is takt status --json, as the coordinator's computer has it.
func (f *Fleet) status() (st model.StatusSummary, err error) {
	out, err := f.takt("", "status", "--json")
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal([]byte(out), &st)
}

// Machine is what the coordinator knows of a machine now.
func (f *Fleet) Machine(name string) (model.MachineStatus, error) {
	st, err := f.status()
	if err != nil {
		return model.MachineStatus{}, err
	}
	for _, m := range st.Machines {
		if m.Name == name {
			return m, nil
		}
	}
	return model.MachineStatus{}, fmt.Errorf("the coordinator knows no %s", name)
}

// Job is what the coordinator says of a job that ended lately or hasn't yet.
func (f *Fleet) Job(id string) (model.Job, error) {
	st, err := f.status()
	if err != nil {
		return model.Job{}, err
	}
	for _, jobs := range [][]model.Job{st.Running, st.Queued, st.Recent} {
		for _, j := range jobs {
			if j.ID == id {
				return j, nil
			}
		}
	}
	return model.Job{}, fmt.Errorf("the coordinator knows no job %s", id)
}

// WaitOnline waits until a machine answered the coordinator after now. Its
// state alone can be from before a restart.
func (f *Fleet) WaitOnline(ctx context.Context, name string) error {
	n, err := f.node(name)
	if err != nil {
		return err
	}
	since := time.Now()
	return n.until(ctx, name+" didn't come online", func() error {
		m, err := f.Machine(name)
		if err == nil && (!m.Online || !m.LastProbeAt.After(since)) {
			err = fmt.Errorf("online %v, last answered at %s", m.Online, m.LastProbeAt.Format("15:04:05"))
		}
		return err
	})
}

// Boot starts a machine that is off, or the coordinator for "".
func (f *Fleet) Boot(machine string) error {
	n, err := f.node(machine)
	if err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.state != off {
		return fmt.Errorf("%s is %s", computer(machine), n.state)
	}
	if machine == "" {
		return f.startCoordinator(context.Background())
	}
	// The worker says over this pipe when it is put to sleep.
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd := exec.Command(filepath.Join(n.dir, "bin", "takt-sim"), "worker", n.dir)
	cmd.Env, cmd.Dir, cmd.ExtraFiles = environ(n.dir), n.dir, []*os.File{w}
	err = n.start(cmd)
	w.Close()
	if err != nil {
		r.Close()
		return err
	}
	go func() {
		defer r.Close()
		for events := bufio.NewScanner(r); events.Scan(); {
			if err := f.doze(machine); err != nil {
				f.note("%s didn't fall asleep: %v", machine, err)
			}
		}
	}()
	n.proxy.Set(Up)
	return nil
}

// note adds a line to the fleet's own log, for what no caller hears of.
func (f *Fleet) note(format string, args ...any) {
	if log, err := os.OpenFile(filepath.Join(f.cfg.Dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		defer log.Close()
		fmt.Fprintf(log, time.Now().Format("15:04:05 ")+format+"\n", args...)
	}
}

func computer(machine string) string {
	if machine == "" {
		return "the coordinator"
	}
	return machine
}

// PowerOff pulls a machine's plug, or the coordinator's for "": its
// processes are gone and its connections say nothing. Boot brings it back.
func (f *Fleet) PowerOff(machine string) error {
	n, err := f.node(machine)
	if err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.state == off {
		return fmt.Errorf("%s is off", computer(machine))
	}
	if n.proxy != nil {
		n.proxy.Set(Hole)
	}
	if err := powerCut(n.dir); err != nil {
		return err
	}
	<-n.ended
	n.state = off
	return nil
}

// Sleep has the coordinator put a machine to sleep, and returns once it
// sleeps. One the coordinator can't sleep, as a laptop, just falls asleep.
func (f *Fleet) Sleep(machine string) error {
	n, err := f.machine(machine)
	if err != nil {
		return err
	}
	m, err := readMachine(n.dir)
	if err != nil {
		return err
	}
	if !m.Probe.Power.Ready() {
		return f.doze(machine)
	}
	if _, err := f.takt("", "sleep", machine); err != nil {
		return err
	}
	return n.until(context.Background(), machine+" didn't fall asleep", func() error {
		if n.is(asleep) {
			return nil
		}
		return errors.New("its worker still runs")
	})
}

func (n *node) is(state string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.state == state
}

// doze is the machine falling asleep: first its network goes, then
// everything on it stands still.
func (f *Fleet) doze(machine string) error {
	n := f.nodes[machine]
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.state != on {
		return fmt.Errorf("%s is %s", machine, n.state)
	}
	n.proxy.Set(Hole)
	if _, err := freeze(n.dir); err != nil {
		return err
	}
	n.state = asleep
	return nil
}

// Wake wakes a sleeping machine by hand, as its power button does. The
// coordinator wakes it with CLI("", "wake", machine).
func (f *Fleet) Wake(machine string) error {
	n, err := f.node(machine)
	if err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.state != asleep {
		return fmt.Errorf("%s is %s", computer(machine), n.state)
	}
	if err := thaw(n.dir); err != nil {
		return err
	}
	n.state = on
	n.proxy.Set(Up)
	return nil
}

// woken wakes the machine a wake packet is for, if it sleeps and listens.
func (f *Fleet) woken(mac string) {
	for name, n := range f.nodes {
		if !strings.EqualFold(n.mac, mac) || !n.is(asleep) {
			continue
		}
		if m, err := readMachine(n.dir); err == nil && !m.IgnoresWake {
			if err := f.Wake(name); err != nil {
				f.note("%s didn't wake: %v", name, err)
			}
		}
	}
}

// Net changes what a machine's network does. A sleeping machine and one
// without power have none.
func (f *Fleet) Net(machine string, mode NetMode) error {
	n, err := f.machine(machine)
	if err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.state != on {
		return fmt.Errorf("%s is %s", machine, n.state)
	}
	n.proxy.Set(mode)
	return nil
}

// Set changes a machine; the coordinator sees it at its next probe.
func (f *Fleet) Set(machine string, change func(*Machine)) error {
	n, err := f.machine(machine)
	if err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	m, err := readMachine(n.dir)
	if err != nil {
		return err
	}
	change(&m)
	m.Name = machine
	return writeMachine(n.dir, m)
}

// Wakes are the wakes the coordinator sent, oldest first.
func (f *Fleet) Wakes() []WakePacket { return f.sink.Wakes() }

// Log is what the coordinator ("") or a machine's worker said so far.
func (f *Fleet) Log(machine string) string {
	raw, _ := os.ReadFile(filepath.Join(computerDir(f.cfg.Dir, machine), "log"))
	return string(raw)
}

// Project makes a git repository with an image on a machine, whose jobs are
// container jobs, and returns its folder. sh count.sh "$(CountFile)" 10
// there is a job that counts its runs.
func (f *Fleet) Project(machine, name string) (string, error) {
	dir := filepath.Join(computerDir(f.cfg.Dir, machine), "home", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	for file, text := range map[string]string{"Dockerfile": "FROM alpine\n", "count.sh": countScript} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
			return "", err
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Sim", "-c", "user.email=sim@example.invalid", "commit", "-q", "-m", "First"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, environ(computerDir(f.cfg.Dir, machine))
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, out)
		}
	}
	return dir, nil
}

// CountFile is where the counting job called name counts.
func (f *Fleet) CountFile(name string) string { return filepath.Join(f.cfg.Dir, "count-"+name) }

// Counter is what the counting job called name did so far, over all its
// runs and on every machine.
func (f *Fleet) Counter(name string) (Counter, error) { return readCounter(f.CountFile(name)) }

// Close ends every process of the fleet. Its folder stays, for a look.
func (f *Fleet) Close() error {
	f.once.Do(func() {
		defer f.hold.Close()
		if f.guard == nil {
			return
		}
		f.closeErr = EndProcesses(f.cfg.Dir)
		f.guardPin.Close()
		f.closeErr = errors.Join(f.closeErr, f.guard.Wait())
		for _, n := range f.nodes {
			n.proxy.Close()
		}
		f.sink.Close()
	})
	return f.closeErr
}

// freePort is a loopback address nothing listens on now.
func freePort() (string, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer ln.Close()
	return ln.Addr().String(), nil
}

// Build builds cmd/takt and cmd/takt-sim with the taktsim tag into dir,
// from the module the working directory is in.
func Build(dir string) (takt, sim string, err error) {
	takt, sim = filepath.Join(dir, "takt"), filepath.Join(dir, "takt-sim")
	for out, pkg := range map[string]string{takt: "takt.now/takt/cmd/takt", sim: "takt.now/takt/internal/simfleet/cmd/takt-sim"} {
		if msg, err := exec.Command("go", "build", "-tags", "taktsim", "-o", out, pkg).CombinedOutput(); err != nil {
			return "", "", fmt.Errorf("building %s: %w\n%s", pkg, err, msg)
		}
	}
	return takt, sim, nil
}
