//go:build !windows

package sysinstall

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
)

// script/fleet-build lays out what CheckBuilds and the coordinator look for:
// every machine's build by the name it is served under, all of one version.
// A go that only writes down what it was asked stands in for the compiler.
func TestFleetBuildFolder(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git here")
	}
	repo, bin := t.TempDir(), t.TempDir()
	for _, name := range []string{"fleet-build", "release-build"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "script", name))
		if err != nil {
			t.Fatal(err)
		}
		folder(t, filepath.Join(repo, "script"), nil)
		if err := os.WriteFile(filepath.Join(repo, "script", name), raw, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	folder(t, repo, map[string]string{"README.md": "", "LICENSE": ""})
	folder(t, filepath.Join(repo, "docs", "releases"), map[string]string{"0.9.0.md": "", "0.10.0-beta.2.md": ""})
	folder(t, filepath.Join(repo, "packaging", "systemd"), map[string]string{"takt.service": ""})
	fake := "#!/bin/sh\nall=\"$GOOS/$GOARCH $*\"\nwhile [ \"$1\" != -o ]; do shift; done\necho \"$all\" >\"$2\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(name string, args ...string) (string, error) {
		cmd := exec.Command(name, args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GITHUB_REF=")
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-qm", "First"}} {
		if out, err := run("git", args...); err != nil {
			t.Fatalf("git %s: %v: %s", args[0], err, out)
		}
	}
	sha, err := run("git", "rev-parse", "--short=8", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(t.TempDir(), "builds")
	if out, err := run("script/fleet-build", dir); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	was := model.BuildVersion
	model.BuildVersion = "0.10.0+" + sha
	defer func() { model.BuildVersion = was }()
	got, err := buildsIn(dir)
	if err != nil {
		t.Fatal(err)
	}
	const want = "VERSION takt-darwin-amd64 takt-darwin-arm64 takt-linux-amd64 takt-linux-arm64 takt-windows-amd64.exe takt-windows-arm64.exe takt-worker-windows-amd64.exe takt-worker-windows-arm64.exe"
	if strings.Join(got, " ") != want {
		t.Errorf("it made %v", got)
	}
	if left, _ := os.ReadDir(dir); len(left) != len(got) {
		t.Errorf("it left more there: %v", left)
	}
	for name, asked := range map[string]string{"takt-linux-arm64": "linux/arm64 ", "takt-worker-windows-amd64.exe": "windows/amd64 "} {
		raw, _ := os.ReadFile(filepath.Join(dir, name))
		if s := string(raw); !strings.HasPrefix(s, asked) || !strings.Contains(s, "BuildVersion="+model.BuildVersion) || strings.Contains(s, "windowsgui") != strings.Contains(name, "worker") {
			t.Errorf("%s was built by go %s", name, s)
		}
	}

	if out, err := run("script/fleet-build", dir); err == nil || !strings.Contains(out, "isn't empty") {
		t.Errorf("into a folder with builds: %v: %s", err, out)
	}
	folder(t, repo, map[string]string{"README.md": "changed"})
	if out, err := run("script/fleet-build", dir+"2"); err == nil || !strings.Contains(out, "commit your changes") {
		t.Errorf("with uncommitted changes: %v: %s", err, out)
	}
}
