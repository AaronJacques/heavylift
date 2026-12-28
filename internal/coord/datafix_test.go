package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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
	write(t, dir, map[string]string{"data/images/b.txt": "label 1"})
	reads := 0
	onListed(t, func(n int) {
		if reads = n; n == 1 {
			time.Sleep(20 * time.Millisecond)
			write(t, dir, map[string]string{"data/images/a.jpg": "image 2", "data/images/b.txt": "label 2"})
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

	// One goes between the listing and the hashing, as a script renames it.
	write(t, dir, map[string]string{"data/images/c.tmp": "image 3"})
	reads = 0
	onListed(t, func(n int) {
		if reads = n; n == 1 {
			if err := os.Rename(filepath.Join(dir, "data/images/c.tmp"), filepath.Join(dir, "data/images/c.jpg")); err != nil {
				t.Error(err)
			}
		}
	})
	if j, _, err := f.ship(t, dir, nil); err != nil || reads != 2 || j.Data[0].ID != setNow(t, dir, "data/images") {
		t.Errorf("one that went: read %d times, %+v %v", reads, j.Data, err)
	}
	f.arrived()

	reads = 0 // never at rest: a file more each time
	onListed(t, func(n int) {
		reads = n
		write(t, dir, map[string]string{fmt.Sprintf("data/images/c%d.jpg", n): "image"})
	})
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

// Two runs with sets of their own need the same large file: one brings it
// while the other waits, however long that takes. Which one may change from
// pack to pack, but hardly anything goes twice, and each byte counts for the
// run that sent it. When the one stops, the other goes on.
func TestTwoTransfersOfOneFile(t *testing.T) {
	const size, pack = 12 << 20, 1 << 20
	for _, stops := range []bool{false, true} {
		t.Run(fmt.Sprintf("the first stops: %v", stops), func(t *testing.T) {
			smallPacks(t, pack)
			f := newDataFleet(t)
			// It gives up after far less than the whole file takes, and tries a
			// byte after more than a busy machine needs from one pack to the
			// next: a file at rest for longer is one whose transfer stopped.
			oldPause, oldMax, oldGiveUp := dataPauseMin, dataPauseMax, dataGiveUp
			dataPauseMin, dataPauseMax, dataGiveUp = time.Second, time.Second, 2500*time.Millisecond
			t.Cleanup(func() { dataPauseMin, dataPauseMax, dataGiveUp = oldPause, oldMax, oldGiveUp })
			f.slow = 30 * time.Millisecond // half a second a pack
			model1 := strings.Repeat("0123456789abcdef", size/16)
			one, two := dataProject(t, 0), dataProject(t, 0)
			write(t, one, map[string]string{"data/images/model.bin": model1, "data/images/a.jpg": "one"})
			write(t, two, map[string]string{"data/images/model.bin": model1, "data/images/b.jpg": "two"})
			ctx, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			var wg sync.WaitGroup
			begun, over := make(chan bool), make(chan bool)
			// The first stands still in its second pack until the other waits
			// for it, however long that one takes to get there.
			waits, done := make(chan bool), make(chan bool)
			f.onMid = func(n int) {
				if n == 2 {
					<-waits
				}
			}
			f.hook(func(n int) error {
				if n == 2 {
					close(begun)
				}
				return nil
			})
			var first model.Job
			wg.Go(func() {
				defer close(over)
				var err error
				if first, _, err = f.shipIn(ctx, one, nil); (err != nil) != stops {
					t.Errorf("the first: %v", err)
				}
			})
			select {
			case <-begun:
			case <-over:
				t.Fatal("it ended before its second pack")
			}
			go func() {
				defer close(waits)
				for {
					f.mu.Lock()
					looked := f.looks[1] > 0
					f.mu.Unlock()
					if looked {
						if stops {
							stop()
						}
						return
					}
					select {
					case <-done: // it never waited, which shows below
						return
					case <-time.After(10 * time.Millisecond):
					}
				}
			}()
			j, _, err := f.ship(t, two, nil)
			close(done)
			wg.Wait()
			if err != nil {
				t.Fatalf("the second: %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.bytes > size+2*pack {
				t.Errorf("%d bytes were sent for a file of %d", f.bytes, size)
			}
			// A question for room names all of the set: the machine may remove
			// what that lacks.
			if f.looks[1] == 0 || f.asks[1] > 0 || f.looks[2] > 0 {
				t.Errorf("by the files named, asked for room %v, and only looked %v", f.asks, f.looks)
			}
			d := j.Data[0]
			if !stops {
				if n := first.Data[0].SentBytes + d.SentBytes; n < size+2*3 || n > int64(f.bytes) {
					t.Errorf("%d bytes came in packs, but the first sent %+v, the second %+v", f.bytes, first.Data[0], d)
				}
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

// A file that arrives broken though it is as it was is sent again, and its
// folder isn't read again for it.
func TestDataThatBrokeOnItsWay(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 3)
	f.hook(func(n int) error {
		if n == 1 {
			return errors.New(dataset.OtherContent)
		}
		return nil
	})
	reads := 0
	onListed(t, func(n int) { reads = n })
	if _, _, err := f.ship(t, dir, nil); err != nil || reads != 1 || len(f.arrived()) != 3 {
		t.Errorf("read %d times: %v", reads, err)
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

// What exclude keeps here stays under any name: a copy in the data folder is
// refused as one in the snapshot is.
func TestExcludeWinsOverCopiesInData(t *testing.T) {
	f := newDataFleet(t)
	const secret = "the production secret"
	refused := func(what, dir, want string) {
		t.Helper()
		_, _, err := f.ship(t, dir, nil)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v\nwant %s", what, err, want)
		}
		f.nothingLeft(t, what)
	}
	project := func(files map[string]string) string {
		t.Helper()
		dir := dataProject(t, 2)
		write(t, dir, map[string]string{"takt.yml": "exclude: [prod.json, keys/]\ndata: data/images\n", "prod.json": secret})
		gitIn(t, dir, "add", "-A")
		gitIn(t, dir, "commit", "-qm", "list")
		write(t, dir, files)
		return dir
	}
	backup := map[string]string{"data/images/prod-backup.json": secret}
	const of = "data/images/prod-backup.json has the content of prod.json, which exclude keeps on this machine"

	dir := project(backup)
	refused("a copy", dir, of)
	tree := filepath.Join(filepath.Dir(dir), "agent")
	gitIn(t, dir, "worktree", "add", "-q", tree)
	refused("from a worktree", tree, of)

	dir = project(map[string]string{".gitignore": "/data/\n/keys/\n", "keys/live": "a live key", "data/images/k.txt": "a live key"})
	refused("one that git ignores", dir, "data/images/k.txt has the content of keys/live, which exclude keeps")
	tree = filepath.Join(filepath.Dir(dir), "agent")
	gitIn(t, dir, "worktree", "add", "-q", tree)
	write(t, tree, map[string]string{".gitignore": "/data/\n/keys/\n"})
	refused("one that only the main checkout has", tree, "data/images/k.txt has the content of keys/live, which exclude keeps")

	dir = project(backup)
	if err := os.Remove(filepath.Join(dir, "prod.json")); err != nil {
		t.Fatal(err)
	}
	const had = "data/images/prod-backup.json has the content that prod.json had in an earlier commit, which exclude keeps on this machine"
	refused("moved there", dir, had)
	gitIn(t, dir, "commit", "-qam", "gone")
	refused("moved there long ago", dir, had)

	// Commits that no branch has any more. Each time, what is on the disk now
	// is as it was before.
	for what, commands := range map[string][]string{
		"only a tag has it": {"commit -qam new", "tag kept", "reset -q --hard HEAD~1", "reflog expire --expire=now --all"},
		"a stash":           {"stash -q"},
		"an older stash":    {"stash -q", "stash apply -q", "checkout -q HEAD -- prod.json", "rm -q --cached Dockerfile", "stash -q"},
		"a commit undone":   {"commit -qam new", "reset -q --hard HEAD~1"},
	} {
		dir := project(map[string]string{"prod.json": "a newer secret", "data/images/x.json": "a newer secret"})
		for _, c := range commands {
			gitIn(t, dir, strings.Fields(c)...)
		}
		refused(what, dir, "data/images/x.json has the content that prod.json had in an earlier commit, which exclude keeps on this machine")
	}

	lib := gitRepo(t, map[string]string{"takt.yml": "exclude: [cert.txt]\n", "cert.txt": "a certificate"})
	dir = project(map[string]string{"data/images/c.txt": "a certificate"})
	gitIn(t, dir, "submodule", "-q", "add", lib, "vendor/lib")
	refused("a submodule's", dir, "data/images/c.txt has the content of vendor/lib/cert.txt, which exclude keeps")

	// The folder's files are read to hash them, and not again to compare them
	// with an old content of their size.
	dir = project(map[string]string{"data/images/x.json": strings.ToUpper(secret)})
	trace := filepath.Join(t.TempDir(), "git")
	t.Setenv("GIT_TRACE", trace)
	if _, _, err := f.ship(t, dir, nil); err != nil {
		t.Error(err)
	}
	t.Setenv("GIT_TRACE", "")
	if ran, err := os.ReadFile(trace); err != nil || !strings.Contains(string(ran), "git cat-file --batch") || strings.Contains(string(ran), "hash-object --no-filters") {
		t.Errorf("git read the data folder: %v", err)
	}
	f.arrived()

	// Another content of the same size, and one that says nothing.
	dir = project(map[string]string{"data/images/x.json": strings.ToUpper(secret), "keys/none.json": "{}\n", "data/images/none.json": "{}\n"})
	if j, _, err := f.ship(t, dir, nil); err != nil || j.Data[0].Files != 4 {
		t.Errorf("no copies: %+v %v", j.Data, err)
	}
}

// A repository inside this one that is no submodule is looked through as well,
// with the names that this one's exclude has for its files.
func TestExcludeWinsOverCopiesFromRepositoriesInside(t *testing.T) {
	f := newDataFleet(t)
	project := func(copyOf string) string {
		t.Helper()
		dir := dataProject(t, 2)
		write(t, dir, map[string]string{"takt.yml": "exclude: [tools/key.txt, tools/deep/key.txt]\ndata: data/images\n", ".gitignore": "/data/\n/tools/\n"})
		for _, repo := range []string{"tools", "tools/deep"} {
			gitRepoAt(t, filepath.Join(dir, filepath.FromSlash(repo)), map[string]string{"key.txt": "key of " + repo})
		}
		write(t, dir, map[string]string{"data/images/x.json": "key of " + copyOf})
		return dir
	}
	refused := func(what, dir, want string) {
		t.Helper()
		if _, _, err := f.ship(t, dir, nil); err == nil || !strings.Contains(err.Error(), "data/images/x.json has the content "+want+", which exclude keeps on this machine") {
			t.Errorf("%s: %v\nwant %s", what, err, want)
		}
		f.nothingLeft(t, what)
	}
	dir := project("tools")
	refused("one git ignores", dir, "of tools/key.txt")
	if err := os.Remove(filepath.Join(dir, "tools", "key.txt")); err != nil {
		t.Fatal(err)
	}
	refused("moved out of it", dir, "that tools/key.txt had in an earlier commit")
	refused("one deeper", project("tools/deep"), "of tools/deep/key.txt")
	dir = project("tools")
	write(t, dir, map[string]string{".gitignore": "/data/\n"})
	gitIn(t, dir, "add", "tools") // as a submodule that nobody declared
	refused("one in the index", dir, "of tools/key.txt")

	// A worktree of this clone may have the same data folder.
	dir = dataProject(t, 2)
	gitIn(t, dir, "worktree", "add", "-q", "trees/agent")
	write(t, dir, map[string]string{"takt.yml": "exclude: [trees/, notes.txt]\ndata: data/images\n", "notes.txt": "x", "trees/agent/data/images/a.jpg": picture(0)})
	if _, _, err := f.ship(t, dir, nil); err != nil {
		t.Errorf("a worktree with the same data: %v", err)
	}
}

// A file that takt.yml reads a secret from isn't sent as data, by its name or
// by what it holds: it would travel and be kept unsealed.
func TestSecretFilesAreNoData(t *testing.T) {
	f := newDataFleet(t)
	refused := func(what, dir, want string) {
		t.Helper()
		if _, _, err := f.ship(t, dir, nil); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "0123abcd") {
			t.Errorf("%s: %v\nwant %s", what, err, want)
		}
		f.nothingLeft(t, what)
	}
	const yml = "secrets: { RAILS_MASTER_KEY: { from_file: config/master.key } }\n"
	dir := dataProject(t, 2)
	write(t, dir, map[string]string{".gitignore": "/data/\n/config/\n", "takt.yml": yml + "data: config\n", "config/master.key": "0123abcd", "config/a.txt": "a"})
	refused("its folder", dir, "the data folder config holds config/master.key, from which takt.yml reads the secret RAILS_MASTER_KEY")

	const copied = "data/images/1/k.txt has the content of config/master.key, from which takt.yml reads the secret RAILS_MASTER_KEY"
	write(t, dir, map[string]string{"takt.yml": yml + "data: data/images\n", "data/images/1/k.txt": "0123abcd"})
	refused("a copy", dir, copied)
	for _, copy := range []string{"0123abcd\n", " 0123abcd\r\n\r\n"} { // the job gets it without
		write(t, dir, map[string]string{"data/images/1/k.txt": copy})
		refused(fmt.Sprintf("a copy that is %q", copy), dir, copied)
	}
	write(t, dir, map[string]string{"config/master.key": "0123abcd\n", "data/images/1/k.txt": "0123abcd"})
	refused("a copy without the line's end", dir, copied)
	gitIn(t, dir, "commit", "-qam", "secrets")
	tree := filepath.Join(filepath.Dir(dir), "agent")
	gitIn(t, dir, "worktree", "add", "-q", tree)
	refused("a copy, from a worktree", tree, copied)

	// Another job's secret, and one that only another branch names.
	write(t, dir, map[string]string{"takt.yml": "data: data/images\njobs: { deploy: { run: x, " + strings.TrimSpace(yml) + " } }\n"})
	refused("another job's", dir, copied)
	gitIn(t, dir, "commit", "-qam", "for one job")
	gitIn(t, dir, "worktree", "remove", "--force", tree)
	gitIn(t, dir, "branch", "-q", "newer")
	write(t, dir, map[string]string{"takt.yml": "data: data/images\n"})
	gitIn(t, dir, "commit", "-qam", "none here")
	refused("another branch's", dir, "data/images/1/k.txt has the content of config/master.key, from which the takt.yml of the branch ")

	write(t, dir, map[string]string{"data/images/1/k.txt": "89abcdef"})
	if _, _, err := f.ship(t, dir, nil); err != nil {
		t.Errorf("of the same size: %v", err)
	}
	write(t, dir, map[string]string{"config/master.key": "{}\n", "data/images/1/k.txt": "{}"})
	if _, _, err := f.ship(t, dir, nil); err != nil {
		t.Errorf("one that says nothing: %v", err)
	}
}

// data in a takt.yml below the repository's top is relative to that file.
func TestDataOfAProjectBelowTheTop(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 3)
	write(t, dir, map[string]string{".gitignore": "data/\n", "takt.yml": "image: x\n", "app/takt.yml": "data: data/images\n", "app/data/images/own.jpg": "own"})
	j, _, err := f.ship(t, filepath.Join(dir, "app"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if came := f.arrived(); !slices.Equal(j.DataDirs, []string{"app/data/images"}) || j.Data[0].Files != 1 || came[shaOf("own")] != 1 || len(came) != 1 {
		t.Errorf("%q %+v, %d came", j.DataDirs, j.Data, len(came))
	}
}

func pushData(f *dataFleet, dir string, change func(*model.Job)) (model.Job, []string, error) {
	ctx, cancel := context.WithTimeout(WithDataOptions(context.Background(), DataOptions{Alone: true}), time.Minute)
	defer cancel()
	ctx, notes := WithNotes(ctx)
	j := model.Job{Command: "true", WorkDir: dir}
	change(&j)
	err := f.cl.PushData(ctx, &j)
	return j, notes.Lines(), err
}

// A job on Windows itself needs names that Windows has, and room for a copy
// of its own.
func TestDataForAJobOnWindowsItself(t *testing.T) {
	f := newDataFleet(t)
	f.change = func(m *model.Machine) {
		m.OS, m.Features = "windows", append(m.Features, "windows", "linux-vm", "mxc")
	}
	f.link()
	f.join(t)
	waitFor(t, "win-pc to be a Windows machine", 30*time.Second, func() bool {
		m, _, _ := f.c.store.GetMachine("win-pc")
		return m.OS == "windows" && m.HasFeature("windows")
	})
	dir := dataProject(t, 3)
	windows := func(j *model.Job) { j.Needs.Features = []string{"windows"} }
	if _, _, err := pushData(f, dir, windows); err != nil {
		t.Fatal(err)
	}
	if len(f.extra) == 0 || slices.ContainsFunc(f.extra, func(n string) bool { return n != "33" }) {
		t.Errorf("room for a copy of 33 bytes, asked for %q", f.extra)
	}
	f.arrived()
	if runtime.GOOS == "windows" {
		return // it has no such name
	}
	write(t, dir, map[string]string{"data/images/aux.txt": "x"})
	if _, _, err := pushData(f, dir, windows); err == nil || !strings.Contains(err.Error(), "data/images/aux.txt can't exist on Windows") {
		t.Errorf("got %v", err)
	}
	if n := len(f.arrived()); n > 0 {
		t.Errorf("%d files were sent", n)
	}
}

// The data of a GPU job goes to a machine with CUDA, though the job only says
// how much GPU memory it takes, or its devcontainer that it wants a GPU.
func TestDataOfAGPUJobGoesWhereItsGPUIs(t *testing.T) {
	f := newDataFleetOf(t, "a-server") // the first by name, with a GPU of another kind
	f.change = func(m *model.Machine) {
		m.Features = append(m.Features, "rocm")
		m.GPUs = []model.GPU{{Vendor: "amd", MemMB: 16384, Caps: []string{"rocm"}}}
	}
	f.link()
	f.join(t)
	waitFor(t, "a-server to have its GPU", 30*time.Second, func() bool {
		m, _, _ := f.c.store.GetMachine("a-server")
		return m.Online && m.HasFeature("rocm")
	})
	g := &dataFleet{c: f.c, cl: f.cl, cfg: f.cfg, name: "win-pc", pc: newFakeWorker(), came: map[string]int{}, calls: map[string]int{}, looks: map[int]int{}, asks: map[int]int{}}
	g.change = func(m *model.Machine) {
		m.Features = append(m.Features, "cuda")
		m.GPUs, m.Docker.GPU = []model.GPU{{Vendor: "nvidia", MemMB: 8192, Caps: []string{"cuda"}}}, true
	}
	g.join(t)
	push := func(what, dir string, change func(*model.Job)) {
		t.Helper()
		_, notes, err := pushData(f, dir, change)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if n := len(f.arrived()); n > 0 || !says(notes, "data/images: on win-pc: ") {
			t.Errorf("%s: %d files went to the machine without CUDA: %q", what, n, notes)
		}
	}
	push("GPU memory", dataProject(t, 3), func(j *model.Job) { j.Needs.GPUMemMB = 4096 })
	dir := dataProject(t, 4)
	write(t, dir, map[string]string{".devcontainer/devcontainer.json": `{"image": "x", "hostRequirements": {"gpu": true}}`})
	push("its devcontainer", dir, func(*model.Job) {})
}

// Who can't wait doesn't wait for a machine to wake either.
func TestDataWaitsForAMachineToWake(t *testing.T) {
	setHome(t, realTempDir(t))
	dir := dataProject(t, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/machines":
			_ = json.NewEncoder(w).Encode([]model.Machine{dataMachine("win-pc", nil)})
		case "/data/plan":
			_ = json.NewEncoder(w).Encode(DataPlan{Machine: "win-pc", Side: model.DataOnHost, Waking: true, Wait: "waking win-pc"})
		default:
			t.Errorf("a call to %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := dataAskEvery
	dataAskEvery = 10 * time.Millisecond
	t.Cleanup(func() { dataAskEvery = old })
	cl := &Client{base: srv.URL, http: srv.Client(), where: "test"}
	for _, counts := range []bool{true, false} {
		ctx, cancel := context.WithTimeout(WithDataOptions(context.Background(), DataOptions{HandBack: 50 * time.Millisecond, WakeCounts: counts}), 2*time.Second)
		err := cl.PushData(ctx, &model.Job{Command: "x", WorkDir: dir})
		cancel()
		var waits *DataWaitError
		if counts && (!errors.As(err, &waits) || err.Error() != "nothing was submitted: win-pc is still waking up. Try again in a minute") {
			t.Errorf("got %v", err)
		}
		if !counts && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("one who can wait: %v", err)
		}
	}
}
