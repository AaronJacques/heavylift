package worker

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeWSLEnv is set where this test's own program stands in for wsl.exe: "up"
// while Takt's distro runs, else "down".
const fakeWSLEnv = "TAKT_TEST_FAKE_WSL"

func init() {
	state := os.Getenv(fakeWSLEnv)
	if state == "" || !strings.EqualFold(filepath.Base(os.Args[0]), "wsl.exe") {
		return
	}
	switch {
	case slices.Contains(os.Args, "--list"):
		if state == "up" {
			_, _ = os.Stdout.WriteString(LinuxVMName + "\n")
		}
	case slices.Contains(os.Args, "vm-stop"):
		_, _ = os.Stdout.WriteString(`{"stopped":true}`)
	}
	os.Exit(0)
}

// fakeWSL makes this test's own program this machine's wsl.exe.
func fakeWSL(t *testing.T, state string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("SystemRoot", root)
	t.Setenv(fakeWSLEnv, state)
	if err := os.MkdirAll(filepath.Dir(wslExe()), 0o755); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	from, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	to, err := os.Create(wslExe())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(to, from); err != nil {
		t.Fatal(err)
	}
	if err = to.Close(); err != nil {
		t.Fatal(err)
	}
}

// A job can begin just as Takt stops the distro as idle and forgets when it was
// last used. Whether the distro runs is for WSL to say, or the job would count
// as ended and start on another machine too.
func TestAStopAsksADistroThatCountsAsIdle(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	for state, want := range map[string]error{"up": nil, "down": errVMNotRunning} {
		t.Run(state, func(t *testing.T) {
			fakeWSL(t, state)
			if fileExists(lastActiveFile()) {
				t.Fatal("the distro counts as in use")
			}
			out, err := wslTakt(context.Background(), "/usr/local/bin/takt", "worker", "vm-stop", "j-r0")
			if !errors.Is(err, want) || (string(out) == `{"stopped":true}`) != (want == nil) {
				t.Errorf("%q, %v, want %v", out, err, want)
			}
		})
	}
}
