package coord

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// The only PC's network drops as a Windows VM job is getting there: as the
// PC starts its VM, as the VM gets its checkout, or as it takes the start.
// The job isn't lost. It goes back to the queue, or, when the VM may have
// taken it, the VM is asked. A VM that breaks its link each time is given up.
func TestAWindowsVMJobOutlivesABrokenLink(t *testing.T) {
	setFor(t, &WorkerRestartWait, 100*time.Millisecond)
	setFor(t, &LinkReattachWait, 300*time.Millisecond)
	setFor(t, &waitVMLinkedTick, 5*time.Millisecond)
	for _, tc := range []struct {
		name       string
		breaks     string // the call the link breaks in
		lostBefore int
		want       model.JobState
		says       string
	}{
		{"as the PC starts the VM", "windows-vm", 0, model.StateQueued, "win-pc to reconnect"},
		{"as the PC starts the VM once too often", "windows-vm", RunnerLostRequeues, model.StateLost, "link to the Windows VM"},
		{"as the VM gets its checkout", "mirror-haves", 0, model.StateQueued, "back to the queue"},
		{"as the VM gets it once too often", "mirror-haves", RunnerLostRequeues, model.StateLost, "link to the Windows VM"},
		{"as the VM takes the start", "start", 0, model.StateDone, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(Config{StateDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c.Close)
			if err := os.MkdirAll(BinDir(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(BinDir(), worker.WindowsBinary), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			var stops vmStops
			c.stopWinVMFn = stops.stop
			port := serveLink(t, c)

			// serve links calls as a machine. In the call named tc.breaks its
			// link breaks, once, and is back at once.
			serve := func(name, token string, calls map[string]link.Command) {
				outer, end := context.WithCancel(context.Background())
				t.Cleanup(end)
				ctx, drop := context.WithCancel(outer)
				t.Cleanup(drop)
				gone := make(chan struct{})
				if call, ok := calls[tc.breaks]; ok {
					calls[tc.breaks] = func(cctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
						if ctx.Err() == nil {
							if tc.breaks == "start" {
								_, _ = call(cctx, args, in, out) // it takes the job; its answer is lost
							}
							drop()
							<-gone
							return nil, errors.New("this answer never reaches the coordinator")
						}
						return call(cctx, args, in, out)
					}
				}
				cfg := link.WorkerConfig{URL: "https://127.0.0.1:" + port, Token: token, Pin: c.linkPin, Name: name}
				hello := link.Hello{Machine: name, Version: model.BuildVersion, OS: "windows", Arch: "amd64"}
				go func() {
					_ = link.Serve(ctx, cfg, hello, link.Handler(calls), func(string, ...any) {})
					close(gone)
					_ = link.Serve(outer, cfg, hello, link.Handler(calls), func(string, ...any) {})
				}()
			}
			f := newFakeWorker()
			host := f.calls("win-pc")
			host["windows-vm"] = func(_ context.Context, args []string, in io.Reader, _ io.Writer) (any, error) {
				var spec worker.WinVMStart
				if err := json.NewDecoder(in).Decode(&spec); err != nil {
					return nil, err
				}
				vm := f.calls(spec.Machine)
				serve(spec.Machine, spec.Token, vm)
				return worker.WinVMStarted{}, nil
			}
			token, err := c.tokens.mintToken(joinToken{For: "win-pc"})
			if err != nil {
				t.Fatal(err)
			}
			serve("win-pc", token, host)
			waitFor(t, "win-pc to link", 20*time.Second, func() bool { return c.hub.Connected("win-pc") })

			j := winJob("20261201-010502-fc078545", 0, "win-pc")
			j.Starting, j.RunnerLost, j.LogPath = true, tc.lostBefore, filepath.Join(t.TempDir(), "job.log")
			if tc.breaks != "mirror-haves" {
				j.SnapshotRef, j.RepoID = "", ""
			}
			if err := c.store.SaveJob(j); err != nil {
				t.Fatal(err)
			}
			f.end(j.ID+"#0", worker.ExecResult{})
			logFile, err := os.Create(j.LogPath)
			if err != nil {
				t.Fatal(err)
			}
			defer logFile.Close()
			m, _, _ := c.store.GetMachine("win-pc")
			if !c.runWindowsVMJob(context.Background(), j, m, worker.ExecRequest{JobID: j.ID}, 0, logFile) {
				t.Fatal("it never got to a VM")
			}
			got, _, _ := c.store.GetJob(j.ID)
			if got.State != tc.want || got.Retries != 0 || !strings.Contains(got.Reason, tc.says) {
				t.Errorf("%s (%s), want %s", got.State, got.Reason, tc.want)
			}
			if tc.want == model.StateQueued && (got.Attempt() != 1 || got.RunnerLost != 1) {
				t.Errorf("attempt %d, counted %d times", got.Attempt(), got.RunnerLost)
			}
			if len(f.starts()) > 1 || len(stops.list()) != 1 {
				t.Errorf("started %v, VMs ended %v", f.starts(), stops.list())
			}
		})
	}
}
