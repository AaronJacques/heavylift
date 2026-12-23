package coord

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// A run stores its job through updateRun, which reads it again under the
// lock: a job stored as the run knew it earlier undid a cancel. Whoever
// stores one another way holds c.mu since it read it.
func TestJobsAreStoredUnderTheLock(t *testing.T) {
	locks := map[string]bool{"Submit": true, "Detach": true, "requeue": true, "scheduleTick": true, "finishJobSharing": true,
		"relocateLogs": true} // as the coordinator starts, before anything runs
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	stores := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "SaveJob" {
					stores++
					if !locks[fn.Name.Name] && !strings.HasSuffix(fn.Name.Name, "Locked") {
						t.Errorf("%s: %s stores a job itself; use updateRun", name, fn.Name.Name)
					}
				}
				return true
			})
		}
	}
	if stores == 0 {
		t.Fatal("found nothing that stores a job")
	}
}

// A cancel that arrives while a run sends its job back to the queue stands,
// whichever way back it takes. The ways through handleInfraFailure leave no
// moment to cancel at: TestJobsAreStoredUnderTheLock covers those.
func TestACancelStandsWhileItsRunRetries(t *testing.T) {
	win := model.Machine{Name: "win-pc"}
	for name, retry := range map[string]func(c *Coordinator, j model.Job){
		"with more memory": func(c *Coordinator, j model.Job) {
			c.handleMemoryCapOOM(j, win, 1024, 1024, "killed: memory cap 1G reached", nil)
		},
		"after its link failed at the start": func(c *Coordinator, j model.Job) {
			c.requeueForLink(j, win, io.Discard, context.Canceled)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := submitCoordinator(t)
			for _, m := range []string{"win-pc", "server"} {
				if err := c.store.UpsertMachine(model.Machine{Name: m, OS: "linux", Arch: "amd64", Online: true, Cores: 8,
					MemTotalMB: 32 << 10, MemAvailMB: 32 << 10, Features: []string{"linux", "amd64"}}); err != nil {
					t.Fatal(err)
				}
			}
			j := shippedJob()
			j.ID, j.State, j.Machine, j.StartedAt = "20261201-190411-d0c5fd09", model.StateRunning, "win-pc", time.Now()
			j.LogPath = filepath.Join(c.logsDir, j.ID+".log")
			if err := c.store.SaveJob(j); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			over := make(chan struct{})
			go func() {
				defer close(over)
				retry(c, j)
			}()
			time.Sleep(300 * time.Millisecond) // it knows its job, and waits for the lock
			got, _, _ := c.store.GetJob(j.ID)
			err := c.cancelLocked(j.ID, "cancelled by user", "cancelled")
			c.mu.Unlock()
			if got.State != model.StateRunning || err != nil {
				t.Fatalf("the run stored its job without the lock: %s (%v)", got.State, err)
			}
			<-over
			if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateCancelled {
				t.Fatalf("the cancelled job is %s: %s", got.State, got.Reason)
			}
		})
	}
}

// A job cancelled between its placement and its start never starts.
func TestACancelledJobDoesNotStart(t *testing.T) {
	f := newFakeWorker()
	c, _ := fakeFleet(t, t.TempDir(), "win-pc", f)
	j := hereDeploy()
	j.ID, j.State, j.Machine, j.Starting, j.StartedAt = "20261201-190411-d0c5fd09", model.StateRunning, "win-pc", true, time.Now()
	j.LogPath = filepath.Join(c.logsDir, j.ID+".log")
	eff := sched.EffectiveNeeds(j, nil) // noted already: nothing else looks at the job before its start
	j.ReservedMemMB, j.ReservedCores, j.SizedFrom = eff.MemMB, eff.Cores, sched.SizeOrigin(j, nil)
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(j.ID, "cancelled by user"); err != nil {
		t.Fatal(err)
	}
	m, _, _ := c.store.GetMachine("win-pc")
	over := make(chan struct{})
	go func() {
		defer close(over)
		c.runJob(j, m)
	}()
	select {
	case <-over:
	case <-time.After(5 * time.Second):
		t.Error("its run goes on")
	}
	if s := f.starts(); len(s) != 0 {
		t.Fatalf("started %v", s)
	}
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateCancelled {
		t.Fatalf("got %+v", got)
	}
}

// The stop that a cancel sends can overtake the start it is meant for: the
// run is stopped again once its machine took it.
func TestACancelStopsAStartItOvertook(t *testing.T) {
	f := newFakeWorker()
	reached := make(chan struct{}, 1)
	f.onStart = func(context.Context) error {
		reached <- struct{}{}
		for deadline := time.Now().Add(10 * time.Second); len(f.stops()) == 0 && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		return nil // the start arrives only now
	}
	c, _ := fakeFleet(t, t.TempDir(), "win-pc", f)
	j, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	<-reached
	if err := c.Cancel(j.ID, "cancelled by user"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the run to be stopped after its start", 20*time.Second, func() bool {
		return len(f.starts()) == 1 && len(f.stops()) > 1
	})
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateCancelled {
		t.Fatalf("got %+v", got)
	}
}

// A run that ends late says nothing about the attempt after it.
func TestAnEarlierAttemptDoesNotEndALaterOne(t *testing.T) {
	c := submitCoordinator(t)
	first := shippedJob()
	first.ID, first.State, first.Machine = "20261201-190411-d0c5fd09", model.StateRunning, "win-pc"
	first.LogPath = filepath.Join(c.logsDir, first.ID+".log")
	now := first
	now.Requeues = 1
	if err := c.store.SaveJob(now); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(attachOffsetPath(now.LogPath), []byte("7"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.finishJob(first, model.StateDone, 0, 0, 0, 0, "", "", model.Machine{Name: "win-pc"})
	if got, _, _ := c.store.GetJob(first.ID); got.State != model.StateRunning {
		t.Fatalf("got %+v", got)
	}
	if n := readAttachOffset(now.LogPath); n != 7 {
		t.Fatalf("the later attempt's log goes on from %d", n)
	}
}
