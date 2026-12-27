package coord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// fakeWorker is a machine that runs nothing: it takes starts, and its runs
// end when the test says so. It outlives its link and the coordinator, as
// a real machine's runs do, on every OS the tests run on.
type fakeWorker struct {
	mu       sync.Mutex
	running  map[string]bool // attempts it holds, "<job>#<attempt>"
	results  map[string]worker.ExecResult
	started  []string
	stopped  []string
	collects int
	silent   bool // out of reach over a link that still looks up
	old      bool // from before a worker says whether it took a start
	// onStart and onStarted run before and after a start is taken; an
	// error of onStart's is a start that never got there.
	onStart   func(ctx context.Context) error
	onStarted func(ctx context.Context)
	onStop    func(ctx context.Context) error                  // runs before a stop is taken; its error is one that never got there
	stopNames []string                                         // what a stop answers that it left alone
	collect   func(ctx context.Context, n int) ([]byte, error) // answers the nth artifact collection
}

func newFakeWorker() *fakeWorker {
	return &fakeWorker{running: map[string]bool{}, results: map[string]worker.ExecResult{}}
}

// end ends attempt key with res.
func (f *fakeWorker) end(key string, res worker.ExecResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results[key] = res
}

// reboot loses every run the machine holds, as a restart of it does.
func (f *fakeWorker) reboot() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = map[string]bool{}
}

// setSilent has no call get through, or its answer back, on a link that
// still looks up: a network that went away without a word.
func (f *fakeWorker) setSilent(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.silent = on
}

func (f *fakeWorker) stops() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.stopped...)
}

func (f *fakeWorker) starts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.started...)
}

func (f *fakeWorker) calls(name string) map[string]link.Command {
	calls := testWorkerCalls(name)
	calls["start"] = func(ctx context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
		var req worker.ExecRequest
		if err := json.NewDecoder(in).Decode(&req); err != nil {
			return nil, err
		}
		key := req.JobID + "#" + strconv.Itoa(req.Attempt)
		if f.onStart != nil {
			if err := f.onStart(ctx); err != nil {
				return nil, err
			}
		}
		f.mu.Lock()
		f.started = append(f.started, key)
		f.running[key] = true
		f.mu.Unlock()
		if f.onStarted != nil {
			f.onStarted(ctx)
		}
		return nil, nil
	}
	calls["attach"] = func(ctx context.Context, args []string, _ io.Reader, out io.Writer) (any, error) {
		key := args[0] + "#" + args[1]
		for {
			f.mu.Lock()
			res, ended := f.results[key]
			held := f.running[key]
			never := !f.old && !slices.Contains(f.started, key)
			silent := f.silent
			f.mu.Unlock()
			switch {
			case silent:
			case !held:
				return worker.ExecResult{ExitCode: 1, InfraError: worker.RunnerGone, NoRun: never}, nil
			case ended:
				return res, nil
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	calls["run-state"] = func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		key := args[0] + "#" + args[1]
		_, ended := f.results[key]
		switch {
		case f.old:
			return nil, errors.New("this worker doesn't run run-state")
		case f.running[key] && ended:
			return worker.RunEnded, nil
		case f.running[key]:
			return worker.RunGoing, nil
		case slices.Contains(f.started, key):
			return worker.RunLost, nil
		}
		return worker.RunNone, nil
	}
	calls["stop"] = func(ctx context.Context, args []string, _ io.Reader, out io.Writer) (any, error) {
		f.mu.Lock()
		onStop, names := f.onStop, f.stopNames
		f.mu.Unlock()
		if names != nil {
			_ = json.NewEncoder(out).Encode(names)
		}
		if onStop != nil {
			if err := onStop(ctx); err != nil {
				return nil, err
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.stopped = append(f.stopped, args[0])
		return nil, nil
	}
	calls["collect-artifacts"] = func(ctx context.Context, _ []string, _ io.Reader, out io.Writer) (any, error) {
		f.mu.Lock()
		f.collects++
		n, collect := f.collects, f.collect
		f.mu.Unlock()
		if collect == nil {
			return nil, nil
		}
		data, err := collect(ctx, n)
		if err != nil {
			return nil, err
		}
		_, err = io.Copy(out, bytes.NewReader(data))
		return nil, err
	}
	for name, call := range calls {
		calls[name] = func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
			f.mu.Lock()
			silent := f.silent
			f.mu.Unlock()
			if silent {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return call(ctx, args, in, out)
		}
	}
	return calls
}

// linuxProbe is idleProbe for an idle Linux machine, whatever runs the tests.
func linuxProbe(ctx context.Context, m model.Machine) (model.Machine, error) {
	m, err := idleProbe(ctx, m)
	m.OS, m.Arch, m.Features = "linux", "amd64", []string{"linux", "amd64"}
	return m, err
}

// fakeFleet is a coordinator on stateDir with f linked as name, its loops
// running. drop breaks f's link for good.
func fakeFleet(t *testing.T, stateDir, name string, f *fakeWorker) (c *Coordinator, drop context.CancelFunc) {
	t.Helper()
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sync.OnceFunc(func() {
		if !c.isStopping() {
			c.Close()
		}
	}))
	c.probeFn, c.limits = linuxProbe, newTestClock()
	drop = linkWorkerCalls(t, c, name, false, f.calls(name))
	c.StartLoops()
	return c, drop
}

// jobIn waits until job id is in state and returns it.
func jobIn(t *testing.T, c *Coordinator, id string, state model.JobState, within time.Duration) model.Job {
	t.Helper()
	var j model.Job
	for deadline := time.Now().Add(within); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if j, _, _ = c.store.GetJob(id); j.State == state {
			return j
		}
	}
	t.Fatalf("job %s is %s (%s), want %s", id, j.State, j.Reason, state)
	return j
}
