package main

import (
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"testing"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

// A second --feature replaced the first without a word, and the job went to a
// machine that lacks what the first asked for.
func TestFeatureFlagsAddUp(t *testing.T) {
	stateDir := shortStateDir(t)
	ln, err := net.Listen("unix", coord.SocketPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan model.Job, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /submit", func(w http.ResponseWriter, r *http.Request) {
		var req coord.SubmitRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		select {
		case got <- req.Job:
		default:
		}
		http.Error(w, "the fake coordinator refuses everything", http.StatusBadRequest)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	_, errOut, code := runTakt(t, stateDir, "run", "--here", "--feature", "arm64", "--feature", "browser, cuda", "--feature", "arm64", "--", "true")
	select {
	case j := <-got:
		if want := []string{"arm64", "browser", "cuda"}; !slices.Equal(j.Needs.Features, want) {
			t.Fatalf("the job asks for %v, want %v", j.Needs.Features, want)
		}
	default:
		t.Fatalf("no job was submitted (exit %d):\n%s", code, errOut)
	}
}
