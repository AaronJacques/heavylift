//go:build !windows

package simfleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/secrets"
	"takt.now/takt/internal/worker"
)

// machineFile is what a machine is now, in its folder: the fleet writes it
// and the worker reads it each time the coordinator asks.
const machineFile = "machine.json"

func readMachine(dir string) (m Machine, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, machineFile))
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(raw, &m)
}

func writeMachine(dir string, m Machine) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := writeDisk(dir, m.Probe.WorkDisk); err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, machineFile), raw)
}

// diskFile is the disk takt sees on a computer (paths.DiskSpace, built with
// the taktsim tag). Without a disk it can't tell how full that is.
const diskFile = "disk"

func writeDisk(dir string, d *model.VMDisk) error {
	if d == nil {
		d = &model.VMDisk{}
	}
	return writeFile(filepath.Join(dir, diskFile), fmt.Appendf(nil, "%d %d\n", d.FreeBytes, d.SizeBytes))
}

// linkConfig is where the takt of a machine with this home keeps how it
// reaches the coordinator.
func linkConfig(home string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "takt", "worker.json")
	}
	return filepath.Join(home, ".config", "takt", "worker.json")
}

func writeLinkConfig(home string, cfg link.WorkerConfig) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	path := linkConfig(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeFile(path, raw) // 0600: it holds the machine's token
}

// ServeWorker is the simulated worker of the machine in dir, until ctx ends
// or the coordinator removes it. asleep is called when the coordinator puts
// the machine to sleep.
func ServeWorker(ctx context.Context, dir string, asleep func()) error {
	// The calls it leaves alone write below the home: never the real one.
	home, _ := os.UserHomeDir()
	if home != filepath.Join(dir, "home") {
		return fmt.Errorf("the home %s isn't the simulated machine's", home)
	}
	m, err := readMachine(dir)
	if err != nil {
		return err
	}
	cfg, joined, err := worker.JoinedConfig()
	if err != nil || !joined {
		return fmt.Errorf("%s hasn't joined the fleet: %v", m.Name, err)
	}
	cfg.OnCredential = func(token string) error {
		cfg.Token = token
		return writeLinkConfig(home, cfg)
	}
	go forgetEndedSessions(ctx, dir)
	hello := link.Hello{Machine: m.Name, Version: m.now().Version, OS: m.Probe.OS, Arch: m.Probe.Arch}
	for {
		err := link.Serve(ctx, cfg, hello, link.Handler(simCalls(dir, m, asleep)), logf)
		if !errors.Is(err, link.ErrStuck) {
			return err
		}
		logf("%v", err) // a real one's service starts it again
	}
}

func logf(format string, args ...any) {
	fmt.Printf(time.Now().Format("15:04:05.000 ")+format+"\n", args...)
}

// simCalls are a real worker's calls, but for the ones that measure or
// change this computer. A call takt gains later runs as it is: one that
// changes the machine it runs on belongs in here.
func simCalls(dir string, m Machine, asleep func()) map[string]link.Command {
	calls := worker.Calls(m.Name)
	calls["probe"] = func(context.Context, []string, io.Reader, io.Writer) (any, error) {
		m, err := readMachine(dir)
		if err != nil {
			return nil, err
		}
		time.Sleep(m.AnswersAfter)
		p := m.now()
		p.Data = simData(p.OS)
		p.PubKey, err = secrets.EnsureWorkerKey("")
		return p, err
	}
	// The worker's own start can turn this computer's display on.
	calls["start"] = func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
		var req worker.ExecRequest
		if err := json.NewDecoder(in).Decode(&req); err != nil {
			return nil, fmt.Errorf("the request: %w", err)
		}
		logf("start %s r%d container=%v features=%v", req.JobID, req.Attempt, req.Container != nil, req.Features)
		if err := worker.StartDetached(onThisHost(req)); err != nil {
			return nil, err
		}
		// The job runs, whatever comes of this: never an error to its start.
		if err := noteRunner(dir, filepath.Join(worker.JobRuntimeDir(req.JobID, req.Attempt), "pid")); err != nil {
			logf("what %s leaves behind may outlive this machine: %v", req.JobID, err)
		}
		return nil, nil
	}
	calls["sleep"] = func(context.Context, []string, io.Reader, io.Writer) (any, error) {
		logf("sleep")
		time.AfterFunc(sleepSoon, asleep)
		return nil, nil
	}
	answer := func(name string, result any, err error) {
		calls[name] = func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
			logf("%s %s", name, strings.Join(args, " "))
			return result, err
		}
	}
	answer("send-wake", nil, nil)
	answer("stay-awake", nil, nil)
	answer("windows-image-retry", nil, nil)
	answer("capabilities", []string{}, nil)
	answer("interactive", []string{}, nil)
	answer("windows-vm", nil, errors.New("not simulated: Windows VMs"))
	answer("fetch-canary", nil, errors.New("not simulated: a canary build"))
	// It keeps its data folders once, whichever side a job looks for them on.
	for _, name := range []string{"data-missing", "data-put", "data-commit", "data-verify"} {
		call := calls[name]
		calls[name] = func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
			if len(args) > 0 && args[0] == model.DataInVM {
				args = append([]string{model.DataOnHost}, args[1:]...)
			}
			return call(ctx, args, in, out)
		}
	}
	for _, name := range m.Lacks {
		delete(calls, name)
	}
	return calls
}

// simData are the data folders the machine has: a Windows one says so of
// itself and of its WSL distro.
func simData(goos string) []model.DataHolding {
	data := worker.DataHoldings()
	if goos == "windows" {
		for _, h := range data {
			h.Side = model.DataInVM
			data = append(data, h)
		}
	}
	return data
}

// sleepSoon lets the answer to "sleep" reach the coordinator first.
const sleepSoon = 500 * time.Millisecond

// onThisHost is req as a job of this computer: without its container, and
// asking for nothing only the simulated machine has.
func onThisHost(req worker.ExecRequest) worker.ExecRequest {
	shipped := req.SnapshotRef != ""
	req.Container, req.Features = nil, nil
	req.NativeMac = shipped && runtime.GOOS == "darwin"
	if shipped && runtime.GOOS == "linux" {
		req.Features = []string{"linux-native"}
	}
	return req
}
