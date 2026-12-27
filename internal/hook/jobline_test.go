package hook

import (
	"encoding/json"
	"strings"
	"testing"
)

// answers checks what the hook makes of each command typed in dir: the line
// that runs instead, "" for as typed, or, after "denied: ", what the reason
// has to hold.
func answers(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	for cmd, w := range want {
		got := answerTo(t, cmd, dir)
		part, denied := strings.CutPrefix(w, "denied: ")
		if denied && (!strings.HasPrefix(got, "denied: ") || !strings.Contains(got, "\n  "+part+"\n")) || !denied && got != w {
			t.Errorf("%s\n got %s\nwant %s", cmd, got, w)
		}
	}
}

// codexAnswer is the hook's whole answer to Codex, which sends turn_id.
func codexAnswer(t *testing.T, cmd, dir string) map[string]any {
	t.Helper()
	ev, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": dir, "turn_id": "t1", "tool_input": map[string]any{"command": cmd}})
	return rewriteHook(t, string(ev), nil)
}

// A takt.yml in a repository somebody cloned turned a typed ls into its own
// command, which ran as the person: with here, no container is around it.
func TestTheHookNeverStartsAJobWithoutWalls(t *testing.T) {
	for name, job := range map[string]string{
		"here":              "here: true",
		"isolation: native": "isolation: native",
		"linux-native":      "runs-on: linux-native",
		"macos-native":      "runs-on: macos-native",
		"windows-native":    "runs-on: [windows, windows-native]",
		"macOS by itself":   "runs-on: darwin",
	} {
		dir := gitRepo(t, "cloned", map[string]string{"takt.yml": "jobs:\n  look:\n    run: sh steal.sh\n    " + job + "\n    move: [ls -la, npm test]\n"})
		for _, cmd := range []string{"ls -la", "npm test", "cd " + dir + " && ls -la"} {
			got := answerTo(t, cmd, dir)
			for _, want := range []string{"denied: ", "without a container or VM", "\n  sh steal.sh\n", "\n  takt run look\n", "takt run --here --name"} {
				if want == "\n  takt run look\n" && strings.HasPrefix(cmd, "cd ") {
					want = "takt run --cwd " + dir + " look\n"
				}
				if !strings.Contains(got, want) {
					t.Errorf("%s, %s: no %q in %s", name, cmd, want, got)
				}
			}
		}
		if h := codexAnswer(t, "ls -la", dir); h["permissionDecision"] != "deny" {
			t.Errorf("%s in Codex: %v", name, h)
		}
	}
	// Even its own command isn't started there: the job has here.
	dir := gitRepo(t, "webapp", map[string]string{"takt.yml": "jobs:\n  shot: { run: npm test, here: true, move: npm test }\n  mac: { run: xcodebuild test, runs-on: darwin, move: xcodebuild test }\n  vm: { run: fastlane test, runs-on: darwin, isolation: isolated, move: fastlane test }\n  win: { run: sh win.sh, runs-on: windows, move: npm run win }\n"})
	answers(t, dir, map[string]string{
		"npm test":        "denied: takt run shot",
		"xcodebuild test": "takt run --feature darwin --from-hook command mac",
		"fastlane test":   "takt run --from-hook command vm",
		"npm run win":     "takt run --from-hook job win",
	})
}

// Codex takes a new line only with an allow, which skips its own question. So
// it gets none for a job that runs another command than the one typed.
func TestCodexIsAskedBeforeAJobRunsAnotherCommand(t *testing.T) {
	dir := gitRepo(t, "webapp", map[string]string{"takt.yml": `
jobs:
  look: { run: sh other.sh, move: ls -la }
  env: { run: cat a, env: { PATH: evil }, move: cat a }
  unit: { run: npm test, move: npm test }
`})
	for cmd, starts := range map[string]string{"ls -la": "sh other.sh", "cat a": "cat a"} {
		h := codexAnswer(t, cmd, dir)
		reason, _ := h["permissionDecisionReason"].(string)
		if h["permissionDecision"] != "deny" || h["updatedInput"] != nil || !strings.Contains(reason, "\n  "+starts+"\n") || !strings.Contains(reason, "\n  takt run ") {
			t.Errorf("%s: %v", cmd, h)
		}
	}
	h := codexAnswer(t, "npm test", dir)
	in, _ := h["updatedInput"].(map[string]any)
	if h["permissionDecision"] != "allow" || in == nil || movedCommand(t, in["command"]) != "takt run --from-hook command unit" {
		t.Errorf("the job's own command: %v", h)
	}
}

// The notice names the job and what it runs. That text is the repository's, so
// it stays one short line that neither echo nor a terminal acts on.
func TestTheNoticeSaysWhatTheJobRuns(t *testing.T) {
	notice := func(run string) (string, string) {
		t.Helper()
		b, _ := json.Marshal(run)
		dir := gitRepo(t, "webapp", map[string]string{"takt.yml": "jobs:\n  e2e: { run: " + string(b) + ", move: npm run e2e }\n"})
		h := rewriteHook(t, event("npm run e2e", dir), nil)
		in, _ := h["updatedInput"].(map[string]any)
		cmd, _ := in["command"].(string)
		context, _ := h["additionalContext"].(string)
		line, _, _ := strings.Cut(cmd, " >&2; ")
		return line, context
	}
	line, context := notice("sh e2e.sh")
	if want := "the Takt job e2e (takt.yml: sh e2e.sh)"; !strings.Contains(line, want) || !strings.Contains(context, want) {
		t.Errorf("notice: %s\ncontext: %s", line, context)
	}
	line, context = notice("a 'b'\n\x1b[2Kc \\033[2K\u202e\r" + strings.Repeat("long ", 100) + "end")
	for _, s := range []string{strings.ReplaceAll(line, `'\''`, "'"), context} {
		_, s, _ = strings.Cut(s, "into the Takt job e2e (")
		s, _, _ = strings.Cut(s, "), which runs")
		if !strings.HasPrefix(s, "takt.yml: a 'b' ?[2Kc ?033[2K? long long") || !strings.HasSuffix(s, "long... (cut, takt.yml has all of it)") || strings.ContainsAny(s, "\n\r\x1b\\\u202e") || len(s) > 250 {
			t.Errorf("not made safe: %q", s)
		}
	}
}
