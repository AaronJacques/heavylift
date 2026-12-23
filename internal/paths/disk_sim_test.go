//go:build taktsim

package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSimDisk(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "disk")
	t.Setenv("TAKT_SIM_DISK", file)
	if _, _, ok := DiskSpace(dir); ok {
		t.Error("it told the disk without the simulated one's file")
	}
	if err := os.WriteFile(file, []byte("40 1000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if free, size, ok := DiskSpace(dir); !ok || free != 40 || size != 1000 {
		t.Errorf("%d of %d free, %v", free, size, ok)
	}
	t.Setenv("TAKT_SIM_DISK", "")
	if _, size, ok := DiskSpace(dir); !ok || size <= 1000 {
		t.Errorf("not the real disk: %d, %v", size, ok)
	}
}
