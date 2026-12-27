package coord

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// A cancelled job's log says it is being stopped, and that its processes
// get TERM before they are killed, so whoever reads it knows its cleanup
// had its chance.
func TestCancelSaysTheJobGetsTERMFirst(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.store.UpsertMachine(model.Machine{Name: "box", OS: "linux", Online: true, Cores: 4, MemTotalMB: 8192}); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "job.log")
	j := model.Job{ID: "cancel-me", Kind: "push", State: model.StateRunning, Machine: "box", LogPath: logPath, StartedAt: time.Now()}
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(j.ID, "cancelled by user"); err != nil {
		t.Fatal(err)
	}
	log, _ := os.ReadFile(logPath)
	if !strings.Contains(string(log), "takt: stopping it (cancelled by user): its processes get TERM now, and whatever is left is killed 10 seconds later") {
		t.Fatalf("log %q", log)
	}
}

// What a machine couldn't stop of a cancelled job stands in the job's log.
func TestWhatOutlivedACancelIsInTheLog(t *testing.T) {
	f := newFakeWorker()
	f.onStop = func(context.Context) error { return errors.New("still running: postgres (process 812)") }
	c, _ := fakeFleet(t, t.TempDir(), "win-pc", f)
	j, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	jobIn(t, c, j.ID, model.StateRunning, 20*time.Second)
	waitFor(t, "the job to start", 20*time.Second, func() bool { return len(f.starts()) == 1 })
	if err := c.Cancel(j.ID, "cancelled by user"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the log to say it", 20*time.Second, func() bool {
		log, _ := os.ReadFile(j.LogPath)
		return strings.Contains(string(log), "takt: not all of this job is stopped on win-pc: still running: postgres (process 812)\n")
	})
}

// What a machine can't tell to be the job's is on a line of its own, which
// calls nothing a failure, be the rest of the job stopped or not.
func TestWhatMayNotBeTheJobsIsNamedApart(t *testing.T) {
	const apart = "takt: left running on laptop, as Takt can't tell whether this job started them: " +
		"perl (process 7), node (process 9), node (process 10) and 2 more\n"
	for _, tc := range []struct {
		name  string
		err   error
		fails string
	}{
		{"all else stopped", nil, ""},
		{"some of it still runs", errors.New("still running: postgres (process 812)"), "takt: not all of this job is stopped on laptop: still running: postgres (process 812)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeWorker()
			f.stopNames = []string{"perl (process 7)", "node (process 9)", "node (process 10)", "node (process 11)", "node (process 12)"}
			f.onStop = func(context.Context) error { return tc.err }
			c, _ := fakeFleet(t, t.TempDir(), "laptop", f)
			j, err := c.Submit(shippedJob())
			if err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the job to start", 20*time.Second, func() bool { return len(f.starts()) == 1 })
			if err := c.Cancel(j.ID, "cancelled by user"); err != nil {
				t.Fatal(err)
			}
			var log string
			waitFor(t, "the log to say it", 20*time.Second, func() bool {
				raw, _ := os.ReadFile(j.LogPath)
				log = string(raw)
				return strings.Contains(log, apart)
			})
			if !strings.Contains(log, tc.fails) || strings.Contains(log, "not all of this job is stopped") != (tc.err != nil) {
				t.Errorf("log %q", log)
			}
			if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateCancelled {
				t.Errorf("the job is %s", got.State)
			}
		})
	}
}
