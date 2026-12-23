package coord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// workingCalls are f's calls with runs that work for a moment and end by
// themselves with res. A start takes a while to be taken and to be
// answered, so that an interruption can fall before, between and after.
func workingCalls(f *fakeWorker, seed uint64, res worker.ExecResult) map[string]link.Command {
	calls := f.calls("win-pc")
	start := calls["start"]
	calls["start"] = func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
		body, err := io.ReadAll(in)
		if err != nil {
			return nil, err
		}
		var req worker.ExecRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
		r := rand.New(rand.NewPCG(seed, uint64(req.Attempt)))
		pause := func() {
			select {
			case <-ctx.Done():
				panic(http.ErrAbortHandler) // the link broke: no answer gets back, not even an error
			case <-time.After(time.Duration(r.IntN(150)) * time.Millisecond):
			}
		}
		pause() // a link that breaks here is a start that never arrived
		if _, err := start(ctx, args, bytes.NewReader(body), out); err != nil {
			return nil, err
		}
		key := fmt.Sprintf("%s#%d", req.JobID, req.Attempt)
		time.AfterFunc(time.Duration(200+r.IntN(600))*time.Millisecond, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.running[key] { // else its machine restarted, or it was stopped
				f.results[key] = res
			}
		})
		pause()
		return nil, nil
	}
	calls["stop"] = func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
		f.loseRuns(args[0] + "#")
		return nil, nil
	}
	return calls
}

// loseRuns ends the runs whose attempt starts with prefix and that have no
// result yet. A result is on disk: a restart of the machine leaves it.
func (f *fakeWorker) loseRuns(prefix string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for key := range f.running {
		if _, ended := f.results[key]; !ended && strings.HasPrefix(key, prefix) {
			delete(f.running, key)
		}
	}
}

// Whatever interrupts them, and whenever, jobs end, with the result their
// command had, and no job's work is done twice. Each case takes a --here
// job and another one through a few restarts of the coordinator, dropped
// links and restarts of the machine, at times its seed gives.
func TestJobsSurviveInterruptionsAtAnyMoment(t *testing.T) {
	for seed := uint64(1); seed <= 24; seed++ {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 1<<32))
			res, want := worker.ExecResult{PeakMemMB: 300}, model.StateDone
			if r.IntN(2) == 1 {
				res, want = worker.ExecResult{ExitCode: 3, PeakMemMB: 300}, model.StateFailed
			}
			f := newFakeWorker()
			calls := workingCalls(f, seed, res)
			stateDir := t.TempDir()
			fleet := func() (*Coordinator, context.CancelFunc) {
				c := aloneCoordinator(t, stateDir)
				return c, linkWorkerCalls(t, c, "win-pc", false, calls)
			}
			c, drop := fleet()
			var ids []string
			for _, asked := range []model.Job{hereDeploy(), shippedJob()} {
				j, err := c.Submit(asked)
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, j.ID)
			}
			var happened []string
			for range 2 + r.IntN(3) {
				pause := time.Duration(r.IntN(400)) * time.Millisecond
				time.Sleep(pause)
				what := []string{"coordinator restarts", "link drops", "machine restarts"}[r.IntN(3)]
				happened = append(happened, fmt.Sprintf("%s after %s", what, pause))
				if what == "coordinator restarts" {
					c.Close()
					drop()
					c, drop = fleet()
					continue
				}
				drop()
				waitFor(t, "the link to go", 20*time.Second, func() bool { return !c.hub.Connected("win-pc") })
				if what == "machine restarts" {
					f.loseRuns("") // after the link: a worker takes 2 s to call a run lost
				}
				drop = linkWorkerCalls(t, c, "win-pc", false, calls)
			}
			for i, id := range ids {
				var got model.Job
				waitFor(t, fmt.Sprintf("job %s to end (%s)", id, strings.Join(happened, ", ")), 40*time.Second, func() bool {
					got, _, _ = c.store.GetJob(id)
					return got.State.Terminal()
				})
				starts, ended := 0, 0
				for _, key := range f.starts() {
					if strings.HasPrefix(key, id+"#") {
						starts++
					}
				}
				f.mu.Lock()
				for key := range f.results {
					if strings.HasPrefix(key, id+"#") {
						ended++
					}
				}
				f.mu.Unlock()
				here := i == 0
				switch {
				case ended == 1 && got.State == want && got.ExitCode == res.ExitCode && (!here || starts == 1):
				case ended == 0 && here && starts == 1 && got.State == model.StateLost: // its machine restarted: never run again
				default:
					t.Errorf("%s: here %v, started %d times, worked to its end %d times, is %s (%s), want %s", strings.Join(happened, ", "), here, starts, ended, got.State, got.Reason, want)
				}
			}
		})
	}
}
