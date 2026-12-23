//go:build !windows

package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The probe a system install's worker runs as each person finds the tools
// in their own home: mise's shims, a browser Playwright downloaded, which it
// keeps in another folder on macOS than on Linux.
func TestPeopleToolsProbe(t *testing.T) {
	for _, cache := range []string{".cache", "Library/Caches"} {
		t.Run(cache, func(t *testing.T) { testPeopleToolsProbe(t, cache) })
	}
}

func testPeopleToolsProbe(t *testing.T, cache string) {
	home := t.TempDir()
	shims := filepath.Join(home, ".local", "share", "mise", "shims")
	if err := os.MkdirAll(shims, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shims, "ruby"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, cache, "ms-playwright", "chromium-1200"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", peopleToolsProbe)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(out))
	has := map[string]bool{}
	for _, f := range got {
		has[f] = true
	}
	if !has["ruby"] || !has["browser"] {
		t.Fatalf("found %q, want ruby and browser", got)
	}
}
