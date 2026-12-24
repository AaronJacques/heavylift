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
// say that its hash of last time holds. No machine is given it under that hash,
// this one's worker or another, and the folder is read anew.
func TestDataThatChangedUnseen(t *testing.T) {
	for _, tc := range []struct {
		name, machine string
		pack          int64
	}{
		{"on this machine", "gpubox", dataset.MaxPackBytes},
		{"sent", "win-pc", dataset.MaxPackBytes},
		{"sent in pieces", "win-pc", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			smallPacks(t, tc.pack)
			f := newDataFleetOf(t, tc.machine)
			dir := dataProject(t, 0)
			write(t, dir, map[string]string{"data/images/a.jpg": "one", "data/images/values.npy": "value one"})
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
			reads := 0
			onListed(t, func(n int) { reads = n })
			j, _, err := f.ship(t, dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			if want := setNow(t, dir, "data/images"); j.Data[0].ID != want || reads != 2 {
				t.Errorf("read %d times, the job's set is %s, not %s", reads, j.Data[0].ID, want)
			}
		})
	}
}
