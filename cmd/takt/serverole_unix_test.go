//go:build !windows

package main

import (
	"bytes"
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
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

// serveTakt starts takt serve with args and more environment, its state in
// stateDir, and returns what stops it as its service manager does. It ends by
// itself after a minute.
func serveTakt(t *testing.T, stateDir string, env []string, args ...string) (cmd *exec.Cmd, stop func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	a, _ := json.Marshal(append([]string{"serve"}, args...))
	cmd = exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	home := t.TempDir()
	cmd.Dir = home
	cmd.Env = append(append(os.Environ(), "TAKT_TEST_MAIN_ARGS="+string(a), "TAKT_STATE_DIR="+stateDir, "TAKT_CACHE_DIR="+filepath.Join(home, "cache"),
		"HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "XDG_STATE_HOME="+filepath.Join(home, ".state"),
		"XDG_CACHE_HOME="+filepath.Join(home, ".cache"), "TAKT_NO_ADVERTISE=1", "TAKT_LINK_HOSTS=127.0.0.1"), env...)
	var said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &said, &said
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // after stop, which waits for it
		if t.Failed() {
			t.Logf("takt serve %s:\n%s", strings.Join(args, " "), &said)
		}
	})
	stop = func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
		cancel()
	}
	t.Cleanup(stop)
	return cmd, stop
}

func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %s", what)
		}
	}
}

// takt serve on a machine that became a coordinator only forgets the worker
// it had, and keeps a Mac awake with caffeinate for as long as it runs.
func TestServeOnACoordinatorOnlyMachine(t *testing.T) {
	state := shortStateDir(t)
	client := coord.NewClient(state)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	listed := func() string {
		st, err := client.Status(ctx)
		if err != nil {
			return err.Error()
		}
		var names []string
		for _, m := range st.Machines {
			names = append(names, m.Name)
		}
		return strings.Join(names, " ")
	}

	_, stop := serveTakt(t, state, nil, "--web", "", "--link", "127.0.0.1:0")
	var cfg link.WorkerConfig
	within(t, "join of its own worker", func() (ok bool) {
		var err error
		cfg, err = client.JoinSelf(ctx, "old-worker")
		return err == nil
	})
	linked, unlink := context.WithCancel(ctx)
	go func() {
		_ = link.Serve(linked, cfg, link.Hello{Machine: cfg.Name, Version: model.BuildVersion}, http.NotFoundHandler(), t.Logf)
	}()
	within(t, "worker of its own", func() bool { return listed() == "old-worker" })
	unlink()
	stop()

	marker, bin := filepath.Join(t.TempDir(), "system.json"), t.TempDir()
	sys, _ := json.Marshal(paths.System{Account: "takt", Home: state, State: state, Cache: filepath.Join(bin, "cache"), Bin: bin, Role: paths.RoleCoordinator})
	if err := os.WriteFile(marker, sys, 0o600); err != nil {
		t.Fatal(err)
	}
	said := filepath.Join(bin, "said")
	if err := os.WriteFile(filepath.Join(bin, "caffeinate"), []byte("#!/bin/sh\necho \"$PPID: $*\" >'"+said+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// As its LaunchDaemon starts it: the install says where its state is.
	serve, _ := serveTakt(t, state, []string{"TAKT_STATE_DIR=", "TAKT_CACHE_DIR=", "TAKT_SYSTEM_MARKER=" + marker, "PATH=" + bin + ":" + os.Getenv("PATH")}, "--web", "", "--link", "127.0.0.1:0", "--link-peers", "local")
	within(t, "coordinator", func() bool { return !strings.Contains(listed(), "coordinator") })
	if now := listed(); now != "" {
		t.Errorf("it still lists %s", now)
	}
	pid := serve.Process.Pid
	within(t, "hold on sleep", func() bool {
		raw, _ := os.ReadFile(said)
		return strings.TrimSpace(string(raw)) == fmt.Sprintf("%d: -i -w %d", pid, pid)
	})
}

// takt serve reads --link-peers: one that is neither any nor local ends it,
// before it lets anyone in.
func TestServeRefusesUnknownLinkPeers(t *testing.T) {
	cmd, _ := serveTakt(t, shortStateDir(t), nil, "--web", "", "--link", "127.0.0.1:0", "--link-peers", "friends")
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 2 {
		t.Errorf("it ended with %v, want exit status 2", err)
	}
}

// takt status and takt doctor say which of the coordinator's ports something
// else has.
func TestStatusAndDoctorSayABusyPort(t *testing.T) {
	var ports [2]string
	for i := range ports {
		busy, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer busy.Close()
		ports[i] = busy.Addr().String()
	}
	state := shortStateDir(t)
	serveTakt(t, state, nil, "--web", ports[0], "--link", ports[1])
	client := coord.NewClient(state)
	within(t, "word of both ports", func() bool {
		st, err := client.Status(context.Background())
		return err == nil && strings.Contains(st.WebProblem, ports[0]) && strings.Contains(st.LinkProblem, ports[1])
	})
	out, _, _ := runTakt(t, state, "status")
	if !strings.Contains(out, "The dashboard isn't up (listen tcp "+ports[0]) || !strings.Contains(out, "No other machine reaches the coordinator (listen tcp "+ports[1]) {
		t.Errorf("takt status:\n%s", out)
	}
	found := map[string]string{}
	for _, c := range machineChecks(state) {
		found[c.Name] = c.Status + " " + c.Message
	}
	if c := found["dashboard port"]; !strings.HasPrefix(c, checkWarning) || !strings.Contains(c, ports[0]) {
		t.Errorf("takt doctor on the dashboard: %q", c)
	}
	if c := found["coordinator port"]; !strings.HasPrefix(c, checkProblem) || !strings.Contains(c, ports[1]) {
		t.Errorf("takt doctor on the workers' port: %q", c)
	}
}
