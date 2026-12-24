package coord

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/dataset"
)

// setNow is the ID of the data set that folder in dir is now.
func setNow(t *testing.T, dir, folder string) string {
	t.Helper()
	l, err := dataset.Scan(dir, folder)
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.Hash(context.Background(), dataset.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return r.Manifest.ID()
}

func onListed(t *testing.T, do func(n int)) {
	old, n := dataListed, 0
	dataListed = func() { n++; do(n) }
	t.Cleanup(func() { dataListed = old })
}

// A script writes image and label anew while they are looked at. The job gets
// both as they were at one moment, though one's hash is known and it is at
// the other end already, and only the other one is read.
func TestDataChangingWhileItIsRead(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 0)
	write(t, dir, map[string]string{"data/images/a.jpg": "image 1"})
	time.Sleep(2100 * time.Millisecond) // the index takes no file younger than that
	if _, _, err := f.ship(t, dir, nil); err != nil {
		t.Fatal(err)
	}
	state := 1
	next := func() {
		state++
		time.Sleep(20 * time.Millisecond)
		write(t, dir, map[string]string{"data/images/a.jpg": fmt.Sprint("image ", state), "data/images/b.txt": fmt.Sprint("label ", state)})
	}
	write(t, dir, map[string]string{"data/images/b.txt": "label 1"})
	reads := 0
	onListed(t, func(n int) {
		if reads = n; n == 1 || state > 10 {
			next()
		}
	})
	j, _, err := f.ship(t, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := setNow(t, dir, "data/images"); j.Data[0].ID != want || reads != 2 {
		t.Errorf("read %d times, the job's set is %s, not %s", reads, j.Data[0].ID, want)
	}
	f.arrived()

	state = 20 // never at rest
	reads = 0
	onListed(t, func(n int) { reads = n; next() })
	if _, _, err := f.ship(t, dir, nil); err == nil || !strings.Contains(err.Error(), "keeps changing while Takt reads it") || reads != dataReads {
		t.Errorf("read %d times: %v", reads, err)
	}
	if n := len(f.arrived()); n > 0 {
		t.Errorf("%d files were sent", n)
	}
}

// Two data folders of a job are from one moment too.
func TestDataFoldersAreOfOneMoment(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 0)
	write(t, dir, map[string]string{"takt.yml": "data: [data/images, data/labels]\n", "data/images/a.jpg": "image 1", "data/labels/a.txt": "label 1"})
	if _, _, err := f.ship(t, dir, nil); err != nil {
		t.Fatal(err) // from here on nobody reads the image to send it
	}
	write(t, dir, map[string]string{"data/labels/a.txt": "label 1, corrected"})
	onListed(t, func(n int) {
		if n == 2 { // the images were read
			time.Sleep(20 * time.Millisecond)
			write(t, dir, map[string]string{"data/images/a.jpg": "image 2", "data/labels/a.txt": "label 2"})
		}
	})
	j, _, err := f.ship(t, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := []string{j.Data[0].ID, j.Data[1].ID}, []string{setNow(t, dir, "data/images"), setNow(t, dir, "data/labels")}; !slices.Equal(got, want) {
		t.Errorf("the job's sets are %q, not %q", got, want)
	}
}
