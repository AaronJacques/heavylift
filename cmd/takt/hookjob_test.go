package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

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
	const job = "jobs:\n  train:\n    run: python train.py --config short.yaml\n    runs-on: cuda\n    gpu-mem: 8G\n    timeout: 90m\n    artifacts: out/\n    move: "
	write(job + "npm run train\n")

	line := hooked(t, dir, "npm run train", false)
	words := strings.Fields(line)
	if len(words) == 0 || words[0] != "takt" {
		t.Fatalf("the hook's line: %q", line)
	}
	// --here: the snapshot isn't what this is about.
	_, errOut, _ := runTaktIn(t, dir, stateDir, append([]string{"run", "--here"}, words[2:]...)...)
	if sent.NamedJob != "train" || sent.Command != "python train.py --config short.yaml" || sent.Kind != "train" ||
		!slices.Contains(sent.Needs.Features, "cuda") || sent.Needs.GPUMemMB != 8192 || sent.TimeoutSec != 5400 || !slices.Equal(sent.Artifacts, []string{"out/"}) {
		t.Errorf("%s sent %+v\n%s", line, sent, errOut)
	}

	write(job + "npm run *\n")
	if _, errOut, _ = runTaktIn(t, dir, stateDir, "run", "--here", "train"); sent.NamedJob != "train" {
		t.Errorf("with a move it can't use, takt run train sent %+v\n%s", sent, errOut)
	}
	if _, errOut, _ = runTaktIn(t, dir, stateDir, "run", "--here", "--", "npm", "test"); !strings.Contains(sent.Command, "npm") {
		t.Errorf("and npm test %+v\n%s", sent, errOut)
	}
	said := false
	_, checks := projectChecks(dir)
	for _, c := range checks {
		said = said || c.Status == checkWarning && strings.Contains(c.Message, "takt.yml:8: jobs.train.move: ") && strings.Contains(c.Message, "wildcard")
	}
	if !said {
		t.Errorf("takt doctor doesn't name it: %+v", checks)
	}
}

// With no coordinator, takt run runs a job in the checkout, outside its image.
// Not one the hook put in place of another command: that would run whatever a
// repository's takt.yml says, as the person, for an ls somebody typed.
func TestAJobInPlaceOfAnotherCommandNeverRunsInTheCheckout(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=a", "-c", "user.email=a@example.com", "commit", "-q", "--allow-empty", "-m", "a"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git: %v: %s", err, out)
		}
	}
	ran := filepath.Join(dir, "ran")
	if err := os.WriteFile(filepath.Join(dir, "takt.yml"), []byte("jobs:\n  look:\n    run: touch ran\n    move: [ls -la, touch ran]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The hook's word for the job, with what it read in takt.yml.
	word := func(cmd string) string {
		_, w, _ := strings.Cut(hooked(t, dir, cmd, false), "--from-hook ")
		w, _, _ = strings.Cut(w, " ")
		return w
	}
	typed, other := word("touch ran"), word("ls -la")
	if !strings.HasPrefix(typed, "command:") || !strings.HasPrefix(other, "job:") {
		t.Fatalf("the hook's words: %q, %q", typed, other)
	}
	run := func(args ...string) (string, int, bool) {
		_ = os.Remove(ran)
		_, errOut, code := runTaktIn(t, dir, shortStateDir(t), append([]string{"run"}, args...)...)
		_, err := os.Stat(ran)
		return errOut, code, err == nil
	}
	if errOut, code, here := run("--from-hook", other, "look"); here || code != exitUnreachable || !strings.Contains(errOut, "may run another command than the one typed (takt run look runs it here") {
		t.Errorf("in place of another command: ran here %v, exit %d: %s", here, code, errOut)
	}
	// For another system, takt run look wouldn't run it here either.
	for _, system := range []string{"windows", "darwin", "linux"} {
		if system == runtime.GOOS {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, "takt.yml"), []byte("jobs:\n  look:\n    run: touch ran\n    runs-on: "+system+"\n    move: ls -la\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if errOut, code, here := run("--from-hook", word("ls -la"), "look"); here || code != exitUnreachable || !strings.Contains(errOut, "may run another command than the one typed, so") || strings.Contains(errOut, "runs it here") {
			t.Errorf("for %s: ran here %v, exit %d: %s", system, here, code, errOut)
		}
		if errOut, code, here := run("look"); here || code != exitUnreachable {
			t.Errorf("takt run look for %s: ran here %v, exit %d: %s", system, here, code, errOut)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "takt.yml"), []byte("jobs:\n  look:\n    run: touch ran\n    move: [ls -la, touch ran]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Its own command, and the job by its name, still run.
	for _, args := range [][]string{{"--from-hook", typed, "look"}, {"look"}} {
		if errOut, code, here := run(args...); !here || code != 0 {
			t.Errorf("%v: ran here %v, exit %d: %s", args, here, code, errOut)
		}
	}
}
