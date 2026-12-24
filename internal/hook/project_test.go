package hook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cd ~/Code/takt && go test from a Chat with Work session was suggested
// as "chatwithwork: go test". The job is the project the line cd'd into,
// and that project's takt.yml local: decides what stays in the session.
func TestTheProjectIsWhereTheLineCdInto(t *testing.T) {
	root := t.TempDir()
	session := filepath.Join(root, "chatwithwork")
	other := filepath.Join(root, "takt")
	for _, d := range []string{session, other} {
		if err := os.MkdirAll(filepath.Join(d, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(other, "takt.yml"), []byte("local: go vet\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(session, "takt.yml"), []byte("local: go test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := runHook(t, event("cd "+other+" && go test ./...", session), nil)
	if !strings.Contains(out, `takt run --name \"takt: go test\" --cwd `+other+` -- go test ./...`) {
		t.Fatalf("named after the session: %s", out)
	}
	// Without a cd, the session's project and its local: as before.
	if out := runHook(t, event("go test ./...", session), nil); out != "" {
		t.Fatalf("the session's local: %s", out)
	}
	// A cd out of any repository keeps the session's name.
	plain := filepath.Join(root, "scratch")
	_ = os.MkdirAll(plain, 0o755)
	if out := runHook(t, event("cd "+plain+" && cargo test", session), nil); !strings.Contains(out, `chatwithwork: cargo test`) {
		t.Fatalf("outside a repository: %s", out)
	}
}

// answerTo is what the hook makes of cmd typed in dir: the line that runs
// instead, "denied: " and the reason, or "" when it runs as typed.
func answerTo(t *testing.T, cmd, dir string) string {
	t.Helper()
	h := rewriteHook(t, event(cmd, dir), nil)
	if reason, ok := h["permissionDecisionReason"].(string); ok {
		return "denied: " + reason
	}
	in, ok := h["updatedInput"].(map[string]any)
	if !ok {
		return ""
	}
	line, _ := movedCommand(t, in["command"]).(string)
	return line
}

// A command under a job's move becomes that job, with the needs and the
// artifacts takt.yml gives it, which the bare command would run without.
func TestAJobsOwnCommandRunsAsThatJob(t *testing.T) {
	dir := gitRepo(t, "webapp", map[string]string{
		"Dockerfile": "FROM alpine\n",
		"src/a.js":   "",
		"takt.yml": `
local: npm run test src/**
move: make e2e
jobs:
  unit: { run: npm test, move: [npm test, npm run test, npx vitest run] }
  e2e: { run: sh e2e.sh, move: [npm run test:e2e, ./bin/e2e, make e2e] }
  all: { run: make, move: make }
  train: { run: python train.py, runs-on: cuda, gpu-mem: 8G, move: python train.py }
`})
	for cmd, want := range map[string]string{
		"npm test":                             "takt run --from-hook command unit",
		"npm run test":                         "takt run --from-hook command unit",
		"npx vitest run":                       "takt run --from-hook command unit",
		"npm run test:e2e":                     "takt run --from-hook command e2e",
		"bin/e2e":                              "takt run --from-hook command e2e",
		"make e2e":                             "takt run --from-hook command e2e", // before move at the top
		"make":                                 "takt run --from-hook command all",
		"npm run lint; make":                   "npm run lint; takt run --from-hook command all",
		"npm run test:e2e &":                   "takt run --from-hook command e2e &",
		"time npm run test:e2e 2>&1 | tail -5": "time takt run --from-hook command e2e 2>&1 | tail -5",
		"nohup npm run test:e2e > e2e.log &":   "nohup takt run --from-hook command e2e > e2e.log &",
		"timeout 600 npm run test:e2e":         "takt run --from-hook command e2e",
		"CI=1 npm run test:e2e":                "CI=1 takt run --env CI --from-hook command e2e",
		"export CI=1; npm run test:e2e":        "export CI=1; takt run --env CI --from-hook command e2e",
		"cd " + dir + " && npm run test:e2e":   "cd " + dir + " && takt run --from-hook command e2e",
		"cd src && cd .. && npm run test:e2e":  "cd src && cd .. && takt run --from-hook command e2e",
		"for i in 1 2; do npm run test:e2e || break; done": "for i in 1 2; do takt run --from-hook command e2e || break; done",
		// Light, or not the job's command: as without the job.
		"npm run lint":                     "",
		"npm ci":                           "",
		"make lint":                        "",
		"npx prettier --check a.js":        "",
		"npm run test:e2e:debug":           "",
		"npm run test:e2e -- --help":       "",
		"npm run test -- src/a.test.js":    "",
		"git commit -m 'npm run test:e2e'": "",
		"takt run e2e":                     "",
		"npm test -- other/a.test.js":      `takt run --name "webapp: npm test" --from-hook command -- npm test -- other/a.test.js`,
		"npx jest -u":                      `takt run --name "webapp: jest" --here --from-hook command -- npx jest -u`,
		// What it writes belongs in the checkout, and a job leaves it behind.
		"UPDATE_SNAPSHOTS=1 npm run test:e2e": "",
		"UPDATE_SNAPSHOTS=1 npm test":         `UPDATE_SNAPSHOTS=1 takt run --name "webapp: npm test" --here --env UPDATE_SNAPSHOTS --from-hook command -- npm test`,
		// Not in takt.yml's own folder, or perhaps not.
		"cd src && npm run test:e2e":      "",
		`cd "$(pwd)" && npm run test:e2e`: "",
		"cd src && npm test":              `cd src && takt run --name "webapp: npm test" --from-hook command -- npm test`,
	} {
		if got := answerTo(t, cmd, dir); got != want {
			t.Errorf("%s\n got %s\nwant %s", cmd, got, want)
		}
	}
	if got := answerTo(t, "npm run test:e2e", filepath.Join(dir, "src")); got != "" {
		t.Errorf("in a folder below: %s", got)
	}

	// With words of its own it isn't the job. The agent reads which job there
	// is, and a line that runs its command as typed all the same.
	for cmd, here := range map[string]string{
		"npm run test:e2e -- a.spec.js": `takt run --here --name "webapp: e2e" -- npm run test:e2e -- a.spec.js`,
		"python train.py --epochs 1":    `takt run --here --name "webapp: train" -- python train.py --epochs 1`,
		"env CI=1 npm run test:e2e":     `takt run --here --name "webapp: e2e" -- env CI=1 npm run test:e2e`,
	} {
		got := answerTo(t, cmd, dir)
		job := "e2e"
		if strings.Contains(cmd, "train") {
			job = "train"
		}
		if !strings.HasPrefix(got, "denied: ") || !strings.Contains(got, "\n  takt run "+job+"\n") || !strings.Contains(got, "\n  "+here+"\n") {
			t.Errorf("%s: %s", cmd, got)
		}
		if got := answerTo(t, here, dir); got != "" {
			t.Errorf("the hook stops its own line %s: %s", here, got)
		}
	}
	// Where the line can't be rewritten, the denial gives the job too.
	if got := answerTo(t, "bash -c 'npm run test:e2e'", dir); !strings.HasPrefix(got, "denied: ") || !strings.Contains(got, "\n  takt run e2e\n") {
		t.Errorf("in bash -c: %s", got)
	}
	// Over ssh it is another machine's checkout.
	if got := answerTo(t, "ssh build-box 'npm run test:e2e'", dir); got != "" {
		t.Errorf("over ssh: %s", got)
	}

	// local keeps even the job's own command here.
	writeFiles(t, dir, map[string]string{"takt.yml": "local: npm run test:e2e\njobs:\n  e2e: { run: sh e2e.sh, move: npm run test:e2e }\n"})
	for _, cmd := range []string{"npm run test:e2e", "npm run test:e2e -- a.spec.js"} {
		if got := answerTo(t, cmd, dir); got != "" {
			t.Errorf("%s under local: %s", cmd, got)
		}
	}
	// A move that can't be read moves nothing, and stops nothing.
	writeFiles(t, dir, map[string]string{"takt.yml": "jobs:\n  e2e: { run: sh e2e.sh, move: 'npm run *' }\n"})
	if got := answerTo(t, "npm run test:e2e", dir); got != "" {
		t.Errorf("with a wildcard: %s", got)
	}
	if got := answerTo(t, "npm test", dir); got != `takt run --name "webapp: npm test" --from-hook command -- npm test` {
		t.Errorf("beside a wildcard: %s", got)
	}
}

// A command under move that updates its snapshots runs in the checkout, as a
// test runner's own does.
func TestAMovedCommandThatUpdatesSnapshotsRunsHere(t *testing.T) {
	dir := gitRepo(t, "webapp", map[string]string{"takt.yml": "move: [npm run test:unit, npx jest]\njobs:\n  all: { run: npm test, move: npm run test }\n"})
	for cmd, want := range map[string]string{
		"npm run test:unit":       `takt run --name "webapp: npm" --from-hook command -- npm run test:unit`,
		"npm run test:unit -- -u": `takt run --name "webapp: npm" --here --from-hook command -- npm run test:unit -- -u`,
		"npx jest -u":             `takt run --name "webapp: npx" --here --from-hook command -- npx jest -u`,
		// A job's own command with -u: the job would leave the snapshots behind.
		"npm run test -- -u": "",
	} {
		if got := answerTo(t, cmd, dir); got != want {
			t.Errorf("%s\n got %s\nwant %s", cmd, got, want)
		}
	}
}
