package coord

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// A job that passes only --gpu-mem uses the GPU too: its worker hears of
// it, so it doesn't take the job's memory for another's.
func TestAWorkerHearsOfAJobsGPUMemory(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.probeFn = func(ctx context.Context, m model.Machine) (model.Machine, error) {
		m, err := idleProbe(ctx, m)
		m.GPUs = []model.GPU{{Vendor: "nvidia", Model: "NVIDIA GeForce RTX 4070", MemMB: 12282}}
		return m, err
	}
	sent := make(chan worker.ExecRequest, 1)
	calls := testWorkerCalls("workstation")
	calls["start"] = func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
		var req worker.ExecRequest
		if err := json.NewDecoder(in).Decode(&req); err != nil {
			return nil, err
		}
		select {
		case sent <- req:
		default: // the job's next try
		}
		return nil, errors.New("this test runs no job")
	}
	linkWorkerCalls(t, c, "workstation", true, calls)
	c.StartLoops()

	if _, err := c.Submit(model.Job{Command: "true", Here: true, WorkDir: t.TempDir(), Detached: true,
		Needs: model.Needs{Cores: 1, MemMB: 128, GPUMemMB: 2000}}); err != nil {
		t.Fatal(err)
	}
	select {
	case req := <-sent:
		if req.GPUMemMB != 2000 {
			t.Fatalf("the worker was told %d MB of GPU memory, want 2000", req.GPUMemMB)
		}
	case <-time.After(time.Minute):
		t.Fatal("the job never reached the worker")
	}
}
