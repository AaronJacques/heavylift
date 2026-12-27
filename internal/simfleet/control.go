//go:build !windows

package simfleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// What script/simfleet runs. "up" leaves a process behind that runs the
// fleet, and the other commands reach it on a socket in the fleet's folder,
// which only its owner can open.

// Usage is what script/simfleet can do.
const Usage = `script/simfleet runs a simulated fleet: a coordinator, a Windows PC (win-pc)
and a Mac laptop (laptop), each with its own home, all on this computer.

  up [--fallback]           start it; with --fallback the laptop takes container
                            jobs, too, as the PC's fallback machine
  status                    takt status, as the coordinator has it
  takt MACHINE ARGS...      run takt on a machine ("" is the coordinator's)
  sleep | wake MACHINE      put it to sleep; wake it by hand, as its power button does
  cut | hole MACHINE        reset its connections; let them hang
  restore MACHINE           give it its network back
  poweroff | boot MACHINE   pull its plug, start it again ("" is the coordinator's)
  set MACHINE NAME=VALUE... change it: cpu, gpu (percent), mem, vram (MB used),
                            temp (GPU, in °C), disk (GB free; Takt starts no job
                            with under 5% free), wakes=on|off
  wakes                     the wake packets the coordinator sent
  log MACHINE               what its worker, or the coordinator, said
  down                      end it, and remove its folder

SIMFLEET_DIR is its folder (default: takt-simfleet in the temporary folder).
`

func defaultDir() string {
	if dir := os.Getenv("SIMFLEET_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(os.TempDir(), "takt-simfleet")
}

func controlSocket(dir string) string { return filepath.Join(dir, "ctl.sock") }

// reply is the answer to a command: what to print, or what went wrong.
type reply struct {
	Out string `json:"out,omitempty"`
	Err string `json:"err,omitempty"`
	PID int    `json:"pid,omitempty"` // of the process that runs the fleet
}

// Command runs a script/simfleet command.
func Command(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(out, Usage)
		return nil
	}
	dir, err := filepath.Abs(defaultDir())
	if err != nil {
		return err
	}
	switch cmd := args[0]; cmd {
	case "up", "run": // run is what up leaves behind
		if len(args) > 2 || len(args) == 2 && args[1] != "--fallback" {
			return fmt.Errorf("%s takes --fallback, not %q", cmd, strings.Join(args[1:], " "))
		}
		if cmd == "up" {
			return up(dir, args[1:], out)
		}
		return serveFleet(ctx, dir, len(args) == 2, out)
	case "down":
		return down(dir, out)
	case "status":
		return execTakt(dir, "", []string{"status"})
	case "takt":
		if len(args) < 2 {
			return errors.New("name the machine to run takt on")
		}
		return execTakt(dir, args[1], args[2:])
	default:
		r, err := ask(dir, args)
		if err == nil && r.Err != "" {
			err = errors.New(r.Err)
		}
		fmt.Fprint(out, r.Out)
		return err
	}
}

func up(dir string, flags []string, out io.Writer) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, append([]string{"run"}, flags...)...)
	cmd.Env = append(os.Environ(), "SIMFLEET_DIR="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // it outlives this terminal
	answer, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var r reply
	if err := json.NewDecoder(answer).Decode(&r); err != nil {
		return fmt.Errorf("the fleet ended before it was up: %w", errors.Join(err, cmd.Wait()))
	}
	if r.Err != "" {
		_ = cmd.Wait()
		return errors.New(r.Err)
	}
	fmt.Fprint(out, r.Out)
	return nil
}

// serveFleet runs a fleet until "down" or a signal. It says once on out how
// the start went, and nothing after.
func serveFleet(ctx context.Context, dir string, fallback bool, out io.Writer) error {
	say := func(r reply) error {
		err := json.NewEncoder(out).Encode(r)
		if c, ok := out.(io.Closer); ok {
			c.Close()
		}
		return err
	}
	f, ln, err := startServing(ctx, dir, fallback)
	if err != nil {
		return errors.Join(say(reply{Err: err.Error()}), err)
	}
	defer f.Close()
	if err := say(reply{Out: f.greeting()}); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return nil // a signal
		}
		var args []string
		if json.NewDecoder(conn).Decode(&args) != nil {
			conn.Close()
			continue
		}
		if len(args) > 0 && args[0] == "down" {
			_ = json.NewEncoder(conn).Encode(answerOf("", f.Close()))
			conn.Close()
			return nil
		}
		go func() {
			defer conn.Close()
			_ = json.NewEncoder(conn).Encode(answerOf(f.do(args)))
		}()
	}
}

func startServing(ctx context.Context, dir string, fallback bool) (*Fleet, net.Listener, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	web, err := freePort()
	if err != nil {
		return nil, nil, err
	}
	laptop := Laptop()
	if fallback {
		laptop = ContainerLaptop()
	}
	f, err := Run(ctx, Config{Dir: dir, Takt: filepath.Join(filepath.Dir(self), "takt"), Sim: self, Web: web}, WinPC(), laptop)
	if err == nil && fallback {
		if err = f.standIn("laptop"); err != nil {
			err = errors.Join(err, f.Close())
		}
	}
	if err != nil {
		return nil, nil, err
	}
	ln, err := net.Listen("unix", controlSocket(f.cfg.Dir))
	if err != nil {
		return nil, nil, errors.Join(err, f.Close())
	}
	return f, ln, nil
}

// standIn makes machine a fallback machine. Nobody is at it: it would throttle
// its jobs.
func (f *Fleet) standIn(machine string) error {
	for _, set := range [][]string{{"--fallback", "on"}, {"--interactive", "off"}} {
		if out, err := f.takt("", append([]string{"machine", "set", machine}, set...)...); err != nil {
			return fmt.Errorf("takt machine set %s: %w %s", machine, err, out)
		}
	}
	return nil
}

func answerOf(out string, err error) reply {
	r := reply{Out: out, PID: os.Getpid()}
	if err != nil {
		r.Err = err.Error()
	}
	return r
}

func (f *Fleet) greeting() string {
	return fmt.Sprintf(`The fleet is up: %s are ready.

  Dashboard  http://%s
  Folder     %s

Try, from a project with a Dockerfile:

  script/simfleet takt laptop run -- echo hello
  script/simfleet sleep win-pc
  script/simfleet status

script/simfleet help lists the rest, script/simfleet down ends it.
`, strings.Join(f.order, " and "), f.cfg.Web, f.cfg.Dir)
}

// do runs a command on the running fleet.
func (f *Fleet) do(args []string) (string, error) {
	if len(args) == 1 && args[0] == "wakes" {
		var b strings.Builder
		for _, w := range f.Wakes() {
			fmt.Fprintf(&b, "%s %s\n", w.At.Format("15:04:05"), w.MAC)
		}
		return b.String(), nil
	}
	if len(args) < 2 {
		return "", fmt.Errorf("script/simfleet help says how %q works", strings.Join(args, " "))
	}
	cmd, machine, rest := args[0], args[1], args[2:]
	if cmd == "set" {
		change, err := parseChanges(rest)
		if err != nil {
			return "", err
		}
		return "", f.Set(machine, change)
	}
	if len(rest) > 0 {
		return "", fmt.Errorf("%s takes one machine, not %q too", cmd, strings.Join(rest, " "))
	}
	switch cmd {
	case "sleep":
		return "", f.Sleep(machine)
	case "wake":
		return "", f.Wake(machine)
	case "cut":
		return "", f.Net(machine, Cut)
	case "hole":
		return "", f.Net(machine, Hole)
	case "restore":
		return "", f.Net(machine, Up)
	case "poweroff":
		return "", f.PowerOff(machine)
	case "boot":
		return "", f.Boot(machine)
	case "log":
		if _, err := f.node(machine); err != nil {
			return "", err
		}
		return f.Log(machine), nil
	}
	return "", fmt.Errorf("there's no command %q; script/simfleet help lists them", cmd)
}

// parseChanges reads set's NAME=VALUE arguments.
func parseChanges(args []string) (func(*Machine), error) {
	if len(args) == 0 {
		return nil, errors.New("say what to change, as in gpu=95")
	}
	var changes []func(*Machine)
	for _, a := range args {
		name, value, _ := strings.Cut(a, "=")
		if name == "wakes" && (value == "on" || value == "off") {
			changes = append(changes, func(m *Machine) { m.IgnoresWake = value == "off" })
			continue
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%s: want a name and a number, as in gpu=95", a)
		}
		// gpu is a change to the first card, if the machine has one.
		gpu := func(set func(*Machine)) func(*Machine) {
			return func(m *Machine) {
				if len(m.Probe.GPUs) > 0 {
					set(m)
				}
			}
		}
		var change func(*Machine)
		switch name {
		case "cpu":
			change = func(m *Machine) { m.Probe.CPUUsePct = float64(n) }
		case "mem":
			change = func(m *Machine) { m.Probe.MemAvailMB = max(0, m.Probe.MemTotalMB-n) }
		case "gpu":
			change = gpu(func(m *Machine) { m.Probe.GPUs[0].UtilPct, m.Probe.GPUs[0].UtilKnown = n, true })
		case "vram":
			change = gpu(func(m *Machine) { m.Probe.GPUs[0].MemUsedMB = n })
		case "temp":
			change = gpu(func(m *Machine) { m.Probe.GPUs[0].TempC = n })
		case "disk":
			change = func(m *Machine) {
				m.Probe.FreeDiskGB = n
				if m.Probe.WorkDisk != nil {
					m.Probe.WorkDisk.FreeBytes = uint64(n) << 30
				}
			}
		default:
			return nil, fmt.Errorf("there's no %q to set: cpu, mem, gpu, vram, temp, disk or wakes", name)
		}
		changes = append(changes, change)
	}
	return func(m *Machine) {
		for _, c := range changes {
			c(m)
		}
	}, nil
}

var errNotUp = errors.New("no simulated fleet runs here: start one with script/simfleet up")

// ask sends a command to the process that runs the fleet in dir.
func ask(dir string, args []string) (r reply, err error) {
	conn, err := net.Dial("unix", controlSocket(dir))
	if err != nil {
		return r, errNotUp
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(args); err != nil {
		return r, err
	}
	if err := json.NewDecoder(conn).Decode(&r); err != nil {
		return r, fmt.Errorf("the fleet ended before it answered: %w", err)
	}
	return r, nil
}

// letGo is how long down waits for the process that runs the fleet.
var letGo = 10 * time.Second

// down ends the fleet in dir, one whose own process is gone too, and removes
// its folder.
func down(dir string, out io.Writer) error {
	dir, err := filepath.EvalSymlinks(dir)
	if err == nil {
		_, err = os.Stat(filepath.Join(dir, marker))
	}
	if err != nil {
		return errNotUp
	}
	if r, err := ask(dir, []string{"down"}); err == nil {
		for end := time.Now().Add(letGo); alive(r.PID) && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
		if r.Err != "" {
			fmt.Fprintln(out, r.Err)
		}
	}
	if err := EndProcesses(dir); err != nil {
		return err
	}
	// Its own process and its guard may take a moment longer.
	for end := time.Now().Add(letGo); ; time.Sleep(20 * time.Millisecond) {
		if err = removeFleet(dir); !errors.Is(err, errHeld) || time.Now().After(end) {
			break
		}
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "The fleet is gone.")
	return nil
}

// execTakt becomes takt on a machine of the fleet in dir, in the folder and
// terminal it was called from.
func execTakt(dir, machine string, args []string) error {
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return errNotUp
	}
	if machine != "" && !machineName.MatchString(machine) {
		return fmt.Errorf("no machine named %q in this fleet", machine)
	}
	home := computerDir(dir, machine)
	takt := filepath.Join(home, "bin", "takt")
	if _, err := os.Stat(takt); err != nil {
		return fmt.Errorf("no machine named %q in a fleet in %s", machine, dir)
	}
	env := environ(home)
	for _, k := range []string{"TERM", "COLORTERM", "NO_COLOR", "LANG", "LC_ALL", "LC_CTYPE"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return syscall.Exec(takt, append([]string{takt}, args...), env)
}
