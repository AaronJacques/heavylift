package coord

import (
	"context"
	"errors"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

func shippedJob() model.Job {
	return model.Job{Command: "true", Detached: true, Needs: model.Needs{Cores: 1, MemMB: 128}}
}

// closeDuringStart submits j to a coordinator on a new state directory,
// closes it once the start call is at the worker, and returns the
// directory and the job.
func closeDuringStart(t *testing.T, f *fakeWorker, reached <-chan struct{}, j model.Job) (string, model.Job) {
	t.Helper()
	stateDir := t.TempDir()
	c, drop := fakeFleet(t, stateDir, "win-pc", f)
	j, err := c.Submit(j)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(20 * time.Second):
		t.Fatal("the job never got to its start")
	}
	c.Close()
	drop()
	return stateDir, j
}

// A coordinator that stops between giving a job its machine and starting it
// there leaves a run that never was. The next one puts the job back in the
// queue, and it runs, with no failure counted.
func TestARestartBeforeTheStartRequeuesTheJob(t *testing.T) {
	here := shippedJob()
	here.Here, here.WorkDir, here.Submitter = true, "/srv/app", "win-pc"
	for name, j := range map[string]model.Job{"shipped": shippedJob(), "here": here} {
		t.Run(name, func(t *testing.T) {
			f := newFakeWorker()
			reached := make(chan struct{}, 1)
			f.onStart = func(ctx context.Context) error {
				reached <- struct{}{}
				<-ctx.Done()
				return errors.New("never taken")
			}
			stateDir, j := closeDuringStart(t, f, reached, j)

			f.onStart = nil
			f.end(j.ID+"#1", worker.ExecResult{})
			c, _ := fakeFleet(t, stateDir, "win-pc", f)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			done, err := c.Wait(ctx, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			if done.State != model.StateDone || done.Retries != 0 || done.Requeues != 1 || done.Starting || len(done.TriedMachines) != 0 {
				t.Fatalf("got %+v", done)
			}
			if s := f.starts(); len(s) != 1 {
				t.Fatalf("started %v, want once", s)
			}
		})
	}
}

// One that stops just after the worker took the start, before it noted so,
// finds the run there and attaches to it: nothing starts twice.
func TestARestartAfterTheStartReattaches(t *testing.T) {
	f := newFakeWorker()
	reached := make(chan struct{}, 1)
	f.onStarted = func(ctx context.Context) {
		reached <- struct{}{}
		<-ctx.Done()
	}
	stateDir, j := closeDuringStart(t, f, reached, shippedJob())

	f.onStarted = nil
	c, _ := fakeFleet(t, stateDir, "win-pc", f)
	time.Sleep(200 * time.Millisecond)
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning {
		t.Fatalf("got %+v", got)
	}
	f.end(j.ID+"#0", worker.ExecResult{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done, err := c.Wait(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.State != model.StateDone || done.Requeues != 0 || done.Retries != 0 || done.Starting {
		t.Fatalf("got %+v", done)
	}
	if s := f.starts(); len(s) != 1 {
		t.Fatalf("started %v, want once", s)
	}
}

// Once its start is answered, a job isn't one that may never have started.
func TestAStartedJobIsNotStarting(t *testing.T) {
	f := newFakeWorker()
	c, _ := fakeFleet(t, t.TempDir(), "win-pc", f)
	asked := shippedJob()
	asked.Starting = true // the coordinator's own word, never the request's
	j, err := c.Submit(asked)
	if err != nil || j.Starting {
		t.Fatalf("%+v %v", j, err)
	}
	waitFor(t, "the start to be noted", 20*time.Second, func() bool {
		got, _, _ := c.store.GetJob(j.ID)
		return got.State == model.StateRunning && !got.Starting && len(f.starts()) == 1
	})
}
