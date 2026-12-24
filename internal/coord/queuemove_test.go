package coord

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

const (
	jobA = "20261203-120000-0000000a"
	jobB = "20261203-120000-0000000b"
	jobC = "20261203-120000-0000000c"
	jobE = "20261203-120000-0000000e"
	jobR = "20261203-120000-000000ff"
)

// queueUp stores jobs as queued, first to last a second apart.
func queueUp(t *testing.T, c *Coordinator, jobs ...model.Job) {
	t.Helper()
	for i, j := range jobs {
		if j.State == "" {
			j.State = model.StateQueued
		}
		j.Detached, j.CreatedAt = true, time.Now().Add(time.Duration(i-len(jobs))*time.Second)
		if err := c.store.SaveJob(j); err != nil {
			t.Fatal(err)
		}
	}
}

func shownQueue(t *testing.T, c *Coordinator) (ids []string) {
	t.Helper()
	st, err := c.Status()
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range st.Queued {
		ids = append(ids, j.ID)
	}
	return ids
}

// moveCall posts a move as machine from ("" is the coordinator's own).
func moveCall(c *Coordinator, from, id, direction, past string) (int, string) {
	mux := http.NewServeMux()
	c.addRoutes(mux, true)
	body, _ := json.Marshal(moveRequest{direction, past})
	r := httptest.NewRequest("POST", "/jobs/"+id+"/move", strings.NewReader(string(body)))
	if from != "" {
		r = r.WithContext(context.WithValue(r.Context(), clientMachineKey{}, from))
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w.Code, strings.TrimSpace(w.Body.String())
}

// A moved job keeps its new place across a restart, and a list that is out of
// date moves nothing.
func TestMovingAQueuedJob(t *testing.T) {
	dir := t.TempDir()
	c, err := New(Config{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	queueUp(t, c,
		model.Job{ID: jobA, Priority: model.PriorityCheck},
		model.Job{ID: jobB, Priority: model.PriorityCheck},
		model.Job{ID: jobC, Priority: model.PriorityCheck, AttachedTo: jobA},
		model.Job{ID: jobE, Priority: model.PriorityExplore},
		model.Job{ID: jobR, State: model.StateRunning, Machine: "win-pc"},
	)
	st, _ := c.Status()
	for _, j := range st.Queued {
		if want := map[string][2]string{jobA: {"", jobB}, jobB: {jobA, ""}}[j.ID]; j.MoveUp != want[0] || j.MoveDown != want[1] {
			t.Errorf("%s moves past %q and %q, want %q", j.ID, j.MoveUp, j.MoveDown, want)
		}
	}
	if code, body := moveCall(c, "laptop", jobB, "up", jobA); code != 200 || body != `{"id":"`+jobB+`","direction":"up","past":"`+jobA+`"}` {
		t.Fatalf("moving B up: %d %s", code, body)
	}
	moved, _, _ := c.store.GetJob(jobB)
	if moved.MoveUp != "" || moved.MoveDown != "" || moved.QueueAt.IsZero() || moved.QueueIn != "P1" || !moved.CreatedAt.After(moved.QueueAt) {
		t.Fatalf("stored %+v", moved)
	}
	for name, tc := range map[string]struct {
		id, direction, past string
		code                int
		want                string
	}{
		"the same once more":       {jobB, "up", jobA, 409, "the queue changed, look again: job " + jobA + " isn't next to job " + jobB + " that way"},
		"past one that is running": {jobB, "up", jobR, 409, "the queue changed, look again"},
		"the edge":                 {jobB, "up", "", 409, "a job can only move within its priority class: nothing else in P1 is ahead of job " + jobB},
		"past another class":       {jobA, "down", jobE, 409, "a job can only move within its priority class: nothing else in P1 is behind job " + jobA},
		"a running job":            {jobR, "up", "", 409, "job " + jobR + " is no longer queued (running)"},
		"an attached job":          {jobC, "up", "", 409, "job " + jobC + " shares the run of job " + jobA},
		"an unknown job":           {"nope", "up", "", 404, "job nope not found"},
		"nowhere":                  {jobB, "first", "", 400, `move a job up or down, not "first"`},
	} {
		if code, body := moveCall(c, "", tc.id, tc.direction, tc.past); code != tc.code || !strings.HasPrefix(body, tc.want) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	want := shownQueue(t, c)
	if slices.Index(want, jobB) > slices.Index(want, jobA) {
		t.Fatalf("the queue is %v", want)
	}
	c.Close()
	if c, err = New(Config{StateDir: dir}); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got := shownQueue(t, c); !slices.Equal(got, want) {
		t.Fatalf("after a restart %v, want %v", got, want)
	}
}

// Moving one's own job up holds another's back, so a machine that isn't
// trusted moves none.
func TestAnUntrustedMachineMovesNoJob(t *testing.T) {
	c := submitCoordinator(t)
	if err := c.AddMachine(model.Machine{Name: "laptop"}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetSubmit("laptop", false, "a test"); err != nil {
		t.Fatal(err)
	}
	queueUp(t, c, model.Job{ID: jobA}, model.Job{ID: jobB, Submitter: "laptop"})
	if code, body := moveCall(c, "laptop", jobB, "up", jobA); code != 403 || !strings.Contains(body, "it isn't trusted") {
		t.Fatalf("%d %s", code, body)
	}
	if got := shownQueue(t, c); !slices.Equal(got, []string{jobA, jobB}) {
		t.Fatalf("the queue is %v", got)
	}
}

// Its place is the coordinator's to give: a submit can't name one, and one
// that tries is the same submit.
func TestASubmitNamesNoPlaceInTheQueue(t *testing.T) {
	c := submitCoordinator(t)
	if err := c.AddMachine(model.Machine{Name: "win-pc", OS: "linux", Arch: "amd64", Cores: 8, MemTotalMB: 16384, Features: []string{"linux", "amd64"}}); err != nil {
		t.Fatal(err)
	}
	j := shippedJob()
	j.ID = jobA
	plain, err := c.Submit(j)
	if err != nil {
		t.Fatal(err)
	}
	// An older coordinator's hash of it, across an update, is the same.
	if raw, _ := json.Marshal(plain); strings.Contains(string(raw), "queue_") || strings.Contains(string(raw), "move_") {
		t.Fatalf("a job nobody moved says so: %s", raw)
	}
	j.QueueAt, j.QueueIn, j.MoveUp, j.MoveDown = time.Now().Add(-time.Hour), "P1", jobB, jobC
	if got, err := c.Submit(j); err != nil || got.SubmitHash != plain.SubmitHash {
		t.Fatalf("the same submit is another job: %+v %v", got, err)
	}
	j.ID = jobB
	if got, err := c.Submit(j); err != nil || !got.QueueAt.IsZero() || got.QueueIn != "" || got.MoveUp != "" || got.MoveDown != "" {
		t.Fatalf("got %+v %v", got, err)
	}
}

// A job sent back to the queue keeps the place someone gave it, and one moved
// while its last run is being stopped keeps that, whether or not the stop
// arrives.
func TestAPlaceOutlastsARequeue(t *testing.T) {
	place := time.Now().Add(-time.Hour)
	run := model.Job{ID: jobA, State: model.StateRunning, Machine: "win-pc", QueueAt: place, QueueIn: "P2"}
	back := run
	backToQueue(&back)
	if !back.QueueAt.Equal(place) || back.QueueIn != "P2" {
		t.Fatalf("back in the queue it lost its place: %+v", back)
	}
	back.Stopping, back.QueueAt, back.QueueIn = &run, place.Add(time.Minute), "P1"
	if again := lastRun(back); !again.QueueAt.Equal(place.Add(time.Minute)) || again.QueueIn != "P1" {
		t.Fatalf("its run again, it has the place from before: %+v", again)
	}
}

// The first in the queue starts first, once there is room.
func TestAMovedJobStartsFirst(t *testing.T) {
	f := newFakeWorker()
	c, _ := fakeFleet(t, t.TempDir(), "win-pc", f)
	submit := func(cmd string) model.Job {
		t.Helper()
		m, _, _ := c.store.GetMachine("win-pc")
		j := shippedJob()
		j.Command, j.Needs.Cores, j.Needs.MemMB = cmd, m.Cores, max(m.MemTotalMB*6/10, 128)
		j, err := c.Submit(j)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	waitFor(t, "win-pc to say what it has", 20*time.Second, func() bool {
		m, _, _ := c.store.GetMachine("win-pc")
		return m.Online && m.Cores > 0
	})
	first := submit("first")
	startedTimes(t, f, 1)
	a, b := submit("a"), submit("b")
	if _, err := c.MoveJob(b.ID, "up", a.ID); err != nil {
		t.Fatal(err)
	}
	f.end(first.ID+"#0", worker.ExecResult{})
	startedTimes(t, f, 2)
	if s := f.starts(); s[1] != b.ID+"#0" {
		t.Fatalf("started %v, want %s second", s, b.ID)
	}
}
