package coord

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// cutSubmits serves c's client API and cuts the connection in place of the
// answer to its first cuts submits, which c has taken by then: what a
// network that changes under a submit does. Its calls are laptop's. It
// returns the server and how many submits reached it.
func cutSubmits(t *testing.T, h http.Handler, cuts int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var submits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), clientMachineKey{}, "laptop"))
		if r.URL.Path == "/submit" && submits.Add(1) <= cuts {
			h.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &submits
}

func clientOf(srv *httptest.Server) *Client {
	return &Client{base: srv.URL, where: srv.URL, http: srv.Client()}
}

func hereJob() model.Job {
	return model.Job{Command: "true", Here: true, WorkDir: "/srv/app", Detached: true}
}

// A submit whose answer got lost is sent again under the same id, and the
// coordinator has one job of it.
func TestSubmitRetriesAfterALostAnswer(t *testing.T) {
	c := submitCoordinator(t)
	srv, submits := cutSubmits(t, c.routes(), 2)
	j, err := clientOf(srv).Submit(context.Background(), hereJob())
	if err != nil {
		t.Fatal(err)
	}
	if !jobIDPattern.MatchString(j.ID) || j.State != model.StateQueued {
		t.Fatalf("got %+v", j)
	}
	if n := submits.Load(); n != 3 {
		t.Errorf("%d submits, want the two that were cut and one more", n)
	}
	if queued, _ := c.store.ListJobsByStates(model.StateQueued); len(queued) != 1 || queued[0].ID != j.ID {
		t.Fatalf("%d jobs, want 1", len(queued))
	}
}

// A coordinator that never answers again: the submit fails, says which job
// it may have made, and isn't one that never got there.
func TestALostSubmitNamesItsJob(t *testing.T) {
	old := SubmitRetryFor
	SubmitRetryFor = 500 * time.Millisecond
	t.Cleanup(func() { SubmitRetryFor = old })
	c := submitCoordinator(t)
	srv, submits := cutSubmits(t, c.routes(), 1000)
	_, err := clientOf(srv).Submit(context.Background(), hereJob())
	var lost *UnreachableError
	if !errors.As(err, &lost) || !lost.Sent {
		t.Fatalf("got %v", err)
	}
	queued, _ := c.store.ListJobsByStates(model.StateQueued)
	if len(queued) != 1 || !strings.Contains(err.Error(), "takt wait "+queued[0].ID) {
		t.Fatalf("%d jobs, and the error is %v", len(queued), err)
	}
	if submits.Load() < 2 {
		t.Error("it wasn't sent again")
	}
}

// A coordinator from before job ids could be sent again would make the job
// twice: it is asked once.
func TestSubmitDoesNotRetryAnOlderCoordinator(t *testing.T) {
	older := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Takt-Version", model.BuildVersion)
		_ = json.NewEncoder(w).Encode([]model.Machine{})
	})
	srv, submits := cutSubmits(t, older, 1000)
	_, err := clientOf(srv).Submit(context.Background(), hereJob())
	var lost *UnreachableError
	if !errors.As(err, &lost) || !lost.Sent || !strings.Contains(err.Error(), "takt wait ") {
		t.Fatalf("got %v", err)
	}
	if n := submits.Load(); n != 1 {
		t.Fatalf("an older coordinator got %d submits, want 1", n)
	}
}

// The coordinator refused the token, the submit went out again with the
// machine's new one, and that answer got lost: it is asked for like any
// other, not told as a refused token.
func TestALostAnswerToTheNewTokenIsAskedForAgain(t *testing.T) {
	c := submitCoordinator(t)
	cut, submits := cutSubmits(t, c.routes(), 1)
	inner := cut.Config.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer new" {
			http.Error(w, "unknown token", http.StatusUnauthorized)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	cl := clientOf(srv)
	cl.token, cl.reloadToken = "old", func() string { return "new" }
	j, err := cl.Submit(context.Background(), hereJob())
	if err != nil {
		t.Fatal(err)
	}
	if queued, _ := c.store.ListJobsByStates(model.StateQueued); len(queued) != 1 || queued[0].ID != j.ID || submits.Load() != 2 {
		t.Fatalf("%d jobs after %d submits, want 1 after 2", len(queued), submits.Load())
	}
}

// A submit that never left this machine can't have made a job.
func TestAnUnsentSubmitSaysSo(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	start := time.Now()
	_, err = (&Client{base: "http://" + addr, where: addr, http: &http.Client{}}).Submit(context.Background(), hereJob())
	var u *UnreachableError
	if !errors.As(err, &u) || u.Sent {
		t.Fatalf("got %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("it took %s: nothing to ask again about", took)
	}
}
