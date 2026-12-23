package coord

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// postSubmit sends j to c's client API as machine from does ("" is the
// coordinator's own socket), and returns the status, the job and the text.
func postSubmit(t *testing.T, c *Coordinator, from string, j model.Job) (int, model.Job, string) {
	t.Helper()
	body, err := json.Marshal(SubmitRequest{Job: j})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/submit", bytes.NewReader(body))
	if from != "" {
		r = r.WithContext(context.WithValue(r.Context(), clientMachineKey{}, from))
	}
	w := httptest.NewRecorder()
	c.routes().ServeHTTP(w, r)
	var out model.Job
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, w.Body.String()
}

// submitCoordinator is a coordinator that starts nothing: its loops are
// off, so a job stays as the submit left it.
func submitCoordinator(t *testing.T) *Coordinator {
	t.Helper()
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

// A job's id names its log and other files, so the coordinator takes only
// ids of the form it makes itself.
func TestSubmitRefusesAMalformedID(t *testing.T) {
	c := submitCoordinator(t)
	files := func() (n int) {
		_ = filepath.WalkDir(filepath.Dir(c.stateDir), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && strings.HasSuffix(d.Name(), ".log") {
				n++
			}
			return nil
		})
		return n
	}
	for _, id := range []string{"../../x", "x", "20261201-190411-d0c5fd09/..", "20261201-190411-D0C5FD09", "20261201-190411-d0c5fd09\n", " 20261201-190411-d0c5fd09"} {
		code, _, text := postSubmit(t, c, "laptop", model.Job{ID: id, Command: "true", Here: true, WorkDir: "/srv/app", Detached: true})
		if code != http.StatusBadRequest || !strings.Contains(text, "job id") {
			t.Errorf("id %q: %d %s", id, code, text)
		}
		if _, ok, _ := c.store.GetJob(id); ok {
			t.Errorf("id %q was stored", id)
		}
	}
	if n := files(); n != 0 {
		t.Errorf("%d log files for refused jobs", n)
	}
	if code, j, text := postSubmit(t, c, "laptop", model.Job{ID: "20261201-190411-d0c5fd09", Command: "true", Here: true, WorkDir: "/srv/app"}); code != http.StatusOK || j.ID != "20261201-190411-d0c5fd09" {
		t.Fatalf("a well-formed id: %d %s", code, text)
	}
	if code, j, text := postSubmit(t, c, "laptop", model.Job{Command: "true", Here: true, WorkDir: "/srv/app"}); code != http.StatusOK || !jobIDPattern.MatchString(j.ID) {
		t.Fatalf("no id: %d %s", code, text)
	}
}

// The same submit sent again is the same job, whatever became of it: a
// client that lost the answer may ask again without running it twice.
func TestARepeatedSubmitReturnsTheSameJob(t *testing.T) {
	c := submitCoordinator(t)
	in := model.Job{ID: "20261201-190411-d0c5fd09", Command: "true", Here: true, WorkDir: "/srv/app"}

	var wg sync.WaitGroup
	var mu sync.Mutex
	made := map[time.Time]int{} // a second job under the id would have a time of its own
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code, j, text := postSubmit(t, c, "laptop", in); code != http.StatusOK || j.ID != in.ID {
				t.Errorf("%d %s", code, text)
			} else {
				mu.Lock()
				made[j.CreatedAt.UTC()]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(made) != 1 {
		t.Errorf("the answers name jobs made at %d times, want one", len(made))
	}
	queued, _ := c.store.ListJobsByStates(model.StateQueued)
	if len(queued) != 1 {
		t.Fatalf("%d jobs, want 1", len(queued))
	}

	done := queued[0]
	done.State, done.Machine, done.EndedAt = model.StateDone, "laptop", time.Now()
	if err := c.store.SaveJob(done); err != nil {
		t.Fatal(err)
	}
	code, again, text := postSubmit(t, c, "laptop", in)
	if code != http.StatusOK || again.State != model.StateDone {
		t.Fatalf("%d %s", code, text)
	}
	if got, _, _ := c.store.GetJob(in.ID); got.State != model.StateDone || !got.CreatedAt.Equal(done.CreatedAt) {
		t.Fatalf("a repeated submit changed the finished job: %+v", got)
	}
}

// An id belongs to the machine and the job it was first sent with.
func TestAnotherMachineCantReuseAJobID(t *testing.T) {
	c := submitCoordinator(t)
	in := model.Job{ID: "20261201-190411-d0c5fd09", Command: "true", Here: true, WorkDir: "/srv/app"}
	if code, _, text := postSubmit(t, c, "laptop", in); code != http.StatusOK {
		t.Fatalf("%d %s", code, text)
	}
	other := in
	other.Command = "false"
	for _, s := range []struct {
		name, from string
		j          model.Job
	}{{"another machine", "win-pc", in}, {"the coordinator's machine", "", in}, {"another command", "laptop", other}} {
		if code, _, text := postSubmit(t, c, s.from, s.j); code != http.StatusConflict {
			t.Errorf("%s: %d %s", s.name, code, text)
		}
	}
	// A job whose id the coordinator made itself isn't there to be sent again.
	_, made, _ := postSubmit(t, c, "laptop", model.Job{Command: "true", Here: true, WorkDir: "/srv/app"})
	if code, _, text := postSubmit(t, c, "win-pc", model.Job{ID: made.ID, Command: "true", Here: true, WorkDir: "/srv/app"}); code != http.StatusConflict {
		t.Errorf("a made id: %d %s", code, text)
	}
	if got, _, _ := c.store.GetJob(in.ID); got.Submitter != "laptop" || got.Command != "true" {
		t.Fatalf("the job changed: %+v", got)
	}
}
