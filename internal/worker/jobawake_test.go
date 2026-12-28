//go:build !windows

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Windows' idle time goes on under a power request, so a PC untouched for
// longer than its sleep time slept in the second a job ended. Work that ends
// starts the time over before the request goes. A lid that sleeps the machine
// always wins, and starts nothing over.
func TestWindowsIdleTimeStartsOverWhenWorkEnds(t *testing.T) {
	const hold, clear, over = esContinuous | esSystemRequired, esContinuous, esSystemRequired
	held := false
	for _, step := range []struct {
		what    string
		holders int
		lid     bool
		tell    []uintptr
		held    bool
	}{
		{"nothing to do", 0, false, nil, false},
		{"a job starts", 1, false, []uintptr{hold}, true},
		{"another starts", 2, false, nil, true},
		{"one ends", 1, false, nil, true},
		{"the last ends", 0, false, []uintptr{over, clear}, false},
		{"a job starts again", 1, false, []uintptr{hold}, true},
		{"the lid closes", 1, true, []uintptr{clear}, false},
		{"the lid opens", 1, false, []uintptr{hold}, true},
		{"the lid closes as the job ends", 0, true, []uintptr{clear}, false},
		{"a job starts with the lid closed", 1, true, nil, false},
		{"and ends", 0, true, nil, false},
		{"the lid opens on nothing", 0, false, nil, false},
	} {
		var tell []uintptr
		if tell, held = awakeSteps(held, step.holders, step.lid); !slices.Equal(tell, step.tell) || held != step.held {
			t.Fatalf("%s: told %x and held %v, want %x and %v", step.what, tell, held, step.tell, step.held)
		}
	}
}

// windowsHold is the hold of a Windows worker with no jobs yet, in place of
// this one's, and whether it holds Windows awake.
func windowsHold(t *testing.T) (h *jobHold, held *bool) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", "")
	held = new(bool)
	h = &jobHold{on: true, every: time.Hour, hold: func() func() {
		*held = true
		return func() { *held = false }
	}}
	old := jobsAwake
	jobsAwake = h
	t.Cleanup(func() { jobsAwake = old })
	return h, held
}

// attemptOf makes the runtime directory of a job's attempt: its runner is pid,
// and it wrote its result at ended, if it did.
func attemptOf(t *testing.T, req ExecRequest, pid int, ended time.Time) {
	t.Helper()
	dir := JobRuntimeDir(req.JobID, req.Attempt)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(req)
	files := map[string][]byte{"req.json": raw, "pid": []byte(strconv.Itoa(pid)), "output.log": nil}
	if !ended.IsZero() {
		files["result.json"] = []byte(`{"exit_code":0}`)
	}
	for name, b := range files {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if name == "result.json" {
			_ = os.Chtimes(p, ended, ended)
		}
	}
}

// The worker holds Windows awake from a job's start until the coordinator has
// its result, and its artifacts when it comes for them, and not without end
// for one that doesn't come.
func TestTheWorkerHoldsWindowsAwakeUntilAJobIsCollected(t *testing.T) {
	const id = "20991231-000000-0000a3a0"
	const gone = 1 << 30 // no process has this number
	now := time.Now().Round(0)
	plain := ExecRequest{JobID: id, SnapshotRef: "refs/takt/snap-1"}
	declares := plain
	declares.Artifacts = []string{"out"}
	here := declares
	here.SnapshotRef = "" // it ran in place: its files are there already
	type at struct {
		after time.Duration
		held  bool
	}
	for name, c := range map[string]struct {
		req   ExecRequest
		pid   int
		ended time.Time
		do    func(*jobHold)
		looks []at
	}{
		"it runs":            {plain, os.Getpid(), time.Time{}, nil, []at{{0, true}, {5 * time.Hour, true}}},
		"nobody comes":       {plain, gone, now, nil, []at{{0, true}, {9 * time.Minute, true}, {collectWait, false}}},
		"it ended long ago":  {plain, gone, now.Add(-time.Hour), nil, []at{{0, false}}},
		"it was stopped":     {plain, gone, time.Time{}, nil, []at{{0, false}}},
		"its result is sent": {plain, gone, now, func(h *jobHold) { h.answered(id, 0, ExecResult{}) }, []at{{30 * time.Second, true}, {2 * time.Minute, false}, {3 * time.Minute, false}}},
		"its artifacts aren't yet": {declares, gone, now, func(h *jobHold) { h.answered(id, 0, ExecResult{ExitCode: 1}) },
			[]at{{2 * time.Minute, true}, {collectWait, false}}},
		"its artifacts are sent": {declares, gone, now, func(h *jobHold) { h.answered(id, 0, ExecResult{}); h.sentArtifacts(id) },
			[]at{{30 * time.Second, true}, {2 * time.Minute, false}}},
		"nobody collects those of a job that timed out": {declares, gone, now, func(h *jobHold) { h.answered(id, 0, ExecResult{InfraError: TimedOut}) },
			[]at{{30 * time.Second, true}, {2 * time.Minute, false}}},
		"nor those of one that hit its memory cap": {declares, gone, now, func(h *jobHold) {
			h.answered(id, 0, ExecResult{ExitCode: 137, FailReason: capReason(4096, "")})
		}, []at{{30 * time.Second, true}, {2 * time.Minute, false}}},
		"nor anything of one it stopped": {declares, gone, now, func(h *jobHold) { h.stopped(id) }, []at{{30 * time.Second, true}, {2 * time.Minute, false}}},
		"nor those of a --here job":      {here, gone, now, func(h *jobHold) { h.answered(id, 0, ExecResult{}) }, []at{{30 * time.Second, true}, {2 * time.Minute, false}}},
		"no coordinator started it":      {ExecRequest{JobID: "local-1796294501"}, os.Getpid(), time.Time{}, nil, []at{{0, false}}},
	} {
		t.Run(name, func(t *testing.T) {
			h, held := windowsHold(t)
			attemptOf(t, c.req, c.pid, c.ended)
			h.look(now)
			if c.do != nil {
				c.do(h)
			}
			for _, l := range c.looks {
				if h.look(now.Add(l.after)); *held != l.held {
					t.Errorf("%s after it ended: held %v, want %v", l.after, *held, l.held)
				}
			}
		})
	}
	t.Run("not beside Windows", func(t *testing.T) {
		h, held := windowsHold(t)
		h.on = false
		attemptOf(t, plain, os.Getpid(), time.Time{})
		if h.look(now); *held {
			t.Error("it holds this machine")
		}
	})
}

// The coordinator's own calls start the hold, before the shortest job can end,
// and say what it was sent.
func TestTheCoordinatorsCallsSayWhatItHasOfAJob(t *testing.T) {
	calls := Calls("win-pc")
	call := func(t *testing.T, name string, in io.Reader, args ...string) {
		t.Helper()
		if _, err := calls[name](context.Background(), args, in, io.Discard); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	later := func() time.Time { return time.Now().Add(collectedWait) }
	t.Run("start", func(t *testing.T) {
		if hasSystemdUser() {
			t.Skip("systemd starts the jobs here")
		}
		_, held := windowsHold(t)
		t.Setenv("TAKT_WORKER_BIN", os.Args[0])
		id := ownJob("20991231-000000-0000a3a1")
		raw, _ := json.Marshal(ExecRequest{JobID: id, Command: "true", WorkDir: t.TempDir()})
		call(t, "start", bytes.NewReader(raw))
		if !*held {
			t.Error("Windows isn't held awake once the job started")
		}
		call(t, "attach", nil, id, "0", "0")
		if jobsAwake.look(later()); *held {
			t.Error("Windows is held awake after its result was sent")
		}
	})
	t.Run("stop", func(t *testing.T) {
		const id = "20991231-000000-0000a3a3"
		h, held := windowsHold(t)
		attemptOf(t, ExecRequest{JobID: id}, 1<<30, time.Now())
		if h.look(time.Now()); !*held {
			t.Fatal("Windows isn't held awake for a result nobody has")
		}
		call(t, "stop", nil, id)
		if h.look(later()); *held {
			t.Error("Windows is held awake for a job that was cancelled")
		}
	})
	t.Run("artifacts that couldn't be packed", func(t *testing.T) {
		const id = "20991231-000000-0000a3a4"
		h, held := windowsHold(t)
		attemptOf(t, ExecRequest{JobID: id, RepoID: "r1", SnapshotRef: "refs/takt/snap-1", Artifacts: []string{"out"}}, 1<<30, time.Now())
		if err := os.WriteFile(filepath.Join(JobRuntimeDir(id, 0), artifactsPack+packFailedSuffix), []byte("no space left"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := calls["collect-artifacts"](context.Background(), []string{"r1", id, "", "out"}, nil, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "no space left") {
			t.Errorf("the coordinator is told %v", err)
		}
		if h.look(later()); *held {
			t.Error("Windows is held awake for artifacts that aren't there")
		}
	})
	t.Run("artifacts", func(t *testing.T) {
		const id = "20991231-000000-0000a3a2"
		h, held := windowsHold(t)
		t.Setenv("TAKT_CACHE_DIR", t.TempDir())
		attemptOf(t, ExecRequest{JobID: id, RepoID: "r1", SnapshotRef: "refs/takt/snap-1", Artifacts: []string{"out"}}, 1<<30, time.Now())
		call(t, "attach", nil, id, "0", "0")
		if h.look(later()); !*held {
			t.Error("Windows isn't held awake while the artifacts are still here")
		}
		call(t, "collect-artifacts", nil, "r1", id, "", "out")
		if h.look(later()); *held {
			t.Error("Windows is held awake after the artifacts were sent")
		}
	})
}

// Nobody calls the worker once a job is over, or for one that ran on while the
// worker restarted: it looks by itself, from when it starts to serve.
func TestTheWorkerItselfLooksWhetherItsJobsNeedWindows(t *testing.T) {
	const id = "20991231-000000-0000a3a5"
	h, _ := windowsHold(t)
	took, let := make(chan struct{}, 8), make(chan struct{}, 8)
	h.every = 5 * time.Millisecond
	h.hold = func() func() {
		took <- struct{}{}
		return func() { let <- struct{}{} }
	}
	attemptOf(t, ExecRequest{JobID: id}, os.Getpid(), time.Time{}) // an earlier worker's
	serveCalls(t.Context(), "win-pc")
	within := func(c chan struct{}, what string) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(20 * time.Second):
			t.Fatal(what)
		}
	}
	within(took, "Windows isn't held awake for a job that was running already")
	attemptOf(t, ExecRequest{JobID: id}, 1<<30, time.Now().Add(-time.Hour))
	within(let, "Windows is held awake long after the job")
}
