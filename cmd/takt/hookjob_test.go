package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"takt.now/takt/internal/hook"
	"takt.now/takt/internal/model"
)

// The line the hook writes for a job's command reaches the coordinator as
// that job, with what takt.yml says it needs. A move Takt can't use is named,
// and stops neither that job nor another command.
func TestTheHooksLineIsTheNamedJob(t *testing.T) {
	var sent model.Job
	stateDir := answering(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/submit" {
			_, _ = io.WriteString(w, "[]")
			return
		}
		sent = model.Job{}
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Error(err)
		}
		http.Error(w, "got it", http.StatusBadRequest)
	})
	dir := t.TempDir()
	write := func(yml string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "takt.yml"), []byte(yml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	// here: the snapshot isn't what this is about.
	const job = "jobs:\n  train:\n    run: python train.py --config short.yaml\n    here: true\n    runs-on: cuda\n    gpu-mem: 8G\n    timeout: 90m\n    artifacts: out/\n    move: "
	write(job + "npm run train\n")

	event, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": dir, "tool_input": map[string]any{"command": "npm run train"}})
	var out bytes.Buffer
	hook.PreTool(bytes.NewReader(event), &out, func(string) string { return "" })
	var answer struct {
		HookSpecificOutput struct {
			UpdatedInput struct {
				Command string `json:"command"`
			} `json:"updatedInput"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &answer); err != nil {
		t.Fatalf("%v: %q", err, out.String())
	}
	_, line, _ := strings.Cut(answer.HookSpecificOutput.UpdatedInput.Command, " >&2; ")
	words := strings.Fields(line)
	if len(words) == 0 || words[0] != "takt" {
		t.Fatalf("the hook's line: %q", line)
	}
	_, errOut, _ := runTaktIn(t, dir, stateDir, words[1:]...)
	if sent.NamedJob != "train" || sent.Command != "python train.py --config short.yaml" || sent.Kind != "train" ||
		!slices.Contains(sent.Needs.Features, "cuda") || sent.Needs.GPUMemMB != 8192 || sent.TimeoutSec != 5400 || !slices.Equal(sent.Artifacts, []string{"out/"}) {
		t.Errorf("%s sent %+v\n%s", line, sent, errOut)
	}

	write(job + "npm run *\n")
	if _, errOut, _ = runTaktIn(t, dir, stateDir, "run", "train"); sent.NamedJob != "train" {
		t.Errorf("with a move it can't use, takt run train sent %+v\n%s", sent, errOut)
	}
	if _, errOut, _ = runTaktIn(t, dir, stateDir, "run", "--here", "--", "npm", "test"); !strings.Contains(sent.Command, "npm") {
		t.Errorf("and npm test %+v\n%s", sent, errOut)
	}
	said := false
	_, checks := projectChecks(dir)
	for _, c := range checks {
		said = said || c.Status == checkWarning && strings.Contains(c.Message, "takt.yml:9: jobs.train.move: ") && strings.Contains(c.Message, "wildcard")
	}
	if !said {
		t.Errorf("takt doctor doesn't name it: %+v", checks)
	}
}
