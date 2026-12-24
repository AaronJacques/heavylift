package main

import (
	"os"
	"path/filepath"
	"testing"
)

// takt uninstall on a Windows system install left the installer's own copy
// of takt in %LOCALAPPDATA%\takt\bin: it goes too now, and when the takt
// that runs uninstall is that copy, it knows, to move itself out first.
// The rest of %LOCALAPPDATA%\takt isn't the installer's, so it isn't named.
func TestInstallerCopyIsFound(t *testing.T) {
	local := t.TempDir()
	if bin, _ := installerCopy(filepath.Join(t.TempDir(), "takt.exe"), local); bin != "" {
		t.Errorf("no copy, found %q", bin)
	}
	if err := os.MkdirAll(filepath.Join(local, "takt", "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	if bin, _ := installerCopy(filepath.Join(t.TempDir(), "takt.exe"), local); bin != "" {
		t.Errorf("a state folder, no copy, found %q", bin)
	}
	copyBin := filepath.Join(local, "takt", "bin")
	if err := os.MkdirAll(copyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	bin, running := installerCopy(filepath.Join(t.TempDir(), "takt.exe"), local)
	if bin != copyBin || running {
		t.Errorf("another takt: %q, running %v", bin, running)
	}
	bin, running = installerCopy(filepath.Join(copyBin, "takt.exe"), local)
	if bin != copyBin || !running {
		t.Errorf("the copy itself: %q, running %v", bin, running)
	}
	if bin, _ := installerCopy(filepath.Join(copyBin, "takt.exe"), ""); bin != "" {
		t.Errorf("no LOCALAPPDATA: %q", bin)
	}
}

// %LOCALAPPDATA%\takt stayed after uninstall once its bin folder was gone:
// it goes when nothing but empty folders is left in it, and stays, with
// the folders that lead to it, while a file is.
func TestRemoveEmptyTree(t *testing.T) {
	local := t.TempDir()
	dir := filepath.Join(local, "takt")
	if removeEmptyTree(dir) {
		t.Error("removed a folder that isn't there")
	}
	_ = os.MkdirAll(filepath.Join(dir, "cache", "jobs"), 0o755)
	_ = os.MkdirAll(filepath.Join(dir, "state"), 0o755)
	keep := filepath.Join(dir, "state", "worker.key")
	_ = os.WriteFile(keep, []byte("k"), 0o600)
	if removeEmptyTree(dir) {
		t.Fatal("removed a folder with a file in it")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("the file went")
	}
	if _, err := os.Stat(filepath.Join(dir, "cache")); !os.IsNotExist(err) {
		t.Error("an empty folder in it stayed")
	}
	_ = os.Remove(keep)
	if !removeEmptyTree(dir) {
		t.Fatal("an empty folder stayed")
	}
	if _, err := os.Stat(local); err != nil {
		t.Error("removed its parent")
	}
}

// What takt run keeps in %LOCALAPPDATA%\takt goes with Takt, and nothing
// else in there.
func TestUninstallRemovesWhatSubmitsLeft(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "takt")
	file := func(name string) string { return filepath.Join(dir, filepath.FromSlash(name)) }
	for _, name := range []string{"snapshot-locks/a", "data-index/b", "data-locks/c", "state/worker.key"} {
		_ = os.MkdirAll(filepath.Dir(file(name)), 0o755)
		if err := os.WriteFile(file(name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removeSubmitterDirs(dir)
	if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != "state" {
		t.Errorf("left %v", left)
	}
	if _, err := os.Stat(file("state/worker.key")); err != nil {
		t.Error(err)
	}
	if err := os.Remove(file("state/worker.key")); err != nil {
		t.Fatal(err)
	}
	if !removeEmptyTree(dir) {
		t.Error("the folder stays")
	}
}
