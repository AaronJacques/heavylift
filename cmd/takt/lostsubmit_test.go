package main

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"takt.now/takt/internal/coord"
)

// A submit that reached the coordinator may have made a job, so takt run
// never runs it in the checkout too: it names the job instead.
func TestNoRunInPlaceAfterASentSubmit(t *testing.T) {
	stateDir := shortStateDir(t)
	sock := coord.SocketPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ids := make(chan string, 10)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/submit" {
			_, _ = w.Write([]byte("[]")) // a coordinator from before a submit could be sent again
			return
		}
		body := make([]byte, 4096)
		n, _ := r.Body.Read(body)
		ids <- string(body[:n])
		panic(http.ErrAbortHandler)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	ran := filepath.Join(t.TempDir(), "ran")
	_, errOut, code := runTakt(t, stateDir, "run", "--here", "--", "touch", ran)
	if _, err := os.Stat(ran); err == nil {
		t.Fatalf("it ran in place as well:\n%s", errOut)
	}
	if code != exitUnreachable {
		t.Errorf("exit %d, want %d", code, exitUnreachable)
	}
	id := regexp.MustCompile(`takt wait ([0-9]{8}-[0-9]{6}-[0-9a-f]{8})`).FindStringSubmatch(errOut)
	if id == nil {
		t.Fatalf("no job named:\n%s", errOut)
	}
	if sent := <-ids; !strings.Contains(sent, id[1]) {
		t.Errorf("it names %s, and sent %s", id[1], sent)
	}
}
