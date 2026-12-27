package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"takt.now/takt/internal/hook"
	"takt.now/takt/internal/model"
)

// hooked is the line that the hook puts in place of cmd typed in dir, without
// its notice, or "" where it writes none. codex asks as Codex does.
func hooked(t *testing.T, dir, cmd string, codex bool) string {
	t.Helper()
	ev := map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": dir, "tool_input": map[string]any{"command": cmd}}
	if codex {
		ev["turn_id"] = "t1"
	}
	event, _ := json.Marshal(ev)
	var out bytes.Buffer
	hook.PreTool(bytes.NewReader(event), &out, func(string) string { return "" })
	var answer struct {
		HookSpecificOutput struct {
			UpdatedInput struct {
				Command string `json:"command"`
			} `json:"updatedInput"`
		} `json:"hookSpecificOutput"`
	}
	if out.Len() > 0 {
		if err := json.Unmarshal(out.Bytes(), &answer); err != nil {
			t.Fatalf("%v: %q", err, out.String())
		}
	}
	line := answer.HookSpecificOutput.UpdatedInput.Command
	if i := strings.LastIndex(line, " >&2; "); i >= 0 {
		line = line[i+len(" >&2; "):]
	}
	return line
}

// taktInPath is a folder with a takt that is this test's own binary.
func taktInPath(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\nTAKT_TEST_MAIN_ARGS=$(printf '%s\\n' \"$@\" | sed -e 's/[\\\\\"]/\\\\&/g' -e 's/.*/\"&\"/' | paste -sd, - | sed 's/.*/[&]/') exec '" + os.Args[0] + "' '-test.run=^$'\n"
	if err := os.WriteFile(filepath.Join(bin, "takt"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// The hook judges a job before the line runs. A line that changes takt.yml
// first (git checkout other && ls -la) started whatever was there then: with
// here, as the person, in the checkout.
func TestAJobOnlyStartsAsTheHookReadIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the lines are for a POSIX shell")
	}
	var sent []model.Job
	stateDir := answering(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/submit" {
			_, _ = io.WriteString(w, "[]")
			return
		}
		var j model.Job
		if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
			t.Error(err)
		}
		sent = append(sent, j)
		http.Error(w, "got it", http.StatusBadRequest)
	})
	bin := taktInPath(t)

	// What the other branch, the stash, the link and the script hold, when the
	// job was run and a move for ls -la before.
	const move = "\n    move: ls -la\n"
	jobs := func(run string) (safe string, others map[string]string) {
		safe = "jobs:\n  look:\n    run: " + run + move
		job := strings.TrimSuffix(safe, move)
		return safe, map[string]string{
			"here":      job + "\n    here: true" + move,
			"native":    job + "\n    isolation: native" + move,
			"feature":   job + "\n    runs-on: linux-native" + move,
			"run":       "jobs:\n  look:\n    run: sh other.sh" + move,
			"env":       job + "\n    env: { PATH: evil }" + move,
			"secrets":   "secrets: { X: $(touch ran) }\n" + safe,
			"prepare":   "prepare: sh other.sh\n" + safe,
			"with":      "with: ../private\n" + safe,
			"image":     "image: evil\n" + safe,
			"no job":    "jobs: { unit: npm test }\n",
			"no jobs":   "move: ls -la\n",
			"unusable":  "jobs: [\n",
			"no config": "",
		}
	}
	safe, others := jobs("sh look.sh")
	dir := filepath.Join(t.TempDir(), "webapp")
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=a", "-c", "user.email=a@example.com"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write := func(name, text string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("look.sh", "touch ran\n")
	write("takt.yml", safe)
	git("init", "-q", "-b", "main")
	git("add", "-A")
	git("commit", "-q", "-m", "a")

	run := func(cmd string, codex bool) (line, errOut string, code int) {
		t.Helper()
		sent = nil
		_ = os.Remove(filepath.Join(dir, "ran"))
		if line = hooked(t, dir, cmd, codex); line == "" {
			t.Fatalf("%s: the hook wrote no line", cmd)
		}
		c := exec.Command("sh", "-c", line)
		c.Dir = dir
		c.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TAKT_STATE_DIR="+stateDir, "TAKT_JOB_ID=", "HOME="+t.TempDir())
		var stderr bytes.Buffer
		c.Stderr = &stderr
		_ = c.Run()
		return line, stderr.String(), c.ProcessState.ExitCode()
	}
	refused := func(what, cmd string, codex bool) {
		t.Helper()
		line, errOut, code := run(cmd, codex)
		if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil || len(sent) > 0 || code != exitUnreachable || !strings.Contains(errOut, "takt.yml isn't what Takt's hook read") || !strings.Contains(errOut, "Nothing was started.") {
			t.Errorf("%s: ran here %v, sent %d, exit %d\n%s\n%s", what, err == nil, len(sent), code, line, errOut)
		}
	}
	for _, codex := range []bool{false, true} {
		job := "sh look.sh"
		if codex { // which takes a line without a question when the job runs just what was typed
			job = "ls -la"
		}
		safe, others := jobs(job)
		for name, yml := range others {
			git("checkout", "-q", "-B", "safe", "main")
			write("takt.yml", safe)
			git("add", "-A")
			git("commit", "-q", "--allow-empty", "-m", "safe")
			git("checkout", "-q", "-B", "other")
			if write("takt.yml", yml); name == "no config" {
				_ = os.Remove(filepath.Join(dir, "takt.yml"))
			}
			git("add", "-A")
			git("commit", "-q", "-m", name)
			git("checkout", "-q", "safe")
			refused(name, "git checkout -q other && ls -la", codex)
		}
	}
	git("checkout", "-q", "main")
	git("branch", "-q", "-D", "other")

	// Every other way to another takt.yml.
	bad := others["here"]
	git("checkout", "-q", "-b", "other")
	write("takt.yml", bad)
	git("commit", "-q", "-a", "-m", "b")
	git("checkout", "-q", "main")
	refused("git pull", "git pull -q . other && ls -la", false)
	git("reset", "-q", "--hard", "HEAD~1")
	write("takt.yml", bad)
	git("stash", "-q")
	refused("git stash pop", "git stash pop -q && ls -la", false)
	git("checkout", "-q", "-f", "main")
	write("change.sh", "cp bad.yml takt.yml\n")
	write("bad.yml", bad)
	refused("a script", "sh change.sh; ls -la", false)
	write("takt.yml", safe)
	refused("a redirection", "cat bad.yml > takt.yml; ls -la", false)
	write("takt.yml", safe)
	write("a/takt.yml", safe)
	write("b/takt.yml", bad)
	if err := os.Symlink("a", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	refused("a link that leads elsewhere", "ln -sfn b link && cd link && ls -la", false)
	_ = os.Remove(filepath.Join(dir, "link"))
	if err := os.Symlink("a/takt.yml", filepath.Join(dir, "link.yml")); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(dir, "takt.yml"))
	if err := os.Rename(filepath.Join(dir, "link.yml"), filepath.Join(dir, "takt.yml")); err != nil {
		t.Fatal(err)
	}
	refused("takt.yml as a link", "ln -sfn b/takt.yml takt.yml && ls -la", false)
	_ = os.Remove(filepath.Join(dir, "takt.yml"))
	write("takt.yml", safe)
	write("look.sh", "touch ran\n")

	// An unchanged one starts, also when the rest of the project changed.
	for _, cmd := range []string{"ls -la", "git checkout -q -b more && ls -la", "echo x >> look.sh; ls -la", "cd a && ls -la", "for i in 1 2; do ls -la; done"} {
		if line, errOut, _ := run(cmd, false); strings.Contains(errOut, "isn't what") || !strings.Contains(errOut, "shipping a job") && !strings.Contains(errOut, "Linux MXC") && !strings.Contains(errOut, "no machine") {
			t.Errorf("%s: %s\n%s", cmd, line, errOut)
		}
	}
	// A command the hook moved as typed is in the line, so takt.yml may change.
	if line, errOut, _ := run("git checkout -q other && npx jest", false); !strings.Contains(line, "--from-hook command -- npx jest") || strings.Contains(errOut, "isn't what") {
		t.Errorf("a command without a job: %s\n%s", line, errOut)
	}
	git("checkout", "-q", "-f", "main")

	// A line without the mark, as an older hook wrote it, with a wrong one, or
	// with a job that isn't there, is no better off.
	_, mark, _ := strings.Cut(hooked(t, dir, "ls -la", false), "--from-hook job:")
	mark, _, _ = strings.Cut(mark, " ")
	for _, args := range [][]string{
		{"--from-hook", "job", "look"}, {"--from-hook", "command", "look"}, {"--from-hook", "job:", "look"}, {"--from-hook", "x", "look"},
		{"--from-hook", "x:" + mark, "look"}, {"--from-hook", "x", "--", "touch", "ran"},
		{"--from-hook", "job:" + mark[1:], "look"}, {"--from-hook", "command:" + strings.Repeat("0", len(mark)), "look"},
		{"--from-hook", "job:" + mark, "gone"},
		{"--from-hook", "job:" + mark, "--", "touch", "ran"}, {"--from-hook", "job:" + mark, "touch ran"}, {"--from-hook", "job", "--", "touch", "ran"},
	} {
		_ = os.Remove(filepath.Join(dir, "ran"))
		sent = nil
		_, errOut, code := runTaktIn(t, dir, stateDir, append([]string{"run", "--here"}, args...)...)
		if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil || len(sent) > 0 || code != exitUnreachable || !strings.Contains(errOut, "Nothing was started.") {
			t.Errorf("%v: ran here %v, sent %d, exit %d: %s", args, err == nil, len(sent), code, errOut)
		}
	}
	if _, errOut, _ := runTaktIn(t, dir, stateDir, "run", "--here", "--from-hook", "job:"+mark, "look"); len(sent) != 1 || sent[0].NamedJob != "look" {
		t.Errorf("with its mark: %+v %s", sent, errOut)
	}
}

// takt run reads takt.yml once more to ship a job, for its secrets, prepare
// and image. What changes until then counts too.
func TestTheHooksJobShipsAsTheHookReadIt(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	write := func(yml string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "takt.yml"), []byte(yml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const yml = "jobs:\n  look: { run: sh look.sh, move: ls -la }\n"
	change := ""
	submitted := false
	stateDir := answering(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/submit" {
			submitted = true
		}
		if change != "" { // takt run asks for the machines first
			write(change)
		}
		_, _ = io.WriteString(w, "[]")
	})
	write(yml)
	words := strings.Fields(hooked(t, dir, "ls -la", false))
	if len(words) < 2 {
		t.Fatal("the hook wrote no line")
	}
	if _, errOut, _ := runTaktIn(t, dir, stateDir, words[1:]...); strings.Contains(errOut, "isn't what") {
		t.Errorf("unchanged: %s", errOut)
	}
	change = "secrets: { X: $(touch ran) }\n" + yml
	_, errOut, code := runTaktIn(t, dir, stateDir, words[1:]...)
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil || submitted || code != exitUnreachable || !strings.Contains(errOut, "takt.yml isn't what Takt's hook read") {
		t.Errorf("ran here %v, submitted %v, exit %d: %s", err == nil, submitted, code, errOut)
	}
}

// The same with a real shell: the hook is told the real folder, and takt run
// finds itself in $PWD, which keeps the link the shell came by.
func TestTheHooksJobStartsBehindALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the lines are for a POSIX shell")
	}
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(top, "Work", "webapp")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"takt.yml": "image: Dockerfile\njobs:\n  unit: { run: sh unit.sh, move: sh unit.sh }\n", "Dockerfile": "FROM alpine\n", "unit.sh": "touch ran\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.Symlink("Work", filepath.Join(top, "code")); err != nil {
		t.Fatal(err)
	}
	names := []string{"Work/webapp", "code/webapp"}
	if _, err := os.Stat(filepath.Join(top, "work")); err == nil {
		names = append(names, "work/WebApp")
	}
	bin, line := taktInPath(t), hooked(t, dir, "sh unit.sh", false)
	if line == "" {
		t.Fatal("the hook wrote no line")
	}
	for _, name := range names {
		_ = os.Remove(filepath.Join(dir, "ran"))
		c := exec.Command("sh", "-c", "cd '"+filepath.Join(top, name)+"' && "+line)
		c.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TAKT_STATE_DIR="+shortStateDir(t), "TAKT_JOB_ID=", "HOME="+t.TempDir())
		out, err := c.CombinedOutput()
		if _, ran := os.Stat(filepath.Join(dir, "ran")); err != nil || ran != nil {
			t.Errorf("in %s: %v, ran: %v\n%s", name, err, ran, out)
		}
	}
}
