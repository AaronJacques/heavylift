//go:build !windows

package simfleet

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/hook"
)

// A private key in a new file stops a job however it is sent: by hand, by its
// name in takt.yml, with --detach, by the agents' hook or by the MCP server.
// With --here nothing travels, so the job runs.
func TestAPrivateKeyStopsEveryWayIn(t *testing.T) {
	f := Start(t, WinPC(), Laptop())
	dir, err := f.Project("laptop", "webapp")
	must(t, err)
	body := make([]byte, 96)
	_, _ = rand.Read(body)
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: body})
	line := strings.Split(string(key), "\n")[1]
	must(t, os.WriteFile(filepath.Join(dir, "notes.txt"), key, 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "takt.yml"), []byte("jobs:\n  unit:\n    run: echo ran unit\n    move: make test\n"), 0o600))

	run := func(cmd *exec.Cmd, stdin string) (string, error) {
		t.Helper()
		var said bytes.Buffer
		cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, strings.NewReader(stdin), &said, &said
		must(t, cmd.Start())
		stop := time.AfterFunc(patience, func() { _ = cmd.Process.Kill() })
		defer stop.Stop()
		err := cmd.Wait()
		return said.String(), err
	}
	takt := func(args ...string) *exec.Cmd { return f.CLI("laptop", args...) }
	// typed is command as an agent's shell gets it from the hook.
	typed := func(command string) *exec.Cmd {
		t.Helper()
		event, err := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": dir, "tool_input": map[string]any{"command": command}})
		must(t, err)
		var out bytes.Buffer
		hook.PreTool(bytes.NewReader(event), &out, func(string) string { return "" })
		var answer struct {
			HookSpecificOutput struct {
				UpdatedInput struct {
					Command string `json:"command"`
				} `json:"updatedInput"`
			} `json:"hookSpecificOutput"`
		}
		must(t, json.Unmarshal(out.Bytes(), &answer))
		line := answer.HookSpecificOutput.UpdatedInput.Command
		if !strings.Contains(line, "takt run ") {
			t.Fatalf("%s: the hook writes %q", command, line)
		}
		cmd := exec.Command("/bin/sh", "-c", line)
		cmd.Env = takt().Env
		return cmd
	}
	refused := func(way, said string) {
		t.Helper()
		if !strings.Contains(said, "nothing was sent and no job starts: a private key is in notes.txt") || strings.Contains("\n"+said, "\nran ") || strings.Contains(said, line) {
			t.Errorf("%s: the submitter reads\n%s", way, said)
		}
	}
	for way, cmd := range map[string]*exec.Cmd{
		"run":                 takt("run", "--", "echo ran it"),
		"by name":             takt("run", "unit"),
		"--detach":            takt("run", "--detach", "-q", "--", "echo ran it"),
		"a typed command":     typed("cargo test"),
		"one that is a job's": typed("make test"),
	} {
		said, err := run(cmd, "")
		if err == nil {
			t.Errorf("%s: exit 0", way)
		}
		refused(way, said)
	}
	ask, err := json.Marshal(map[string]any{"input": map[string]any{"command": "echo ran it", "work_dir": dir}, "requester": "test"})
	must(t, err)
	said, _ := run(takt("mcp-submit"), string(ask))
	refused("mcp", said)

	if said, err := run(takt("run", "--here", "--", "echo ran it"), ""); err != nil || !strings.Contains(said, "ran it") {
		t.Errorf("--here: %v\n%s", err, said)
	}
	for _, machine := range []string{"", "win-pc"} {
		if found := holds(t, computerDir(f.cfg.Dir, machine), line); len(found) > 0 {
			t.Errorf("found in %v", found)
		}
	}
	if found := holds(t, dir, line); len(found) != 1 {
		t.Errorf("the key is in %v, want its file alone", found)
	}
}
