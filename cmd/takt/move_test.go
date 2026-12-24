package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/coord"
)

// answering runs a coordinator that answers as handler does, and returns its
// state directory.
func answering(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	stateDir := shortStateDir(t)
	sock := coord.SocketPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return stateDir
}

// takt move takes --past anywhere, sends it along, and passes a refusal on.
func TestMoveCommand(t *testing.T) {
	stateDir := answering(t, func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		switch {
		case r.URL.Path != "/jobs/b/move":
			http.Error(w, "404 page not found", 404)
		case in["past"] == "gone":
			http.Error(w, "the queue changed, look again: job gone isn't next to job b that way", 409)
		default:
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "b", "direction": in["direction"], "past": "a" + in["past"]})
		}
	})
	for _, tc := range []struct {
		args string
		code int
		want string
	}{
		{"b up", 0, "takt: b is now ahead of a in the queue\n"},
		{"b down --past 1", 0, "takt: b is now behind a1 in the queue\n"},
		{"--past 1 b up", 0, "takt: b is now ahead of a1 in the queue\n"},
		{"b --past=1 up", 0, "takt: b is now ahead of a1 in the queue\n"},
		{"b up --past gone", 1, "takt: the queue changed, look again"},
		{"old up", 1, "The coordinator and its workers update together"},
		{"b", exitUsage, "give the job's ID, then up or down"},
		{"b first", exitUsage, "give the job's ID, then up or down"},
		{"b up a", exitUsage, "give the job's ID, then up or down"},
		{"b up --before a", exitUsage, "there's no option --before"},
	} {
		out, errOut, code := runTakt(t, stateDir, append([]string{"move"}, strings.Fields(tc.args)...)...)
		if code != tc.code || !strings.Contains(out+errOut, tc.want) {
			t.Errorf("takt move %s: exit %d\n%s%s", tc.args, code, out, errOut)
		}
	}
}
