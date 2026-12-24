package coord

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"takt.now/takt/internal/dataset"
)

// A program has a file mapped into its memory and changed it: its times still
// say that its hash of last time holds. This machine's worker isn't given it
// under that hash, and the folder is read anew.
func TestDataThatChangedUnseen(t *testing.T) {
	f := newDataFleetOf(t, "gpubox")
	dir := dataProject(t, 0)
	write(t, dir, map[string]string{"data/images/values.npy": "value one"})
	time.Sleep(2100 * time.Millisecond) // the index takes no file younger than that
	l, err := dataset.Scan(dir, "data/images")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Hash(context.Background(), dataset.Options{IndexDir: submitterDir("data-index")}); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(filepath.Join(dir, "data/images/values.npy"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	mapped, err := unix.Mmap(int(file.Fd()), 0, len("value one"), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Munmap(mapped) }()
	copy(mapped, "VALUE TWO")
	j, _, err := f.ship(t, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := setNow(t, dir, "data/images"); j.Data[0].ID != want {
		t.Errorf("the job's set is %s, not %s", j.Data[0].ID, want)
	}
}
