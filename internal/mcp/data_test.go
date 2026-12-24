package mcpserver

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/dataset"
	"takt.now/takt/internal/model"
)

// An agent's submit doesn't wait hours for a data folder to be sent: the
// tool says how to send it, and nothing left the machine.
func TestMCPRefusesLongDataPush(t *testing.T) {
	stateDir, err := os.MkdirTemp("", "takt-mcp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	if err := os.MkdirAll(filepath.Dir(coord.SocketPath(stateDir)), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", coord.SocketPath(stateDir))
	if err != nil {
		t.Skip(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data/plan":
			_ = json.NewEncoder(w).Encode(coord.DataPlan{Machine: "win-pc", Side: model.DataInVM})
		case "/machines":
			_ = json.NewEncoder(w).Encode([]model.Machine{{Name: "win-pc", OS: "linux", Arch: "amd64", Docker: &model.DockerEngine{Platform: "linux/amd64"}}})
		case "/data/win-pc/vm/missing":
			m, err := dataset.ParseManifest(r.Body)
			if err != nil {
				t.Error(err)
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			for _, f := range m.Files {
				_, _ = w.Write([]byte(f.SHA256 + " 0\n"))
			}
		default:
			t.Errorf("a call to %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	dir := t.TempDir()
	for name, body := range map[string]string{"Dockerfile": "FROM alpine\n", ".gitignore": "/data/\n", "takt.yml": "jobs: {train: {run: x, data: data/images}}\n", "data/images/a.jpg": strings.Repeat("a", 2048)} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if dataLimits.Most != 1<<30 || dataLimits.HandBack <= 0 || !dataLimits.WakeCounts {
		t.Errorf("an agent's limits: %+v", dataLimits)
	}
	old := dataLimits
	dataLimits.Most = 2000
	t.Cleanup(func() { dataLimits = old })
	_, _, err = submitJob(context.Background(), coord.NewClient(stateDir), SubmitInput{Job: "train", WorkDir: dir}, "agent")
	if err == nil || err.Error() != `2.0 KB of data/images isn't on win-pc yet: run "takt data push train" in a shell, then submit again` {
		t.Errorf("got %v", err)
	}
}
