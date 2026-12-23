package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

// A takt run that exits 75 has the coordinator keep its job first, which
// it says stays queued. A takt wait gives back a job that isn't its own to
// detach. An older coordinator can't keep it, and the command says so.
func TestARunThatGivesItsJobBackKeepsItQueued(t *testing.T) {
	const id = "20261201-190411-d0c5fd09"
	for _, tc := range []struct {
		name    string
		args    []string
		older   bool
		detach  bool
		warning bool
	}{
		{"run", []string{"run", "--here", "--", "true"}, false, true, false},
		{"run, older coordinator", []string{"run", "--here", "--", "true"}, true, true, true},
		{"wait", []string{"wait", id}, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := shortStateDir(t)
			sock := coord.SocketPath(stateDir)
			if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
				t.Fatal(err)
			}
			ln, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var calls []string
			job := model.Job{ID: id, State: model.StateQueued, WaitReason: "waits for laptop to run jobs again", WaitNeedsPerson: true}
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls = append(calls, r.Method+" "+r.URL.Path)
				mu.Unlock()
				switch {
				case r.URL.Path == "/submit":
					_ = json.NewEncoder(w).Encode(job)
				case r.URL.Path == "/status":
					_ = json.NewEncoder(w).Encode(model.StatusSummary{Queued: []model.Job{job}})
				case r.URL.Path == "/machines":
					_, _ = w.Write([]byte("[]"))
				case strings.HasSuffix(r.URL.Path, "/wait"):
					<-r.Context().Done()
				case strings.HasSuffix(r.URL.Path, "/detach") && !tc.older:
					_, _ = w.Write([]byte("{}"))
				case strings.HasSuffix(r.URL.Path, "/detach"):
					w.Header().Set("X-Takt-Version", "0.4.0")
					http.NotFound(w, r)
				default:
					http.NotFound(w, r)
				}
			})}
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(func() { _ = srv.Close() })

			t.Setenv("TAKT_TEST_HAND_BACK", "1")
			_, errOut, code := runTakt(t, stateDir, tc.args...)
			if code != exitNeedsPerson || !strings.Contains(errOut, id+" is still queued") {
				t.Fatalf("exit %d:\n%s", code, errOut)
			}
			mu.Lock()
			defer mu.Unlock()
			if got := slices.Contains(calls, "POST /jobs/"+id+"/detach"); got != tc.detach {
				t.Errorf("detached: %v, want %v (%v)", got, tc.detach, calls)
			}
			if got := strings.Contains(errOut, "couldn't tell the coordinator to keep"); got != tc.warning {
				t.Errorf("warned: %v, want %v:\n%s", got, tc.warning, errOut)
			}
			// It is queued: told to run it again, an agent would have it twice.
			if strings.Contains(errOut, "nothing ran") || strings.Contains(errOut, "run this again") {
				t.Errorf("says to submit it again:\n%s", errOut)
			}
			if got := strings.Contains(errOut, "for 24 hours"); got == tc.warning {
				t.Errorf("names its limit: %v:\n%s", got, errOut)
			}
			for _, want := range []string{"takt wait " + id, "takt cancel " + id} {
				if !strings.Contains(errOut, want) {
					t.Errorf("lacks %q:\n%s", want, errOut)
				}
			}
		})
	}
}
