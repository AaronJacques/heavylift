package main

import (
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/install"
	"takt.now/takt/internal/model"
)

// takt doctor marks each check, gives each problem its fix on the next
// line, and counts problems and warnings.
func TestWriteDoctor(t *testing.T) {
	r := doctorReport{Machine: "build-box", Project: "webapp", Problems: 1, Warnings: 1, Checks: []check{
		{Section: "machine", Status: checkOK, Message: "Worker connected and ready for jobs"},
		{Section: "machine", Status: checkProblem, Message: "docker: the takt account can't use Docker", Fix: "sudo usermod -aG docker takt"},
		{Section: "agents", Status: checkWarning, Message: "Codex: skill outdated, MCP server, hook", Fix: "takt agents setup"},
		{Section: "project", Status: checkOK, Message: "Image: .devcontainer/devcontainer.json"},
	}}
	var b strings.Builder
	writeDoctor(&b, r)
	want := `This machine (build-box)
  ✓ Worker connected and ready for jobs
  ✗ docker: the takt account can't use Docker
      sudo usermod -aG docker takt

Coding agents
  ! Codex: skill outdated, MCP server, hook
      takt agents setup

This project (webapp)
  ✓ Image: .devcontainer/devcontainer.json

1 problem, 1 warning.
`
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}

// A Mac downloading its VM images right after install is getting ready,
// not broken: those notes aren't problems, so takt doctor exits 0, and
// what needs a fix still is one.
func TestDoctorGettingReady(t *testing.T) {
	got := readinessChecks([]model.ReadyItem{
		{What: "Linux VM image", Detail: "downloading 28% of 3.1 GB", Percent: 28, Blocking: true},
		{What: "macOS image", Detail: "waiting to download", Blocking: true},
		{What: "git", Detail: "isn't installed", Fix: "xcode-select --install", Blocking: true},
	})
	if len(got) != 3 || got[0].Status != checkGettingReady || got[1].Status != checkGettingReady || got[2].Status != checkProblem {
		t.Fatalf("%+v", got)
	}
	r := doctorReport{Machine: "mac", Checks: got[:2], GettingReady: 2}
	var b strings.Builder
	writeDoctor(&b, r)
	for _, want := range []string{"  … Getting ready: Linux VM image: downloading 28% of 3.1 GB\n", "Nothing to fix. This machine is still getting ready"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in:\n%s", want, b.String())
		}
	}
	if strings.Contains(b.String(), "✗") || strings.Contains(b.String(), "problem") {
		t.Errorf("downloads read as problems:\n%s", b.String())
	}
}

// A Windows machine whose Linux VM couldn't set itself up is a problem,
// with the reason, though Takt tries again by itself: doctor said
// "Everything is in order." after a first container job was lost to it.
func TestDoctorLinuxVMSetupFailed(t *testing.T) {
	got := readinessChecks([]model.ReadyItem{
		{What: "Linux VM", Detail: model.SetupFailed + "installing takt 0.1.0 in the distro: no space; Takt tries again in 9 min, or when takt doctor runs", Blocking: true},
		{What: "Linux VM", Detail: "setting up WSL 2 distro takt-linux (once, a few minutes)", Blocking: true},
	})
	if len(got) != 2 || got[0].Status != checkProblem || got[1].Status != checkGettingReady {
		t.Fatalf("%+v", got)
	}
	if got[0].Message != "Linux VM: couldn't set itself up: installing takt 0.1.0 in the distro: no space; Takt tries again in 9 min, or when takt doctor runs" {
		t.Errorf("%q", got[0].Message)
	}
}

// On a whole-machine Windows install the distro is Takt's account's, and
// wsl -l -v in the person's own window lists none: doctor's Linux VM line
// says so, where it has no fix of its own to show.
func TestDoctorSaysWhoseTheWSLDistroIs(t *testing.T) {
	items := []model.ReadyItem{
		{What: "Linux VM", Detail: model.SetupFailed + "x; Takt tries again in 9 min, or when takt doctor runs", Blocking: true},
		{What: "Linux VM", Detail: "WSL isn't installed", Fix: "wsl --install --no-distribution", Blocking: true},
		{What: "Windows image", Detail: "downloading", Blocking: false},
	}
	got := wslListNote(readinessChecks(items), true)
	if got[0].Fix != wslDistroNote || got[1].Fix != "wsl --install --no-distribution" || got[2].Fix != "" {
		t.Fatalf("%+v", got)
	}
	if !strings.Contains(wslDistroNote, "wsl -l -v in your own window doesn't list it") {
		t.Errorf("%q", wslDistroNote)
	}
	if got := wslListNote(readinessChecks(items), false); got[0].Fix != "" {
		t.Errorf("per-user install: %+v", got[0])
	}
}

// A Mac whose worker macOS keeps off the local network says so, with
// what to allow.
func TestDoctorLocalNetwork(t *testing.T) {
	if got := localNetworkChecks(); got != nil {
		t.Fatalf("no marker: %+v", got)
	}
	defer func(f func() string) { localNetworkNote = f }(localNetworkNote)
	localNetworkNote = func() string { return "macOS keeps takt off the local network" }
	got := localNetworkChecks()
	if len(got) != 1 || got[0].Status != checkProblem {
		t.Errorf("%+v", got)
	}
}

// Each agent's skill reads current, outdated or missing, as takt skill
// status reads it, and an agent without Takt's hooks is a problem with the
// command that adds them.
func TestAgentChecks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir()) // no agent binaries
	if got := agentChecks(home, ""); len(got) != 1 || got[0].Status != checkInfo {
		t.Fatalf("no agents: %+v", got)
	}
	skill := filepath.Join(home, install.SkillTargets["claude"], "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skill), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skill, []byte(install.EmbeddedSkillMarkdown+"\nAn older line.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := agentChecks(home, "")
	if got[0].Status != checkProblem || !strings.Contains(got[0].Message, "skill outdated") || !strings.Contains(got[0].Message, "no hooks") || got[0].Fix != "takt skill install --agents claude" {
		t.Errorf("%+v", got[0])
	}
	_ = os.WriteFile(skill, []byte(install.SkillMarkdown()), 0o644)
	if got := agentChecks(home, ""); !strings.Contains(got[0].Message, "skill current") {
		t.Errorf("%+v", got[0])
	}
	item := install.StatusItem{Kind: "mcp", State: install.StateBroken, Path: "mcp.json"}
	if part, level, installable := agentItemCheck(item); level != checkWarning || installable || !strings.Contains(part, item.Path) {
		t.Errorf("missing custom MCP executable: %q, %s, install=%t", part, level, installable)
	}
}

// Outside a git repository, the project section says so and nothing more.
func TestProjectChecksOutsideAProject(t *testing.T) {
	project, got := projectChecks(t.TempDir())
	if project != "" || len(got) != 1 || got[0].Status != checkInfo {
		t.Errorf("%q %+v", project, got)
	}
}

// takt doctor writes nothing into the project that stays, and nothing at all
// of a data folder that git doesn't ignore: it says so, as takt run does.
func TestProjectChecksLeaveTheProjectAsItWas(t *testing.T) {
	app := t.TempDir()
	put := func(name, body string) {
		t.Helper()
		p := filepath.Join(app, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", app, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return string(out)
	}
	put("Dockerfile", "FROM scratch\n")
	put("takt.yml", "jobs:\n  lint: true\n  train:\n    run: python train.py\n    data: data/images\n")
	git("init", "-q")
	git("add", "-A")
	git("commit", "-qm", "one")
	objects := git("count-objects", "-v")
	put("data/images/a.jpg", "a picture")
	put("new.txt", "new")

	var data []check
	_, all := projectChecks(app)
	for _, c := range all {
		if c.Status == checkProblem {
			data = append(data, c)
		}
	}
	if len(data) != 1 || data[0].Name != "data" || !strings.Contains(data[0].Message, "add data/images/ to .gitignore") {
		t.Errorf("%+v", all)
	}
	put(".gitignore", "data/images/\n")
	if _, all = projectChecks(app); slices.ContainsFunc(all, func(c check) bool { return c.Status == checkProblem }) {
		t.Errorf("%+v", all)
	}
	if now := git("count-objects", "-v"); now != objects {
		t.Errorf("git had\n%sand has\n%s", objects, now)
	}
}

// Before anything is sent, takt doctor shows what takt.yml's exclude keeps
// here, a pattern that matches nothing, and a list Takt can't use.
func TestProjectChecksPreviewExclude(t *testing.T) {
	base := t.TempDir()
	app, lib := filepath.Join(base, "webapp"), filepath.Join(base, "lib")
	put := func(dir, name, body string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(dir string, args ...string) {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "-c", "protocol.file.allow=always"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	put(lib, "keys/dev.pem", "a\n")
	put(app, "Dockerfile", "FROM scratch\n")
	put(app, "prod.json", "b\n")
	for i := range 11 {
		put(app, fmt.Sprintf("config/prod/%02d.json", i), fmt.Sprint(i))
	}
	for _, dir := range []string{lib, app} {
		git(dir, "init", "-q")
		git(dir, "add", "-A")
		git(dir, "commit", "-qm", "one")
	}
	git(app, "submodule", "-q", "add", lib, "vendor/lib")

	doctor := func(yml string) (found []check) {
		t.Helper()
		put(app, "takt.yml", yml)
		_, all := projectChecks(app)
		for _, c := range all {
			if c.Name == "exclude" || c.Status == checkProblem {
				found = append(found, c)
			}
		}
		return found
	}
	if got := doctor("prepare: true\n"); len(got) != 0 {
		t.Errorf("without a list: %+v", got)
	}
	// vendor/lib/keys/ names files of the submodule only: no typo.
	got := doctor("exclude: [prod.json, vendor/lib/keys/]\n")
	if len(got) != 1 || got[0].Status != checkOK || got[0].Message != "exclude: 2 files stay on this machine\n      prod.json\n      vendor/lib/keys/dev.pem" {
		t.Errorf("%+v", got)
	}
	got = doctor("exclude: [prod.json, config/prod/, prdo.json]\n")
	if len(got) != 2 || !strings.HasPrefix(got[0].Message, "exclude: 12 files stay on this machine\n      config/prod/00.json\n") ||
		strings.Count(got[0].Message, "\n") != 11 || !strings.HasSuffix(got[0].Message, "\n      and 2 more") {
		t.Errorf("%+v", got)
	}
	if len(got) == 2 && (got[1].Status != checkWarning || !strings.Contains(got[1].Message, `"prdo.json"`) || !strings.Contains(got[1].Message, "matches no file")) {
		t.Errorf("%+v", got[1])
	}
	got = doctor("exclude: ['config/prod/*', '!config/prod/03.json']\n")
	if len(got) != 2 || got[1].Status != checkInfo || !strings.HasSuffix(got[1].Message, `so they are sent: config/prod/03.json ("!config/prod/03.json")`) {
		t.Errorf("an exception: %+v", got)
	}
	for _, yml := range []string{"exclude:\n", "exclude: Dockerfile\n"} {
		if got := doctor(yml); len(got) != 1 || got[0].Status != checkProblem || !strings.Contains(got[0].Message, "exclude") {
			t.Errorf("%q: %+v", yml, got)
		}
	}
	// A list on another branch: a job from here is stopped, or named what it
	// takes along all the same.
	git(app, "checkout", "-qb", "list")
	put(app, "takt.yml", "exclude: [prod.json, config/prod/]\n")
	git(app, "add", "takt.yml")
	git(app, "commit", "-qm", "list")
	git(app, "checkout", "-q", "-")
	if got := doctor("prepare: true\n"); len(got) != 1 || got[0].Status != checkProblem || !strings.Contains(got[0].Message, "takt.yml of the branch list") {
		t.Errorf("a list on another branch: %+v", got)
	}
	got = doctor("exclude: [prod.json, '!config/prod/']\n")
	if len(got) != 2 || got[1].Status != checkWarning || !strings.Contains(got[1].Message, "config/prod/00.json, ") || !strings.Contains(got[1].Message, "config/prod/10.json") {
		t.Errorf("taken back: %+v", got)
	}
	git(app, "worktree", "add", "-q", "--detach", filepath.Join(base, "gone"))
	if err := os.Rename(filepath.Join(base, "gone"), filepath.Join(base, "away")); err != nil {
		t.Fatal(err)
	}
	if got := doctor("exclude: [prod.json, config/prod/]\n"); len(got) != 2 || got[1].Status != checkWarning || !strings.Contains(got[1].Message, "isn't there") {
		t.Errorf("a worktree that is gone: %+v", got)
	}
	put(app, "copy.json", "b\n")
	if got := doctor("exclude: prod.json\n"); len(got) != 1 || got[0].Status != checkProblem || !strings.Contains(got[0].Message, "copy.json") {
		t.Errorf("a copy: %+v", got)
	}
}

// A new file with a private key would stop every job, also in a project
// without a takt.yml: takt doctor says so first, and never what is in it.
func TestProjectChecksNameAPrivateKey(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	body := make([]byte, 96)
	_, _ = rand.Read(body)
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: body}))
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	_, all := projectChecks(dir)
	i := slices.IndexFunc(all, func(c check) bool { return c.Status == checkProblem })
	if i < 0 || !strings.Contains(all[i].Message, "No job can be sent") || !strings.Contains(all[i].Message, "a private key is in notes.txt") {
		t.Fatalf("%+v", all)
	}
	if strings.Contains(all[i].Message, strings.Split(key, "\n")[1]) {
		t.Errorf("the message holds the key: %s", all[i].Message)
	}
}

// A coordinator with no git takes no project's snapshot, so every project
// job fails while its machines look ready: doctor calls it a problem, and
// status says it under the machines, each with what installs it.
func TestCoordinatorWithoutGit(t *testing.T) {
	if _, ok := coordinatorGitCheck(model.StatusSummary{}); ok {
		t.Error("a coordinator with git got a check")
	}
	fix := "in PowerShell as administrator: winget install --id Git.Git -e --scope machine --source winget"
	st := model.StatusSummary{CoordinatorGitFix: "install Git for Windows (" + fix + "), then open a new window"}
	c, ok := coordinatorGitCheck(st)
	if !ok || c.Status != checkProblem || !strings.Contains(c.Fix, fix) || !strings.Contains(c.Message, "no git") {
		t.Errorf("%+v", c)
	}
	var b strings.Builder
	writeStatus(&b, st, model.Caller{}, time.Now(), false)
	if !strings.Contains(b.String(), "! The coordinator has no git, so no job from a project starts: install Git for Windows") {
		t.Errorf("status:\n%s", b.String())
	}
}

func TestMXCDoctorReportsExplicitOptOut(t *testing.T) {
	t.Setenv("TAKT_MXC", "off")
	if c := mxcCheck(); c.Status != checkProblem || !strings.Contains(c.Message, "TAKT_MXC=off") {
		t.Fatal(c)
	}
}

// Doctor has the worker look again at what blocks it, and at a GPU its
// containers can't use, whose note promises that; not at other notes.
func TestDoctorChecksAContainerGPUAgain(t *testing.T) {
	for what, want := range map[string]bool{model.ContainerGPUWhat: true, "WSL": false} {
		if got := needsSetup([]model.ReadyItem{{What: what, Detail: "x"}}); got != want {
			t.Errorf("%s: %v", what, got)
		}
	}
}
