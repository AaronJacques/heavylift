package testhome

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"takt.now/takt/internal/paths"
)

func TestUse(t *testing.T) {
	for _, k := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
		"XDG_STATE_HOME", "TAKT_CACHE_DIR", "TAKT_STATE_DIR", "GOCACHE", "GOMODCACHE", "GOPATH", "GOENV"} {
		t.Setenv(k, os.Getenv(k)) // back as it was after the test
	}
	paths.IgnoreSystemInstall()
	t.Setenv("TAKT_CACHE_DIR", filepath.Join(t.TempDir(), "real"))
	dir := t.TempDir()
	Use(dir)
	home, err := os.UserHomeDir()
	if err != nil || home != filepath.Join(dir, "home") {
		t.Fatalf("home %s, %v", home, err)
	}
	for _, d := range []string{paths.CacheDir(), paths.StateDir()} {
		if rel, err := filepath.Rel(home, d); err != nil || !filepath.IsLocal(rel) {
			t.Errorf("%s isn't in the tests' home", d)
		}
	}
	if left, err := Left(home); err != nil || len(left) > 0 {
		t.Fatalf("a new home holds %v, %v", left, err)
	}
	for _, d := range []string{paths.CacheDir(), filepath.Join(home, "x", "go", "telemetry")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if left, err := Left(home); err != nil || !slices.Equal(left, []string{paths.CacheDir()}) {
		t.Errorf("left %v, %v, want only %s", left, err, paths.CacheDir())
	}
}
