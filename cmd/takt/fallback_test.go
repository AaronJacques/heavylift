package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// takt run runs a job in place only when no coordinator answered: never
// over a refusal, never on a machine that isn't part of a fleet, and never
// when --machine names another machine or the job asks for another
// operating system.
func TestRunHereOnlyWithoutCoordinator(t *testing.T) {
	_, unreachable := coord.NewClient(t.TempDir()).Submit(context.Background(), model.Job{Command: "true"})
	if !coord.Unreachable(unreachable) {
		t.Fatalf("no coordinator listening: %v", unreachable)
	}
	// A portable job too: a git hook's takt run must not block a commit.
	if !runHereWithoutCoordinator(unreachable, model.Job{SnapshotRef: "snap"}, nil) {
		t.Fatal("a portable job did not run in place without a coordinator")
	}
	other := "darwin"
	if runtime.GOOS == "darwin" {
		other = "linux"
	}
	if runHereWithoutCoordinator(unreachable, model.Job{Needs: model.Needs{Features: []string{other}}}, nil) {
		t.Fatal("ran a job for another operating system in place")
	}
	refused := &coord.RefusedError{Method: "POST", Path: "/submit", Status: 409, Msg: "this job runs here on box, can't go to win: leave --machine out"}
	here := []string{"box", "box-joined"}
	for _, c := range []struct {
		name string
		err  error
		pin  string
		want bool
	}{
		{"unreachable", unreachable, "", true},
		{"unreachable, pinned here", unreachable, "box-joined", true},
		{"unreachable, pinned elsewhere", unreachable, "win", false},
		{"refused", refused, "", false},
		{"refused, pinned elsewhere", refused, "win", false},
		{"refused, wrapped", fmt.Errorf("submit: %w", refused), "", false},
		{"version skew", &coord.SkewError{Client: "2", Coordinator: "1", What: `the field "submitter_pid"`, Refused: &coord.RefusedError{Method: "POST", Path: "/submit", Status: 400, Msg: `json: unknown field "submitter_pid"`}}, "", false},
		{"not joined", coord.ErrNotJoined, "", false},
	} {
		if got := runHereWithoutCoordinator(c.err, model.Job{Here: true, PinMachine: c.pin}, here); got != c.want {
			t.Errorf("%s: run here = %v, want %v", c.name, got, c.want)
		}
	}
}

// The checkout is no stand-in for a GPU machine or for the isolation a job
// asks for: with no coordinator such a job doesn't run, and says why. What
// a person sent to the checkout with --here still runs there.
func TestNoGPUOrIsolatedJobRunsInPlace(t *testing.T) {
	_, unreachable := coord.NewClient(t.TempDir()).Submit(context.Background(), model.Job{Command: "true"})
	image := &model.Container{Source: "Dockerfile"}
	for name, c := range map[string]struct {
		job  model.Job
		want bool
	}{
		"portable":             {model.Job{}, true},
		"with an image":        {model.Job{Container: image}, true},
		"native":               {model.Job{Isolation: "native"}, true},
		"--feature cuda":       {model.Job{Needs: model.Needs{Features: []string{"cuda"}}}, false},
		"--feature metal":      {model.Job{Needs: model.Needs{Features: []string{"metal"}}}, false},
		"--gpu-mem":            {model.Job{Needs: model.Needs{GPUMemMB: 4096}}, false},
		"a GPU devcontainer":   {model.Job{Container: &model.Container{GPU: true}}, false},
		"--here --gpu-mem":     {model.Job{Here: true, Needs: model.Needs{GPUMemMB: 4096}}, true},
		"--isolation isolated": {model.Job{Isolation: "isolated"}, false},
		"--isolation sandbox":  {model.Job{Isolation: "sandbox"}, false},
		"--feature mxc":        {model.Job{Needs: model.Needs{Features: []string{"mxc"}}}, false},
		"--feature macos-vm":   {model.Job{Needs: model.Needs{Features: []string{"macos-vm"}}}, false},
	} {
		if got := runHereWithoutCoordinator(unreachable, c.job, nil); got != c.want {
			t.Errorf("%s: run here = %v, want %v", name, got, c.want)
		}
	}

	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=a", "-c", "user.email=a@example.com", "commit", "-q", "--allow-empty", "-m", "a"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git: %v: %s", err, out)
		}
	}
	write := func(name, text string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ran := filepath.Join(dir, "ran")
	run := func(args ...string) (string, int) {
		_ = os.Remove(ran)
		_, errOut, code := runTakt(t, shortStateDir(t), append(append([]string{"run", "--cwd", dir}, args...), "--", "touch", ran)...)
		return errOut, code
	}
	write("Dockerfile", "FROM scratch\n")
	if errOut, code := run(); code != 0 || !strings.Contains(errOut, "so this job runs here, outside its project image.") {
		t.Errorf("with an image: exit %d: %s", code, errOut)
	} else if _, err := os.Stat(ran); err != nil {
		t.Error("it said it ran, and didn't")
	}
	for flag, why := range map[string]string{"--gpu-mem=4096": "this job uses a GPU", "--isolation=sandbox": "this job asks for isolation"} {
		errOut, code := run(flag)
		if _, err := os.Stat(ran); err == nil || code != exitUnreachable || !strings.Contains(errOut, why) {
			t.Errorf("%s: exit %d, ran %v: %s", flag, code, err == nil, errOut)
		}
	}
	// A devcontainer that requires a GPU, with no flag.
	write(".devcontainer/devcontainer.json", `{"image": "webapp", "hostRequirements": {"gpu": true}}`)
	if errOut, code := run(); code != exitUnreachable || !strings.Contains(errOut, "this job uses a GPU") {
		t.Errorf("a GPU devcontainer: exit %d: %s", code, errOut)
	}
}

// With the coordinator off, takt run printed the dial errors, an internal
// URL, the same address twice and "mem=0MB". It says one line: which
// coordinator, once, and a memory cap only when there is one; -v adds the
// details. Doctor names it too.
func TestRunsHereLineNamesTheCoordinatorOnce(t *testing.T) {
	cfg := link.WorkerConfig{URL: "https://127.0.0.1:1", URLs: []string{"https://127.0.0.1:1", "https://127.0.0.1:1"},
		Token: "t", Pin: "sha256//x", Name: "w", Coordinator: "fresh-debian"}
	_, err := coord.NewRemoteClient(cfg).Submit(context.Background(), model.Job{Command: "true"})
	if !coord.Unreachable(err) {
		t.Fatalf("no coordinator listening: %v", err)
	}
	line := runsHereLine(err, 0, false, false)
	if line != "takt: the coordinator (fresh-debian, 127.0.0.1) doesn't answer, so this job runs here." {
		t.Fatalf("%q", line)
	}
	if line = runsHereLine(err, 2048, false, false); !strings.HasSuffix(line, "runs here, under a 2 GB memory cap.") {
		t.Fatalf("with a cap: %q", line)
	}
	if line = runsHereLine(err, 2048, true, false); !strings.HasSuffix(line, "runs here, outside its project image, under a 2 GB memory cap.") {
		t.Fatalf("with an image: %q", line)
	}
	if line = runsHereLine(err, 0, false, true); !strings.Contains(line, "\ntakt: connect to takt coordinator") || strings.Contains(line, "https://127.0.0.1:1, https://127.0.0.1:1") {
		t.Fatalf("verbose: %q", line)
	}
	if got := noAnswerMessage(err); got != "The coordinator (fresh-debian, 127.0.0.1) doesn't answer." {
		t.Fatalf("doctor: %q", got)
	}
	// Reached by a name of its own: the name once.
	cfg.URL, cfg.URLs = "https://fresh-debian.invalid:1", nil
	_, err = coord.NewRemoteClient(cfg).Submit(context.Background(), model.Job{Command: "true"})
	if got := noAnswerMessage(err); got != "The coordinator (fresh-debian.invalid) doesn't answer." {
		t.Fatalf("by its own name: %q", got)
	}
	_, err = coord.NewClient(t.TempDir()).Submit(context.Background(), model.Job{Command: "true"})
	if got := noAnswerMessage(err); got != "The coordinator on this machine doesn't answer." {
		t.Fatalf("on this machine: %q", got)
	}
}

// Two takt run of the same second, without a coordinator, are two jobs: the
// time limit of one ended the other as well while they shared a name.
func TestJobsWithoutACoordinatorHaveNamesOfTheirOwn(t *testing.T) {
	now := time.Now()
	a, b := localJobID(now), localJobID(now)
	if a == b {
		t.Errorf("both are %s", a)
	}
	if want := fmt.Sprintf("local-%d-", now.Unix()); !strings.HasPrefix(a, want) || !strings.HasPrefix(b, want) {
		t.Errorf("%s and %s, want %s...", a, b, want)
	}
}
