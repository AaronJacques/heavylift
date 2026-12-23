package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

// takt run prints the whole log though the connection broke as it came,
// and says when the job's artifacts stayed on their machine.
func TestRunFetchesItsResultOverADroppedConnection(t *testing.T) {
	stateDir := shortStateDir(t)
	sock := coord.SocketPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	done := model.Job{ID: "20261201-190411-d0c5fd09", State: model.StateDone, Machine: "win-pc", ArtifactsMissing: "win-pc: not connected"}
	var logs atomic.Int32
	mux := http.NewServeMux()
	answer := func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(done) }
	mux.HandleFunc("POST /submit", answer)
	mux.HandleFunc("GET /jobs/{id}/wait", answer)
	mux.HandleFunc("GET /jobs/{id}/logs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("first half, "))
		if logs.Add(1) == 1 {
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write([]byte("second half\n"))
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	out, errOut, code := runTakt(t, stateDir, "run", "--here", "--", "true")
	if code != 0 || out != "first half, second half\n" {
		t.Errorf("exit %d, log %q\n%s", code, out, errOut)
	}
	if !strings.Contains(errOut, "takt: its artifacts didn't come back: win-pc: not connected") {
		t.Errorf("no word on the artifacts:\n%s", errOut)
	}
	_, errOut, code = runTakt(t, stateDir, "artifacts", done.ID)
	if code != exitFailed || !strings.Contains(errOut, "artifacts didn't come back: win-pc: not connected") {
		t.Errorf("takt artifacts: exit %d\n%s", code, errOut)
	}
}
