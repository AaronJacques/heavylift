//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

// Ctrl+C while a data folder is sent ends the command at once, which says
// that nothing was submitted and what to do.
func TestCtrlCWhileDataIsSent(t *testing.T) {
	if mode := os.Getenv("TAKT_CTRLC_SHIP"); mode != "" {
		_ = untilCtrlC(func(ctx context.Context) error {
			fmt.Println("ready")
			if mode == "hangs" {
				select {}
			}
			<-ctx.Done()
			fmt.Println("cleared up")
			return ctx.Err()
		}, func() string {
			o := coord.DataOptions{Declared: new(atomic.Bool)}
			o.Declared.Store(mode != "ends, no data")
			return "Nothing was submitted." + resumes(o)
		})
		os.Exit(0)
	}
	for mode, times := range map[string]int{"ends": 1, "ends, no data": 1, "hangs": 2} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCtrlCWhileDataIsSent$")
		cmd.Env = append(os.Environ(), "TAKT_CTRLC_SHIP="+mode)
		log := filepath.Join(t.TempDir(), "out")
		f, err := os.Create(log)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		out := func() string { b, _ := os.ReadFile(log); return string(b) }
		cmd.Stdout, cmd.Stderr = f, f
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		for !strings.Contains(out(), "ready") {
			time.Sleep(5 * time.Millisecond)
		}
		start := time.Now()
		for range times {
			_ = cmd.Process.Signal(os.Interrupt)
			time.Sleep(50 * time.Millisecond)
		}
		err = cmd.Wait()
		var exit *exec.ExitError
		said := "takt: stopped (Ctrl+C). Nothing was submitted. What arrived of a data folder stays there: run it again to go on.\n"
		if mode == "ends, no data" {
			said = "takt: stopped (Ctrl+C). Nothing was submitted.\n"
		}
		if !errors.As(err, &exit) || exit.ExitCode() != exitInterrupted || !strings.Contains(out(), said) {
			t.Errorf("%s: %v\n%s", mode, err, out())
		}
		if mode == "ends" && !strings.Contains(out(), "cleared up") || mode == "hangs" && time.Since(start) > 2*time.Second {
			t.Errorf("%s: took %s\n%s", mode, time.Since(start), out())
		}
	}
}

// With no machine for a job's data, a takt run nobody watches submits
// nothing and exits 75, as one whose job waits for a person does.
func TestARunWithoutAPlaceForItsDataHandsBack(t *testing.T) {
	stateDir := shortStateDir(t)
	if err := os.MkdirAll(filepath.Dir(coord.SocketPath(stateDir)), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", coord.SocketPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data/plan":
			_ = json.NewEncoder(w).Encode(coord.DataPlan{Wait: "win-pc is offline and doesn't have data/images"})
		case "/machines":
			_ = json.NewEncoder(w).Encode([]model.Machine{{Name: "win-pc", OS: "linux", Arch: "amd64", Docker: &model.DockerEngine{Platform: "linux/amd64"}}})
		default:
			t.Errorf("a call to %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	dir := t.TempDir()
	for name, body := range map[string]string{"Dockerfile": "FROM alpine\n", ".gitignore": "/data/\n", "takt.yml": "data: data/images\n", "data/images/a.jpg": "a"} {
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
	t.Setenv("TAKT_TEST_HAND_BACK", "1")
	_, errOut, code := runTakt(t, stateDir, "run", "--cwd", dir, "--", "python train.py")
	if code != exitNeedsPerson || !strings.Contains(errOut, "takt: nothing was submitted, and only a person can change why: win-pc is offline and doesn't have data/images") {
		t.Errorf("exit %d:\n%s", code, errOut)
	}
}

// Without a job's name, one whose data can't be sent keeps no other from its.
// The command still fails, and names it.
func TestDataPushGoesOnAfterAFailedJob(t *testing.T) {
	stateDir := shortStateDir(t)
	if err := os.MkdirAll(filepath.Dir(coord.SocketPath(stateDir)), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", coord.SocketPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data/plan":
			var j model.Job
			_ = json.NewDecoder(r.Body).Decode(&j)
			asked = append(asked, j.NamedJob)
			http.Error(w, "nothing runs "+j.NamedJob, http.StatusBadRequest)
		case "/machines":
			_ = json.NewEncoder(w).Encode([]model.Machine{{Name: "win-pc", OS: "linux", Arch: "amd64", Docker: &model.DockerEngine{Platform: "linux/amd64"}}})
		default:
			t.Errorf("a call to %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	dir := t.TempDir()
	for name, body := range map[string]string{"Dockerfile": "FROM alpine\n", ".gitignore": "/data/\n", "data/a/a.jpg": "a", "data/b/b.jpg": "b",
		"takt.yml": "jobs:\n  a-local: {run: x, here: true, data: data/a}\n  first: {run: x, data: data/a}\n  second: {run: x, data: data/b}\n"} {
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
	_, errOut, code := runTaktIn(t, dir, stateDir, "data", "push")
	if code != exitFailed || strings.Join(asked, " ") != "first second" {
		t.Errorf("exit %d, asked for %q", code, asked)
	}
	for _, want := range []string{"takt: the job a-local runs in the checkout", "the data folders of the job first weren't sent: nothing runs first", "the job second weren't sent: nothing runs second", "the data folders of 2 of 2 jobs weren't sent"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("no %q in\n%s", want, errOut)
		}
	}
}
