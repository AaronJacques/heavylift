package coord

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// passedRun is a coordinator that attaches to a run on win-pc, submitted
// from laptop with an artifact, that has passed (or ended with res).
// collect answers the nth try to collect it.
func passedRun(t *testing.T, f *fakeWorker, left time.Duration, collect func(ctx context.Context, n int) ([]byte, error), res ...worker.ExecResult) (stateDir string, c *Coordinator, drop context.CancelFunc, j model.Job) {
	t.Helper()
	return passedRunOf(t, f, left, func(*model.Job) {}, collect, res...)
}

// passedRunOf is passedRun of a job that change has made another.
func passedRunOf(t *testing.T, f *fakeWorker, left time.Duration, change func(*model.Job), collect func(ctx context.Context, n int) ([]byte, error), res ...worker.ExecResult) (stateDir string, c *Coordinator, drop context.CancelFunc, j model.Job) {
	t.Helper()
	stateDir = t.TempDir()
	c, err := New(Config{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	j = model.Job{ID: "20261201-190411-d0c5fd09", Command: "true", Kind: "render", State: model.StateRunning, Machine: "win-pc",
		Submitter: "laptop", WorkDir: t.TempDir(), RepoID: "app-1", SnapshotRef: "refs/takt/snap-1", Artifacts: []string{"out.txt"},
		LogPath: filepath.Join(c.logsDir, "20261201-190411-d0c5fd09.log"), TimeoutSec: 3600,
		CreatedAt: time.Now().Add(-time.Hour), StartedAt: time.Now().Add(left - time.Hour)}
	change(&j)
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	c.Close()
	key := j.ID + "#0"
	f.running[key] = true
	f.end(key, append(res, worker.ExecResult{})[0])
	f.collect = collect
	c, drop = fakeFleet(t, stateDir, "win-pc", f)
	return stateDir, c, drop, j
}

func (f *fakeWorker) collected() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.collects
}

// hang is a collection whose answer never gets back.
func hang(ctx context.Context) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A link that drops while a passed job's artifacts come back holds the job
// until they are here. Its time limit is its command's, not theirs, and
// its machine going to sleep meanwhile doesn't run it a second time.
func TestArtifactsComeBackAfterADroppedLink(t *testing.T) {
	f := newFakeWorker()
	want := artifactsTar(t, map[string]string{"out.txt": "made on win-pc"})
	limit := 4 * time.Second
	begun := time.Now()
	_, c, drop, j := passedRun(t, f, limit, func(ctx context.Context, n int) ([]byte, error) {
		if n == 1 {
			return hang(ctx)
		}
		return want, nil
	})
	waitFor(t, "the first collection", 20*time.Second, func() bool { return f.collected() == 1 })
	drop()
	waitFor(t, "the link to go", 20*time.Second, func() bool { return !c.hub.Connected("win-pc") })
	c.setAsleep("win-pc", true, time.Now())
	time.Sleep(time.Until(begun.Add(limit + time.Second)))
	c.scheduleTick()
	got, _, _ := c.store.GetJob(j.ID)
	if got.State != model.StateRunning {
		t.Fatalf("while its artifacts are on their way the job is %s: %s", got.State, got.Reason)
	}
	if st, err := c.Status(); err != nil || len(st.Running) != 1 || !strings.Contains(st.Running[0].WaitReason, "artifacts") {
		t.Errorf("status: %+v %v", st.Running, err)
	}

	linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
	done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second)
	if done.ArtifactsMissing != "" || len(f.starts()) != 0 {
		t.Fatalf("missing %q, started %v", done.ArtifactsMissing, f.starts())
	}
	kept, err := os.ReadFile(c.artifactPath(j.ID))
	if err != nil {
		t.Fatal(err)
	}
	if names, err := artifactNames(kept); err != nil || len(names) != 1 || names[0] != "out.txt" {
		t.Fatalf("kept %v %v", names, err)
	}
}

// A machine that stays away past the wait: the job passed, and its result
// says that its artifacts are missing, and why.
func TestMissingArtifactsAreSaidInTheResult(t *testing.T) {
	old := ArtifactRetryFor
	ArtifactRetryFor = 2 * time.Second
	t.Cleanup(func() { ArtifactRetryFor = old })
	f := newFakeWorker()
	_, c, drop, j := passedRun(t, f, time.Hour, func(ctx context.Context, _ int) ([]byte, error) { return hang(ctx) })
	waitFor(t, "the first collection", 20*time.Second, func() bool { return f.collected() == 1 })
	shares := j
	shares.ID, shares.AttachedTo, shares.WorkDir = "20261201-190412-d0c5fd09", j.ID, t.TempDir()
	if err := c.store.SaveJob(shares); err != nil {
		t.Fatal(err)
	}
	drop()
	for _, id := range []string{j.ID, shares.ID} {
		done := jobIn(t, c, id, model.StateDone, 30*time.Second)
		if done.ExitCode != 0 || !strings.Contains(done.ArtifactsMissing, "win-pc") {
			t.Errorf("%s: exit %d, missing %q", id, done.ExitCode, done.ArtifactsMissing)
		}
	}
}

// A collection the worker answers with an error isn't tried again.
func TestARefusedCollectionIsSaidAtOnce(t *testing.T) {
	f := newFakeWorker()
	_, c, _, j := passedRun(t, f, time.Hour, func(context.Context, int) ([]byte, error) { return nil, errors.New("no such checkout") })
	done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second)
	if !strings.Contains(done.ArtifactsMissing, "no such checkout") || f.collected() != 1 {
		t.Fatalf("missing %q after %d tries", done.ArtifactsMissing, f.collected())
	}
}

// A file that exclude keeps isn't written back. The job's artifacts are
// missing only when nothing else came, or when none could be written.
func TestArtifactsThatExcludeKeepsAreNotMissing(t *testing.T) {
	for name, c := range map[string]struct {
		list    string
		files   map[string]string
		missing string // "" for none
	}{
		"the others are here": {"exclude: prod.json\n", map[string]string{"out.txt": "x", "prod.json": "{}"}, ""},
		"it was the only one": {"exclude: prod.json\n", map[string]string{"prod.json": "{}"}, "prod.json"},
		"no list to go by":    {"exclude: [\n", map[string]string{"out.txt": "x"}, "takt artifacts "},
	} {
		t.Run(name, func(t *testing.T) {
			app := gitRepo(t, map[string]string{"takt.yml": c.list, "prod.json": "the real one\n"})
			data := artifactsTar(t, c.files)
			_, co, _, j := passedRunOf(t, newFakeWorker(), time.Hour, func(j *model.Job) { j.Submitter, j.WorkDir = "", app },
				func(context.Context, int) ([]byte, error) { return data, nil })
			done := jobIn(t, co, j.ID, model.StateDone, 20*time.Second)
			if (done.ArtifactsMissing == "") != (c.missing == "") || !strings.Contains(done.ArtifactsMissing, c.missing) {
				t.Errorf("missing %q, want %q", done.ArtifactsMissing, c.missing)
			}
			log, err := os.ReadFile(j.LogPath)
			if err != nil || !strings.Contains(string(log), "warning collecting artifacts") {
				t.Errorf("the log says %s (%v)", log, err)
			}
			if c.missing == "" && !strings.Contains(string(log), "collected 1 artifact(s): out.txt") {
				t.Errorf("the log says %s", log)
			}
		})
	}
}

// A coordinator that stops while artifacts come back leaves them to the next.
func TestARestartWhileArtifactsComeBackCollectsThemAgain(t *testing.T) {
	f := newFakeWorker()
	want := artifactsTar(t, map[string]string{"out.txt": "x"})
	stateDir, c, drop, j := passedRun(t, f, time.Hour, func(ctx context.Context, n int) ([]byte, error) {
		if n == 1 {
			return hang(ctx)
		}
		return want, nil
	})
	waitFor(t, "the first collection", 20*time.Second, func() bool { return f.collected() == 1 })
	c.Close()
	drop()
	c, _ = fakeFleet(t, stateDir, "win-pc", f)
	if done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second); done.ArtifactsMissing != "" || f.collected() != 2 {
		t.Fatalf("missing %q after %d tries", done.ArtifactsMissing, f.collected())
	}
}

// stopping marks c as stopping with its database still open, as it is while
// Close waits its turn.
func stopping(c *Coordinator) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopping = true
}

// What breaks off while the coordinator stops says nothing about the job:
// it stays running, for the next coordinator to pick up.
func TestAStoppingCoordinatorEndsNoJob(t *testing.T) {
	t.Run("a start its worker refused", func(t *testing.T) {
		f := newFakeWorker()
		var c *Coordinator
		refused := make(chan struct{})
		f.onStart = func(context.Context) error {
			stopping(c)
			close(refused)
			return errors.New("no")
		}
		c, _ = fakeFleet(t, t.TempDir(), "win-pc", f)
		defer c.Close()
		j, err := c.Submit(shippedJob())
		if err != nil {
			t.Fatal(err)
		}
		<-refused
		time.Sleep(300 * time.Millisecond)
		if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning || !got.Starting {
			t.Fatalf("got %+v", got)
		}
	})
	for name, res := range map[string]worker.ExecResult{"artifacts of a passed job": {}, "artifacts of a failed job": {ExitCode: 3}} {
		t.Run(name, func(t *testing.T) {
			f := newFakeWorker()
			var c atomic.Pointer[Coordinator]
			ready, collected := make(chan struct{}), make(chan struct{})
			_, co, _, j := passedRun(t, f, time.Hour, func(context.Context, int) ([]byte, error) {
				<-ready
				stopping(c.Load())
				close(collected)
				return nil, errors.New("cut off")
			}, res)
			defer co.Close()
			c.Store(co)
			close(ready)
			<-collected
			time.Sleep(300 * time.Millisecond)
			if got, _, _ := co.store.GetJob(j.ID); got.State != model.StateRunning || got.ArtifactsMissing != "" {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

// The time a job waits for its artifacts isn't time it ran: its history
// keeps how long its command took.
func TestARunsDurationLeavesOutTheWaitForItsArtifacts(t *testing.T) {
	c := submitCoordinator(t)
	ended := time.Now().Add(-5 * time.Minute)
	j := model.Job{ID: "20261201-190411-d0c5fd09", Kind: "render", State: model.StateRunning, Machine: "win-pc",
		StartedAt: ended.Add(-time.Minute), CommandEndedAt: ended, LogPath: filepath.Join(c.logsDir, "x.log")}
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	c.finishJob(j.ID, model.StateDone, 0, 300, 1, 1, "", "", model.Machine{Name: "win-pc"})
	hist, err := c.store.LoadHistoryStats()
	if err != nil || len(hist) == 0 {
		t.Fatalf("history %+v %v", hist, err)
	}
	for _, h := range hist {
		if h.P50Sec < 55 || h.P50Sec > 65 {
			t.Errorf("ran %.0fs in its history, want 60", h.P50Sec)
		}
	}
}

// The client asks again for a result a dropped connection cut off, whether
// before the answer or within it.
func TestAResultCutOffIsFetchedAgain(t *testing.T) {
	c := submitCoordinator(t)
	j := model.Job{ID: "20261201-190411-d0c5fd09", State: model.StateDone, Submitter: "laptop", WorkDir: t.TempDir(), Artifacts: []string{"out.txt"},
		LogPath: filepath.Join(c.logsDir, "x.log")}
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(j.LogPath, []byte("all of the log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.keepArtifacts(j.ID, artifactsTar(t, map[string]string{"out.txt": "made"})); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	h := c.routes()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), clientMachineKey{}, "laptop"))
		if r.Method == http.MethodGet {
			switch calls.Add(1) % 3 {
			case 1:
				panic(http.ErrAbortHandler)
			case 2:
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, r)
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes()[:rec.Body.Len()/2])
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	cl := clientOf(srv)
	if log, err := cl.FinishedLogs(context.Background(), j.ID); err != nil || log != "all of the log\n" {
		t.Errorf("log %q %v", log, err)
	}
	written, err := cl.FinishedArtifacts(context.Background(), j)
	if b, _ := os.ReadFile(filepath.Join(j.WorkDir, "out.txt")); err != nil || len(written) != 1 || string(b) != "made" {
		t.Errorf("artifacts %v %q %v", written, b, err)
	}
}
