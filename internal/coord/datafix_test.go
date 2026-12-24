package coord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/dataset"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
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

// Two runs with sets of their own need the same large file: one brings it,
// the other waits, however long that takes, and sends nothing of it. When
// the one stops, the other goes on.
func TestTwoTransfersOfOneFile(t *testing.T) {
	const size, pack = 6 << 20, 1 << 20
	for _, stops := range []bool{false, true} {
		t.Run(fmt.Sprintf("the first stops: %v", stops), func(t *testing.T) {
			smallPacks(t, pack)
			old := dataGiveUp
			dataGiveUp = 700 * time.Millisecond
			t.Cleanup(func() { dataGiveUp = old })
			f := newDataFleet(t)
			f.slow = 20 * time.Millisecond // 0.3 s a pack
			model1 := strings.Repeat("0123456789abcdef", size/16)
			one, two := dataProject(t, 0), dataProject(t, 0)
			write(t, one, map[string]string{"data/images/model.bin": model1, "data/images/a.jpg": "one"})
			write(t, two, map[string]string{"data/images/model.bin": model1, "data/images/b.jpg": "two"})
			ctx, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			var wg sync.WaitGroup
			begun := make(chan bool)
			f.hook(func(n int) error {
				if n == 2 {
					close(begun)
				}
				return nil
			})
			wg.Go(func() {
				if _, _, err := f.shipIn(ctx, one, nil); (err != nil) != stops {
					t.Errorf("the first: %v", err)
				}
			})
			<-begun
			if stops {
				time.AfterFunc(time.Second, stop)
			}
			j, notes, err := f.ship(t, two, nil)
			wg.Wait()
			if err != nil {
				t.Fatalf("the second: %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.bytes > size+2*pack {
				t.Errorf("%d bytes were sent for a file of %d", f.bytes, size)
			}
			d := j.Data[0]
			if !stops && (d.SentFiles != 1 || d.SentBytes != 3 || !says(notes, "1 sent (3 B), 1 already there")) {
				t.Errorf("the second sent %+v: %q", d, notes)
			}
			if stops && (d.SentFiles != 2 || d.SentBytes < pack || d.SentBytes >= size) {
				t.Errorf("the second sent %+v", d)
			}
		})
	}
}

// The machine goes away for good in the middle, and another one that has all
// of the data takes over: what went to the first counts for nothing there.
func TestDataGoesToAnotherMachine(t *testing.T) {
	smallPacks(t, 22)
	old := dataElsewhereAfter
	dataElsewhereAfter = 200 * time.Millisecond
	t.Cleanup(func() { dataElsewhereAfter = old })
	f := newDataFleet(t)
	dir := dataProject(t, 20)
	calls := newFakeWorker().calls("other")
	calls["probe"] = func(context.Context, []string, io.Reader, io.Writer) (any, error) {
		return dataMachine("other", func(m *model.Machine) { m.Version = model.BuildVersion }), nil
	}
	calls["data-missing"] = func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
		_, err := dataset.ParseManifest(in)
		return nil, err
	}
	calls["data-commit"] = func(_ context.Context, args []string, in io.Reader, _ io.Writer) (any, error) {
		m, err := dataset.ParseManifest(in)
		return worker.DataCommitted{Holding: &model.DataHolding{ID: m.ID(), Side: args[0], Files: len(m.Files)}}, err
	}
	calls["data-put"] = func(context.Context, []string, io.Reader, io.Writer) (any, error) {
		t.Error("it was sent something")
		return nil, errors.New("no")
	}
	gone, done := make(chan bool), make(chan bool)
	f.hook(func(n int) error {
		if n == 3 {
			f.link()
			close(gone)
			return errors.New("the machine is gone")
		}
		return nil
	})
	var j model.Job
	var notes []string
	var err error
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		j, notes, err = f.shipIn(ctx, dir, nil)
	}()
	select {
	case <-gone:
		dialLink(t, f.c, "other", false, calls)
		<-done
	case <-done:
	}
	if err != nil {
		t.Fatal(err)
	}
	if d := j.Data[0]; d.SentFiles != 0 || d.SentBytes != 0 || !says(notes, "data/images: on other: 20 files (220 B) checked, 0 sent (0 B), 20 already there") {
		t.Errorf("%+v %q", d, notes)
	}
	if n := len(f.arrived()); n == 0 {
		t.Error("nothing went to the first machine")
	}
}

// Every file that was checked is in one of the numbers after it.
func TestDataNumbersAddUp(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 0)
	write(t, dir, map[string]string{"data/images/1.txt": "same", "data/images/2.txt": "same", "data/images/3.txt": "same", "data/images/a.jpg": "one", "data/images/e.txt": "", "data/images/f.txt": ""})
	run := func(want string) {
		t.Helper()
		j, notes, err := f.ship(t, dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !says(notes, "data/images: on win-pc: "+want) || !strings.HasPrefix(sentLine(j.Data[0]), "data/images: "+want) {
			t.Errorf("want %q, got %q and the job's %q", want, notes, sentLine(j.Data[0]))
		}
	}
	run("6 files (15 B) checked, 2 sent (7 B), 0 already there, 4 empty or the same as another")
	run("6 files (15 B) checked, 0 sent (0 B), 2 already there, 4 empty or the same as another")
	write(t, dir, map[string]string{"data/images/b.jpg": "two", "data/images/c.jpg": "two"})
	run("8 files (21 B) checked, 1 sent (3 B), 2 already there, 5 empty or the same as another")
}

// What of a pack arrived when its answer got lost shows in what is missing
// then.
func TestDataSentWithoutAnAnswer(t *testing.T) {
	s := &dataSent{arrived: map[string]int64{}}
	s.left([]dataPiece{{"whole", 10, 0, 10}, {"half", 100, 40, 40}, {"none", 10, 0, 10}, {"later", 100, 80, 20}})
	s.settle([]dataset.Wanted{{SHA256: "half", Size: 100, Have: 50}, {SHA256: "none", Size: 10}, {SHA256: "later", Size: 100, Have: 30}})
	want := map[string]int64{"whole": 10, "half": 10}
	if fmt.Sprint(s.arrived) != fmt.Sprint(want) {
		t.Errorf("arrived %v, want %v", s.arrived, want)
	}
	if s.settle(nil); fmt.Sprint(s.arrived) != fmt.Sprint(want) {
		t.Errorf("counted twice: %v", s.arrived)
	}
}
