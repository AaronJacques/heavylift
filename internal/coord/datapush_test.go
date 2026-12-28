package coord

import (
	"bytes"
	"context"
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
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// dataFleet is a coordinator with a machine that takes container jobs and
// keeps data folders as a real one does, and a laptop that submits to it.
type dataFleet struct {
	c   *Coordinator
	cl  *Client
	cfg link.WorkerConfig
	pc  *fakeWorker
	// name is the machine's.
	name string

	// change is what the machine's probe says beside the usual.
	change func(*model.Machine)
	// slow is how long each 64 KB of a pack take, to a worker that reads it.
	slow time.Duration

	mu    sync.Mutex
	extra []string       // what data-missing was asked to have room for besides
	looks map[int]int    // how often it was asked for no room, by the files named
	asks  map[int]int    // and how often for some
	bytes int            // that came in packs
	came  map[string]int // files, or pieces of one, that arrived, by hash
	packs int
	calls map[string]int
	// onPut runs as the nth pack comes, from 1 on, before any of it is read.
	onPut func(n int) error
	// onMid runs in the midst of the nth pack, one of more than 64 KB: the
	// machine is at its file then, and another pack finds that in use.
	onMid func(n int)
	link  context.CancelFunc
}

func newDataFleet(t *testing.T) *dataFleet { return newDataFleetOf(t, "win-pc") }

// newDataFleetOf is one whose only machine is name: "gpubox" is the one that
// submits.
func newDataFleetOf(t *testing.T, name string) *dataFleet {
	t.Helper()
	setHome(t, realTempDir(t))
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	min, max, ask, awake := dataPauseMin, dataPauseMax, dataAskEvery, stayAwake
	dataPauseMin, dataPauseMax, dataAskEvery, stayAwake = 10*time.Millisecond, 100*time.Millisecond, 20*time.Millisecond, func() func() { return func() {} }
	t.Cleanup(func() { dataPauseMin, dataPauseMax, dataAskEvery, stayAwake = min, max, ask, awake })
	c, cfg := remoteFleet(t)
	f := &dataFleet{c: c, cl: NewRemoteClient(cfg), cfg: cfg, name: name, pc: newFakeWorker(), came: map[string]int{}, calls: map[string]int{}, looks: map[int]int{}, asks: map[int]int{}}
	f.join(t)
	return f
}

func (f *dataFleet) join(t *testing.T) {
	t.Helper()
	calls := f.pc.calls(f.name)
	calls["probe"] = func(context.Context, []string, io.Reader, io.Writer) (any, error) {
		return dataMachine(f.name, func(m *model.Machine) {
			m.Version, m.Data = model.BuildVersion, worker.DataHoldings()
			if f.change != nil {
				f.change(m)
			}
		}), nil
	}
	for _, name := range []string{"data-missing", "data-commit", "data-verify"} {
		call := calls[name]
		calls[name] = func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
			f.mu.Lock()
			f.calls[name]++
			if name == "data-missing" && len(args) > 2 {
				f.extra = append(f.extra, args[2])
			}
			f.mu.Unlock()
			if name == "data-missing" {
				raw, err := io.ReadAll(in)
				if err != nil {
					return nil, err
				}
				in = bytes.NewReader(raw)
				if m, err := dataset.ParseManifest(bytes.NewReader(raw)); err == nil {
					f.mu.Lock()
					if len(args) > 2 && args[2] == worker.DataLook {
						f.looks[len(m.Files)]++
					} else {
						f.asks[len(m.Files)]++
					}
					f.mu.Unlock()
				}
			}
			return call(ctx, args, in, out)
		}
	}
	put := calls["data-put"]
	calls["data-put"] = func(ctx context.Context, args []string, in io.Reader, out io.Writer) (any, error) {
		f.mu.Lock()
		f.packs++
		n, on := f.packs, f.onPut
		f.mu.Unlock()
		if on != nil {
			if err := on(n); err != nil {
				return nil, err
			}
		}
		if f.slow > 0 {
			in = &slowReader{in, f.slow}
		}
		if f.onMid != nil {
			in = &midReader{Reader: in, mid: func() { f.onMid(n) }}
		}
		var pack bytes.Buffer
		res, err := put(ctx, args, io.TeeReader(in, &pack), out)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.bytes += pack.Len()
		_, _ = pack.ReadString('\n') // its header
		for {
			var sha string
			var size, offset, length int
			if n, _ := fmt.Fscanf(&pack, "%64s %d %d %d\n", &sha, &size, &offset, &length); n != 4 {
				break
			}
			if len(pack.Next(length)) == length {
				f.came[sha]++
			}
		}
		return res, err
	}
	if f.name != f.cfg.Name {
		f.link = linkWorkerCalls(t, f.c, f.name, false, calls)
		return
	}
	// The submitter's own worker, with the one token they share.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f.link = cancel
	hello := link.Hello{Machine: f.name, Version: model.BuildVersion, OS: workerOS(), Arch: runtime.GOARCH}
	go func() { _ = link.Serve(ctx, f.cfg, hello, link.Handler(calls), func(string, ...any) {}) }()
	waitFor(t, f.name+" to connect", 30*time.Second, func() bool {
		m, ok, _ := f.c.store.GetMachine(f.name)
		return ok && m.Online && f.c.hub.Connected(f.name)
	})
}

type slowReader struct {
	io.Reader
	each time.Duration
}

func (r *slowReader) Read(p []byte) (int, error) {
	time.Sleep(r.each)
	return r.Reader.Read(p[:min(len(p), 64<<10)])
}

// midReader calls mid once more than 64 KB were read: a store reads through a
// buffer of that size, so it is at the file's content by then.
type midReader struct {
	io.Reader
	mid func()
	got int
}

func (r *midReader) Read(p []byte) (int, error) {
	if r.mid != nil && r.got > 64<<10 {
		r.mid()
		r.mid = nil
	}
	n, err := r.Reader.Read(p)
	r.got += n
	return n, err
}

// arrived is what came since the last look: how often each content did.
func (f *dataFleet) arrived() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	came := f.came
	f.came, f.packs = map[string]int{}, 0
	return came
}

func (f *dataFleet) hook(on func(n int) error) {
	f.mu.Lock()
	f.packs, f.onPut = 0, on
	f.mu.Unlock()
}

// nothingLeft fails when anything of a project reached the coordinator.
func (f *dataFleet) nothingLeft(t *testing.T, what string) {
	t.Helper()
	if n := len(f.arrived()); n > 0 {
		t.Errorf("%s: %d data files left the machine", what, n)
	}
	if repos, _ := os.ReadDir(filepath.Join(f.c.stateDir, "repos")); len(repos) > 0 {
		t.Errorf("%s: a snapshot left the machine", what)
	}
}

func (f *dataFleet) ship(t *testing.T, dir string, change func(*model.Job)) (model.Job, []string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return f.shipIn(ctx, dir, change)
}

func (f *dataFleet) shipIn(ctx context.Context, dir string, change func(*model.Job)) (model.Job, []string, error) {
	ctx, notes := WithNotes(ctx)
	j := model.Job{Command: "python train.py", WorkDir: dir, Detached: true}
	if change != nil {
		change(&j)
	}
	err := f.cl.Ship(ctx, &j)
	return j, notes.Lines(), err
}

// dataProject is a project with an image, and n pictures git ignores in
// data/images.
func dataProject(t *testing.T, n int) string {
	t.Helper()
	dir := filepath.Join(realTempDir(t), "webapp")
	gitRepoAt(t, dir, map[string]string{"Dockerfile": "FROM alpine\n", ".gitignore": "/data/\n", "takt.yml": "data: data/images\n"})
	for i := range n {
		write(t, dir, map[string]string{fmt.Sprintf("data/images/%d/%03d.jpg", i%3, i): picture(i)})
	}
	return dir
}

func picture(i int) string { return fmt.Sprintf("picture %03d", i) }

func says(lines []string, want string) bool {
	return slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, want) })
}

// The first run sends all of the folder, the second nothing, and one after a
// change what changed. The submitter reads it, and so does whoever looks
// into the job's log.
func TestDataEndToEnd(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 12)
	run := func(files, sent int, bytes string) string {
		t.Helper()
		j, notes, err := f.ship(t, dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		came := f.arrived()
		if len(came) != sent {
			t.Errorf("%d contents came, want %d", len(came), sent)
		}
		for sha, n := range came {
			if n != 1 {
				t.Errorf("%s came %d times", sha, n)
			}
		}
		want := fmt.Sprintf("checked, %d sent (%s), %d already there", sent, bytes, files-sent)
		if !says(notes, "data/images: on win-pc: "+fmt.Sprint(files)+" files (") || !says(notes, want) {
			t.Errorf("no %q in %q", want, notes)
		}
		if len(j.Data) != 1 || !slices.Equal(j.DataDirs, []string{"data/images"}) || j.Data[0].Path != "data/images" || j.Data[0].Files != files || j.Data[0].SentFiles != sent {
			t.Errorf("the job says %+v of %q", j.Data, j.DataDirs)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		started := len(f.pc.starts())
		j, err = f.cl.Submit(ctx, j)
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the job to start", 20*time.Second, func() bool { return len(f.pc.starts()) > started })
		f.pc.end(f.pc.starts()[started], worker.ExecResult{})
		if done, err := f.cl.Wait(ctx, j.ID); err != nil || done.State != model.StateDone {
			t.Fatalf("%+v %v", done, err)
		}
		if log, err := f.cl.Logs(ctx, j.ID); err != nil || !strings.Contains(log, "takt: data/images: "+fmt.Sprint(files)+" files (") || !strings.Contains(log, want) {
			t.Errorf("the job's log says %q %v", log, err)
		}
		return j.Data[0].ID
	}
	first := run(12, 12, "132 B")
	if again := run(12, 0, "0 B"); again != first {
		t.Error("the same folder is another data set")
	}
	write(t, dir, map[string]string{"data/images/1/004.jpg": "another one"})
	if changed := run(12, 1, "11 B"); changed == first {
		t.Error("a changed folder is the same data set")
	}
	// Moved and gone: nothing new.
	if err := os.Rename(filepath.Join(dir, "data/images/0/000.jpg"), filepath.Join(dir, "data/images/0/first.jpg")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "data/images/1/001.jpg")); err != nil {
		t.Fatal(err)
	}
	run(11, 0, "0 B")
	if ups := f.c.Uploads(); len(ups) > 0 {
		t.Errorf("still on their way: %+v", ups)
	}
}

// A job without data folders asks for nothing more than it did.
func TestNoDataNoQuestion(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 1)
	write(t, dir, map[string]string{"takt.yml": "jobs:\n  train: {run: x, data: data/images}\n  lint: {run: y}\n"})
	j, notes, err := f.ship(t, dir, func(j *model.Job) { j.NamedJob = "lint" })
	if err != nil || len(j.Data)+len(j.DataDirs) > 0 || says(notes, "data/") || len(f.calls) > 0 {
		t.Errorf("%+v %q %v %v", j.Data, notes, f.calls, err)
	}
	if j, _, err := f.ship(t, dir, func(j *model.Job) { j.NamedJob = "train" }); err != nil || len(j.Data) != 1 {
		t.Errorf("the job that has them: %+v %v", j.Data, err)
	}
}

func TestDataRefusesFilesGitWouldShip(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 3)
	refused := func(what, want string, change func(*model.Job)) {
		t.Helper()
		if _, _, err := f.ship(t, dir, change); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v\nwant %s", what, err, want)
		}
		f.nothingLeft(t, what)
	}
	write(t, dir, map[string]string{".gitignore": "*.log\n"})
	refused("not ignored", "data/images has files git doesn't ignore (first: data/images/0/000.jpg), so they would travel twice: add data/images/ to .gitignore", nil)
	write(t, dir, map[string]string{".gitignore": "/data/\n"})
	refused("artifacts", "artifacts data/images/out/*.png is in the data folder data/images", func(j *model.Job) { j.Artifacts = []string{"data/images/out/*.png"} })
	write(t, dir, map[string]string{"src/a.py": "x"})
	refused("artifacts from a folder below", "artifacts ../data/images is in the data folder", func(j *model.Job) {
		j.WorkDir, j.Artifacts = filepath.Join(dir, "src"), []string{"../data/images"}
	})
	write(t, dir, map[string]string{"takt.yml": "data: data/none\n"})
	refused("missing", "data in takt.yml: data/none doesn't exist", nil)
	write(t, dir, map[string]string{"takt.yml": "data: data/images/0/000.jpg\n"})
	refused("a file", "data/images/0/000.jpg is a file", nil)
	write(t, dir, map[string]string{"takt.yml": "data: data/images\n", "data/images/.env": "A=1\n"})
	refused("a key", "data/images holds files that look like keys or passwords: data/images/.env", nil)
	if err := os.Remove(filepath.Join(dir, "data/images/.env")); err != nil {
		t.Fatal(err)
	}

	lib := gitRepo(t, map[string]string{"a.c": "int x;\n", ".gitignore": "raw/\n"})
	gitIn(t, dir, "submodule", "-q", "add", lib, "vendor/lib")
	write(t, dir, map[string]string{"vendor/lib/raw/a": "a", "takt.yml": "data: vendor/lib/raw\n"})
	refused("in a submodule", "vendor/lib/raw and the submodule vendor/lib lie in one another", nil)

	// Versioned files in the folder belong to it.
	write(t, dir, map[string]string{"takt.yml": "data: data/images\n"})
	gitIn(t, dir, "add", "-f", "data/images/0/000.jpg")
	if j, _, err := f.ship(t, dir, nil); err != nil || j.Data[0].Files != 3 {
		t.Errorf("a versioned file: %+v %v", j.Data, err)
	}
}

// What exclude names never leaves as data either, wherever the list is, and
// no link leads out of the folder.
func TestExcludeWinsOverData(t *testing.T) {
	f := newDataFleet(t)
	for name, list := range map[string]string{"here": "exclude: patients/\ndata: data/images\n", "in another branch": "data: data/images\n"} {
		dir := dataProject(t, 3)
		write(t, dir, map[string]string{"data/images/Patients/ada.jpg": "MARK"})
		if name != "here" {
			gitIn(t, dir, "checkout", "-q", "-b", "newer")
			write(t, dir, map[string]string{"takt.yml": "exclude: patients/\n"})
			gitIn(t, dir, "commit", "-qam", "keep them")
			gitIn(t, dir, "checkout", "-q", "-")
		}
		write(t, dir, map[string]string{"takt.yml": list})
		_, _, err := f.ship(t, dir, nil)
		if want := "exclude keeps files of the data folder data/images on this machine: data/images/Patients/ada.jpg (1 in all)"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a list %s: %v", name, err)
		}
		if index, _ := os.ReadDir(submitterDir("data-index")); len(index) > 0 {
			t.Errorf("a list %s: the files were read", name)
		}
		f.nothingLeft(t, "a list "+name)
	}
	dir := dataProject(t, 3)
	out := filepath.Join(filepath.Dir(dir), "secret")
	write(t, filepath.Dir(dir), map[string]string{"secret/a.jpg": "MARK"})
	if err := os.Symlink(out, filepath.Join(dir, "data/images/more")); err != nil {
		t.Skip(err)
	}
	if _, _, err := f.ship(t, dir, nil); err == nil || !strings.Contains(err.Error(), "data/images/more is a symbolic link, which Takt never follows") {
		t.Errorf("a link: %v", err)
	}
	f.nothingLeft(t, "a link")
}

// An agent's worktree has none of what git ignores: the data comes from the
// main checkout.
func TestDataFromMainCheckout(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 4)
	tree := filepath.Join(filepath.Dir(dir), "agent")
	gitIn(t, dir, "worktree", "add", "-q", tree)
	j, notes, err := f.ship(t, tree, nil)
	if err != nil || j.Data[0].Files != 4 || !says(notes, "data/images: using the main checkout's copy") {
		t.Fatalf("%+v %q %v", j.Data, notes, err)
	}
	// Its own, once it has some.
	write(t, tree, map[string]string{"data/images/own.jpg": "own"})
	if j, notes, err := f.ship(t, tree, nil); err != nil || j.Data[0].Files != 1 || says(notes, "main checkout") {
		t.Errorf("its own: %+v %q %v", j.Data, notes, err)
	}
	// Versioned files here and ignored ones there would mix two branches.
	if err := os.RemoveAll(filepath.Join(tree, "data")); err != nil {
		t.Fatal(err)
	}
	write(t, tree, map[string]string{"data/images/.gitkeep": ""})
	gitIn(t, tree, "add", "-f", "data/images/.gitkeep")
	if _, _, err := f.ship(t, tree, nil); err == nil || !strings.Contains(err.Error(), "declare the ignored folder inside it, such as data/images/raw") {
		t.Errorf("a mix: %v", err)
	}
}

// smallPacks has a pack hold little, so a few files take many.
func smallPacks(t *testing.T, size int64) {
	old := dataset.MaxPackBytes
	dataset.MaxPackBytes = size
	t.Cleanup(func() { dataset.MaxPackBytes = old })
}

// The machine's link breaks in the middle: the transfer goes on by itself
// once it is back, and what arrived isn't sent again.
func TestDataPushResumesAfterLinkDrop(t *testing.T) {
	smallPacks(t, 22) // two pictures
	f := newDataFleet(t)
	dir := dataProject(t, 20)
	f.hook(func(n int) error {
		if n == 3 {
			f.link()
			go func() {
				time.Sleep(200 * time.Millisecond)
				f.join(t)
			}()
			return errors.New("the machine is gone")
		}
		return nil
	})
	j, _, err := f.ship(t, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if j.Data[0].SentFiles != 20 || j.Data[0].SentBytes != 220 {
		t.Errorf("sent %+v", j.Data[0])
	}
	twice := 0
	came := f.arrived()
	for _, n := range came {
		if n > 1 {
			twice++
		}
	}
	// The pack beside the broken one may have arrived with its answer lost.
	if len(came) != 20 || twice > 2 {
		t.Errorf("%d contents came, %d of them again", len(came), twice)
	}
}

// Stopped in the middle, the next run goes on where that one was. Files too
// big for one pack go in pieces, in order.
func TestDataPushGoesOnInTheNextRun(t *testing.T) {
	const big = 3<<20 + 5
	smallPacks(t, 1<<20)
	f := newDataFleet(t)
	dir := dataProject(t, 3)
	write(t, dir, map[string]string{"data/images/a.bin": strings.Repeat("a", 9<<20+3), "data/images/b.bin": strings.Repeat("b", big)})
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	f.hook(func(n int) error {
		if n == 6 {
			stop()
		}
		return nil
	})
	if _, _, err := f.shipIn(ctx, dir, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped: %v", err)
	}
	if jobs, _ := f.c.store.ListJobsByStates(model.StateQueued, model.StateRunning); len(jobs) > 0 {
		t.Errorf("a job was submitted: %+v", jobs)
	}
	f.hook(nil)
	f.arrived()
	waitFor(t, "the last pack to end", 10*time.Second, func() bool { return len(f.c.data.slots) == 0 })
	j, _, err := f.ship(t, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	all := int64(9<<20 + 3 + big + 33)
	if d := j.Data[0]; d.Bytes != all || d.SentBytes > all-(3<<20) || d.SentBytes < 1<<20 {
		t.Errorf("the second run sent %d of %d bytes", d.SentBytes, d.Bytes)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if j, _, err = f.ship(t, dir, nil); err != nil || j.Data[0].SentFiles != 0 {
		t.Errorf("the third: %+v %v", j.Data, err)
	}
	l, err := dataset.Scan(dir, "data/images")
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.Hash(ctx, dataset.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if found, err := f.cl.DataVerify(ctx, DataTarget{"win-pc", model.DataOnHost}, r.Manifest); err != nil || found.Damaged != 0 || found.Files != 5 {
		t.Errorf("what arrived: %+v %v", found, err)
	}
}

// A file that never holds still is not sent, and its job not submitted: no
// data set is ever half of one state and half of another.
func TestDataChangingWhileSent(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 3)
	n := 0
	change := func() {
		n++
		time.Sleep(20 * time.Millisecond)
		write(t, dir, map[string]string{"data/images/1/001.jpg": fmt.Sprintf("state %05d", n)})
	}
	// Every answer about what is missing comes just before it is sent.
	calls := 0
	old := dataAsked
	dataAsked = func() {
		if calls++; calls <= 2 || n >= 100 {
			change()
		}
	}
	t.Cleanup(func() { dataAsked = old })
	j, notes, err := f.ship(t, dir, nil)
	if err != nil || j.Data[0].Files != 3 {
		t.Fatalf("it settled after two changes: %+v %q %v", j.Data, notes, err)
	}
	if _, ok := f.arrived()[shaOf("state 00002")]; !ok {
		t.Error("its last state didn't come")
	}
	n, calls = 100, 0
	change() // else all of it is there
	if _, _, err := f.ship(t, dir, nil); err == nil || !strings.Contains(err.Error(), "data/images/1/001.jpg keeps changing while Takt reads it: stop what writes it, then run again") {
		t.Errorf("it never settles: %v", err)
	}
	if calls != dataReads {
		t.Errorf("tried %d times", calls)
	}
}

// Two agents start a job each at the same time: one of them sends the data.
func TestTwoRunsSendDataOnce(t *testing.T) {
	smallPacks(t, 22)
	f := newDataFleet(t)
	dir := dataProject(t, 20)
	f.hook(func(int) error { time.Sleep(20 * time.Millisecond); return nil })
	var wg sync.WaitGroup
	sent := make([]int, 2)
	for i := range sent {
		wg.Go(func() {
			j, _, err := f.ship(t, dir, nil)
			if err != nil {
				t.Error(err)
				return
			}
			sent[i] = j.Data[0].SentFiles
		})
	}
	wg.Wait()
	if sent[0]+sent[1] != 20 || sent[0]*sent[1] != 0 {
		t.Errorf("they sent %v files", sent)
	}
	for sha, n := range f.arrived() {
		if n != 1 {
			t.Errorf("%s came %d times", sha, n)
		}
	}
	if locks, _ := os.ReadDir(submitterDir("data-locks")); len(locks) > 0 {
		t.Errorf("locks left: %v", locks)
	}
}

// An older coordinator says so before the files are read.
func TestDataWithOlderCoordinator(t *testing.T) {
	setHome(t, realTempDir(t))
	dir := dataProject(t, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Takt-Version", "v0.1.0")
		if r.URL.Path == "/machines" {
			_, _ = w.Write([]byte("[]"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	cl := &Client{base: srv.URL, http: srv.Client(), where: "test"}
	j := model.Job{Command: "x", WorkDir: dir}
	err := cl.Ship(context.Background(), &j)
	var skew *SkewError
	if !errors.As(err, &skew) || !strings.Contains(err.Error(), "/data/plan") {
		t.Errorf("got %v", err)
	}
	if _, err := os.Stat(submitterDir("data-index")); err == nil {
		t.Error("the files were read first")
	}
}

// Who can't wait for gigabytes is told what sends them, and nothing is sent.
func TestTooMuchDataForWhoCannotWait(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 3)
	write(t, dir, map[string]string{"takt.yml": "jobs: {train: {run: x, data: data/images}}\n"})
	named := func(j *model.Job) { j.NamedJob = "train" }
	ctx, cancel := context.WithTimeout(WithDataOptions(context.Background(), DataOptions{Most: 20}), time.Minute)
	defer cancel()
	if _, _, err := f.shipIn(ctx, dir, named); err == nil || err.Error() != `33 B of data/images isn't on win-pc yet: run "takt data push train" in a shell, then submit again` {
		t.Errorf("got %v", err)
	}
	if n := len(f.arrived()); n > 0 {
		t.Errorf("%d files were sent", n)
	}
	if _, _, err := f.ship(t, dir, named); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.shipIn(ctx, dir, named); err != nil {
		t.Errorf("once they are there: %v", err)
	}
}

// With the only machine away, a submit that nobody watches ends and says why;
// nothing was submitted. A machine that has the data is no such case.
func TestDataWaitsForAMachine(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 2)
	f.link()
	waitFor(t, "win-pc to be away", 30*time.Second, func() bool {
		m, _, _ := f.c.store.GetMachine("win-pc")
		return !m.Online
	})
	ctx, cancel := context.WithTimeout(WithDataOptions(context.Background(), DataOptions{HandBack: 100 * time.Millisecond}), time.Minute)
	defer cancel()
	_, _, err := f.shipIn(ctx, dir, nil)
	var waits *DataWaitError
	if !errors.As(err, &waits) || !strings.Contains(err.Error(), "win-pc is offline and doesn't have data/images") {
		t.Fatalf("got %v", err)
	}
	// It comes back while a submit waits.
	var back sync.WaitGroup
	back.Go(func() {
		time.Sleep(200 * time.Millisecond)
		f.join(t)
	})
	if j, _, err := f.ship(t, dir, nil); err != nil || j.Data[0].SentFiles != 2 {
		t.Fatalf("%+v %v", j.Data, err)
	}
	back.Wait()
	f.link()
	waitFor(t, "win-pc to be away again", 30*time.Second, func() bool {
		m, _, _ := f.c.store.GetMachine("win-pc")
		return !m.Online
	})
	if j, notes, err := f.shipIn(ctx, dir, nil); err != nil || len(j.Data) != 1 || j.Data[0].SentFiles != 0 {
		t.Errorf("it has them: %+v %q %v", j.Data, notes, err)
	}
}

// A machine that goes away for good ends the transfer, after a while and
// with a reason; it doesn't count as an unreachable coordinator, for which
// the job would run here.
func TestDataPushGivesUp(t *testing.T) {
	old := dataGiveUp
	dataGiveUp = 500 * time.Millisecond
	t.Cleanup(func() { dataGiveUp = old })
	f := newDataFleet(t)
	dir := dataProject(t, 3)
	f.hook(func(int) error { f.link(); return errors.New("gone") })
	_, _, err := f.ship(t, dir, nil)
	if err == nil || Unreachable(err) || !strings.Contains(err.Error(), "nothing was submitted: win-pc didn't answer for 500ms") {
		t.Errorf("got %v", err)
	}
}

// A pack that nobody takes any more is given up, and sent again.
func TestStalledPackIsSentAgain(t *testing.T) {
	oldStall := sendStall
	sendStall = 300 * time.Millisecond
	t.Cleanup(func() { sendStall = oldStall })
	f := newDataFleet(t)
	dir := dataProject(t, 1)
	write(t, dir, map[string]string{"data/images/big.bin": strings.Repeat("0123456789abcdef", 40<<16)}) // more than the buffers on the way take
	hang := make(chan bool)
	t.Cleanup(func() { close(hang) })
	f.hook(func(n int) error {
		if n == 1 {
			<-hang
		}
		return nil
	})
	if j, _, err := f.ship(t, dir, nil); err != nil || j.Data[0].SentFiles != 2 {
		t.Errorf("%+v %v", j.Data, err)
	}
}

func TestDataProgressLine(t *testing.T) {
	w := &dataWay{at: DataTarget{Machine: "win-pc"}, f: &dataFolder{path: "data/images"}, meter: &speed{}}
	w.total.Store(14 << 30)
	if got := w.progress(); got != "data/images: sending 14.0 GB to win-pc, 0%" {
		t.Error(got)
	}
	now := time.Now()
	w.meter.seen = []speedAt{{now.Add(-10 * time.Second), 5 << 30}}
	w.there.Store(5<<30 + 780<<20)
	w.flying.Store(0)
	if got := w.progress(); got != "data/images: sending 14.0 GB to win-pc, 41%, 78.0 MB/s, about 2 min left" {
		t.Error(got)
	}
}

// The machine that submits may run the job itself. Its worker gets the data
// without a byte sent, and what changes in the folder later doesn't reach it.
func TestSeedingSendsNothing(t *testing.T) {
	f := newDataFleetOf(t, "gpubox")
	dir := dataProject(t, 6)
	j, notes, err := f.ship(t, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "darwin" && j.Data[0].SentFiles == 6 {
		t.Skip("this disk can't clone files")
	}
	if n := len(f.arrived()); n > 0 || j.Data[0].SentFiles != 0 || !says(notes, "data/images: on gpubox: 6 files (66 B) checked, 0 sent (0 B), 6 already there") {
		t.Errorf("%d files were sent: %+v %q", n, j.Data, notes)
	}
	m, _, _ := f.c.store.GetMachine("gpubox")
	if len(m.Data) != 1 || m.Data[0].ID != j.Data[0].ID || !m.Data[0].Seeded || m.Data[0].Label != "data/images" {
		t.Errorf("the machine has %+v", m.Data)
	}
	l, err := dataset.Scan(dir, "data/images")
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.Hash(context.Background(), dataset.Options{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, map[string]string{"data/images/1/001.jpg": "another one"})
	if found, err := f.cl.DataVerify(context.Background(), DataTarget{"gpubox", model.DataOnHost}, r.Manifest); err != nil || found.Damaged != 0 {
		t.Errorf("a change in the folder reached the worker: %+v %v", found, err)
	}
	if j, _, err := f.ship(t, dir, nil); err != nil || j.Data[0].SentFiles != 0 || j.Data[0].ID == m.Data[0].ID || len(f.arrived()) > 0 {
		t.Errorf("after a change: %+v %v", j.Data, err)
	}
}

// Where the worker keeps its data elsewhere, the folder is sent there.
func TestAWorkerWithAnotherStoreIsSentItsData(t *testing.T) {
	f := newDataFleetOf(t, "gpubox")
	dir := dataProject(t, 3)
	theirs, ours := os.Getenv("TAKT_CACHE_DIR"), t.TempDir()
	old := seedData
	seedData = func() *worker.SeededData {
		// Only while it looks: the worker of this test runs in this process.
		t.Setenv("TAKT_CACHE_DIR", ours)
		defer t.Setenv("TAKT_CACHE_DIR", theirs)
		return worker.SeedData()
	}
	t.Cleanup(func() { seedData = old })
	if j, _, err := f.ship(t, dir, nil); err != nil || j.Data[0].SentFiles != 3 {
		t.Errorf("%+v %v", j.Data, err)
	}
	if left, _ := filepath.Glob(filepath.Join(ours, "data", "*")); len(left) > 0 {
		t.Errorf("left where no worker looks: %q", left)
	}
}

// A full check reads both ends: a file changed there with its size and time
// kept is found and sent again, one changed here in the same way too.
func TestDataPushVerify(t *testing.T) {
	f := newDataFleet(t)
	dir := dataProject(t, 5)
	push := func(verify bool) (model.Job, []string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ctx, notes := WithNotes(WithDataOptions(ctx, DataOptions{Alone: true, Verify: verify}))
		j := model.Job{Command: "true", WorkDir: dir}
		if err := f.cl.PushData(ctx, &j); err != nil {
			t.Fatal(err)
		}
		return j, notes.Lines()
	}
	if j, _ := push(false); j.Data[0].SentFiles != 5 {
		t.Fatalf("%+v", j.Data)
	}
	if jobs, _ := f.c.store.ListJobsByStates(model.StateQueued, model.StateRunning, model.StateDone); len(jobs) > 0 {
		t.Errorf("a job was submitted: %+v", jobs)
	}
	if repos, _ := os.ReadDir(filepath.Join(f.c.stateDir, "repos")); len(repos) > 0 {
		t.Error("a snapshot was sent")
	}
	_, notes := push(true)
	if !says(notes, "data/images: 5 files (55 B) checked, 5 hashed") || !says(notes, "data/images: win-pc read all 5 files (55 B), 0 damaged") {
		t.Errorf("a whole one: %q", notes)
	}
	sha := shaOf(picture(2))
	blob := filepath.Join(os.Getenv("TAKT_CACHE_DIR"), "data", "blobs", sha[:2], sha)
	info, err := os.Stat(blob)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blob, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, []byte("PICTURE 002"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(blob, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	f.arrived()
	if j, _ := push(false); j.Data[0].SentFiles != 0 {
		t.Errorf("a quick look found it: %+v", j.Data)
	}
	j, notes := push(true)
	if came := f.arrived(); j.Data[0].SentFiles != 1 || came[sha] != 1 || len(came) != 1 || !says(notes, "win-pc read all 5 files (55 B), 1 damaged") {
		t.Errorf("%+v %v %q", j.Data, came, notes)
	}
	if b, _ := os.ReadFile(blob); string(b) != picture(2) {
		t.Errorf("it holds %q", b)
	}
	if _, notes := push(true); !says(notes, "0 damaged") {
		t.Errorf("afterwards: %q", notes)
	}
}
