package coord

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"takt.now/takt/internal/dataset"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/worker"
)

// testData is a data folder of small files, by path.
type testData map[string]string

func (d testData) manifest(t *testing.T) dataset.Manifest {
	t.Helper()
	var files []dataset.File
	for p, body := range d {
		files = append(files, dataset.File{Path: p, Size: int64(len(body)), SHA256: shaOf(body)})
	}
	m, err := dataset.NewManifest(files)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func shaOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// pack holds the files want names.
func (d testData) pack(t *testing.T, want []dataset.Wanted) []byte {
	t.Helper()
	var b bytes.Buffer
	w := dataset.NewPackWriter(&b)
	for _, body := range d {
		sha := shaOf(body)
		if slices.ContainsFunc(want, func(w dataset.Wanted) bool { return w.SHA256 == sha }) {
			if err := w.Add(sha, int64(len(body)), 0, int64(len(body)), strings.NewReader(body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func refusedAs(err error) (status int, msg string) {
	var r *RefusedError
	if errors.As(err, &r) {
		return r.Status, r.Msg
	}
	return 0, fmt.Sprint(err)
}

func TestDataGoesThroughToTheWorker(t *testing.T) {
	setHome(t, t.TempDir())
	c, cfg := remoteFleet(t)
	linkWorker(t, c, "win-pc", false)
	cl := NewRemoteClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	d := testData{"a.jpg": "one", "sub/b.jpg": "two", "sub/empty.txt": ""}
	m, at, s := d.manifest(t), DataTarget{"win-pc", model.DataOnHost}, DataSession{Token: "t", Folder: "data/images", Total: 6}
	want, err := cl.DataMissing(ctx, at, m, s, 0)
	if err != nil || len(want) != 2 {
		t.Fatalf("missing %+v %v", want, err)
	}
	if _, still, err := cl.DataCommit(ctx, at, m, s); err != nil || len(still) != 2 {
		t.Fatalf("a set with gaps: %+v %v", still, err)
	}
	put, err := cl.DataPut(ctx, at, s, bytes.NewReader(d.pack(t, want)))
	if err != nil || put.Files != 2 || put.Bytes != 6 {
		t.Fatalf("put %+v %v", put, err)
	}
	if ups := c.Uploads(); len(ups) != 1 || ups[0].Folder != "data/images" || ups[0].To != "win-pc" || ups[0].Submitter != "gpubox" {
		t.Fatalf("between two packs: %+v", ups)
	}
	h, still, err := cl.DataCommit(ctx, at, m, s)
	if err != nil || len(still) != 0 || h.ID != m.ID() || h.Label != "data/images" || h.Files != 3 || h.Side != model.DataOnHost {
		t.Fatalf("commit %+v %+v %v", h, still, err)
	}
	if got, _, _ := c.store.GetMachine("win-pc"); len(got.Data) != 1 || got.Data[0].ID != m.ID() {
		t.Fatalf("the machine has %+v", got.Data)
	}
	if ups := c.Uploads(); len(ups) != 0 {
		t.Fatalf("whole, and still on its way: %+v", ups)
	}
	if want, err := cl.DataMissing(ctx, at, m, s, 0); err != nil || len(want) != 0 {
		t.Fatalf("a second time: %+v %v", want, err)
	}
	if found, err := cl.DataVerify(ctx, at, m); err != nil || found.Files != 3 || found.Damaged != 0 {
		t.Fatalf("verify %+v %v", found, err)
	}
	// The worker's own words, without the call's name.
	if status, msg := refusedAs(second(cl.DataPut(ctx, at, s, strings.NewReader("no pack")))); status != http.StatusConflict || strings.Contains(msg, "data-put") {
		t.Errorf("a broken pack: %d %q", status, msg)
	}
}

func second[T any](_ T, err error) error { return err }

// 2 GB go through while the coordinator, the client and the worker of this
// process hold next to nothing of them.
func TestDataRelayMemoryStaysBounded(t *testing.T) {
	c, cfg := remoteFleet(t)
	calls := testWorkerCalls("win-pc")
	var came atomic.Int64
	calls["data-put"] = func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
		n, err := io.Copy(io.Discard, in)
		came.Add(n)
		return dataset.PutResult{Bytes: n}, err
	}
	linkWorkerCalls(t, c, "win-pc", false, calls)
	files := func() (out []string) {
		_ = filepath.WalkDir(c.stateDir, func(p string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() && !strings.HasPrefix(e.Name(), "takt.db") {
				out = append(out, p)
			}
			return nil
		})
		return out
	}
	before := files()
	heap := func() uint64 {
		var st runtime.MemStats
		runtime.ReadMemStats(&st)
		return st.HeapAlloc
	}
	runtime.GC()
	start := heap()

	const packs, size = 32, 64 << 20
	cl := NewRemoteClient(cfg)
	done := make(chan error, 2)
	for range 2 {
		go func() {
			for range packs / 2 {
				if _, err := cl.DataPut(context.Background(), DataTarget{"win-pc", model.DataOnHost}, DataSession{Token: "t", Folder: "data"}, io.LimitReader(zeros{}, size)); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
	}
	most := uint64(0)
	for left := 2; left > 0; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			left--
		case <-time.After(20 * time.Millisecond):
			most = max(most, heap())
		}
	}
	if came.Load() != packs*size {
		t.Errorf("%d bytes came", came.Load())
	}
	if most > start+64<<20 {
		t.Errorf("the heap grew from %d to %d MB", start>>20, most>>20)
	}
	if after := files(); !slices.Equal(before, after) {
		t.Errorf("files in the state directory: %v, before %v", after, before)
	}
	if status, _ := refusedAs(second(cl.DataPut(context.Background(), DataTarget{"win-pc", model.DataOnHost}, DataSession{}, io.LimitReader(zeros{}, maxDataPack+1)))); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a pack beyond the limit: %d", status)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// A worker whose disk hangs stops reading: that holds up packs, and nothing
// else on its link.
func TestStalledDataLeavesLinkUsable(t *testing.T) {
	c, cfg := remoteFleet(t)
	calls := testWorkerCalls("win-pc")
	hang, reading := make(chan bool), make(chan bool, 10)
	calls["data-put"] = func(context.Context, []string, io.Reader, io.Writer) (any, error) {
		reading <- true
		<-hang
		return dataset.PutResult{}, nil
	}
	linkWorkerCalls(t, c, "win-pc", false, calls)
	cl := NewRemoteClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	at, packs := DataTarget{"win-pc", model.DataOnHost}, link.MaxStalled+2
	done := make(chan error, packs)
	for range packs {
		go func() {
			_, err := cl.DataPut(ctx, at, DataSession{}, io.LimitReader(zeros{}, 8<<20))
			done <- err
		}()
	}
	for range link.MaxStalled {
		<-reading
	}
	time.Sleep(200 * time.Millisecond) // the rest would be there by now
	if len(reading) > 0 {
		t.Error("the worker got more packs than may stall")
	}
	for range 3 {
		if err := c.probeRemoteSince(model.Machine{Name: "win-pc"}, false, time.Now()); err != nil {
			t.Fatalf("a probe beside them: %v", err)
		}
	}
	close(hang)
	for range packs {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

// A submitter that fell asleep in the middle of a pack gives up its place.
func TestASubmitterThatStopsSendingGivesUpItsPlace(t *testing.T) {
	old := dataStall
	dataStall = 300 * time.Millisecond
	t.Cleanup(func() { dataStall = old })
	c, cfg := remoteFleet(t)
	calls := testWorkerCalls("win-pc")
	calls["data-put"] = func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
		_, err := io.Copy(io.Discard, in)
		return dataset.PutResult{}, err
	}
	linkWorkerCalls(t, c, "win-pc", false, calls)
	at := DataTarget{"win-pc", model.DataOnHost}
	for range link.MaxStalled {
		pr, pw := io.Pipe()
		defer pw.Close()
		go func() { _, _ = pw.Write(make([]byte, 1<<20)) }()
		go func() {
			_, _ = NewRemoteClient(cfg).DataPut(context.Background(), at, DataSession{Token: "gone", Folder: "data"}, pr)
		}()
	}
	waitFor(t, "the packs to be on their way", 10*time.Second, func() bool { return len(c.data.slots) == link.MaxStalled })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := NewRemoteClient(cfg).DataPut(ctx, at, DataSession{}, strings.NewReader("x")); err != nil {
		t.Fatalf("the next pack: %v", err)
	}
	// A call that lasts isn't cut off for it once its body is there.
	calls["data-verify"] = func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
		_, _ = io.Copy(io.Discard, in)
		time.Sleep(3 * dataStall)
		return dataset.VerifyResult{Files: 1}, nil
	}
	if found, err := NewRemoteClient(cfg).DataVerify(ctx, at, testData{"a": "x"}.manifest(t)); err != nil || found.Files != 1 {
		t.Fatalf("a long verify: %+v %v", found, err)
	}
	if ups := c.Uploads(); len(ups) != 1 || ups[0].Bytes != 0 {
		t.Errorf("what half packs brought counts as there: %+v", ups)
	}
}

func TestDataRightsOfUntrustedMachine(t *testing.T) {
	setHome(t, t.TempDir())
	c, cfg := remoteFleet(t)
	linkWorker(t, c, "win-pc", false)
	// The client's own machine, whose worker has the same token.
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	hello := link.Hello{Machine: "gpubox", Version: model.BuildVersion, OS: workerOS(), Arch: runtime.GOARCH}
	go func() {
		_ = link.Serve(ctx, cfg, hello, link.Handler(testWorkerCalls("gpubox")), func(string, ...any) {})
	}()
	waitFor(t, "gpubox", 10*time.Second, func() bool {
		m, ok, _ := c.store.GetMachine("gpubox")
		return ok && m.Online && c.hub.Connected("gpubox")
	})
	if err := c.SetSubmit("gpubox", false, "a test"); err != nil {
		t.Fatal(err)
	}
	cl, m := NewRemoteClient(cfg), testData{"a": "x"}.manifest(t)
	other := DataTarget{"win-pc", model.DataOnHost}
	calls := map[string]func(DataTarget) error{
		"missing": func(at DataTarget) error { return second(cl.DataMissing(ctx, at, m, DataSession{}, 0)) },
		"put": func(at DataTarget) error {
			return second(cl.DataPut(ctx, at, DataSession{}, bytes.NewReader(testData{"a": "x"}.pack(t, []dataset.Wanted{{SHA256: shaOf("x")}}))))
		},
		"commit": func(at DataTarget) error { _, _, err := cl.DataCommit(ctx, at, m, DataSession{}); return err },
		"verify": func(at DataTarget) error { return second(cl.DataVerify(ctx, at, m)) },
	}
	for _, name := range []string{"missing", "put", "commit", "verify"} {
		if status, msg := refusedAs(calls[name](other)); status != http.StatusForbidden || !strings.Contains(msg, "isn't trusted") {
			t.Errorf("%s on another machine: %d %s", name, status, msg)
		}
		if err := calls[name](DataTarget{"gpubox", model.DataOnHost}); err != nil {
			t.Errorf("%s on itself: %v", name, err)
		}
	}
	if status, _ := refusedAs(calls["missing"](DataTarget{"gpubox", "elsewhere"})); status != http.StatusBadRequest {
		t.Errorf("a side no machine has: %d", status)
	}

	// The token of a job's own VM reaches none of it.
	tok, err := c.tokens.mintToken(joinToken{For: "win-vm", Job: "j1", Host: "win-pc"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.tokens.auth(tok, link.Hello{Machine: "win-vm"}); err != nil {
		t.Fatal(err)
	}
	cfg.Token = tok
	if _, err := NewRemoteClient(cfg).DataMissing(ctx, other, m, DataSession{}, 0); err == nil || !strings.Contains(err.Error(), "one job's VM") {
		t.Errorf("a job's VM: %v", err)
	}
}

func TestDataToAMachineThatIsAway(t *testing.T) {
	c, cfg := remoteFleet(t)
	if err := c.store.UpsertMachine(model.Machine{Name: "win-pc"}); err != nil {
		t.Fatal(err)
	}
	cl, m := NewRemoteClient(cfg), testData{"a": "x"}.manifest(t)
	if status, msg := refusedAs(second(cl.DataMissing(context.Background(), DataTarget{"win-pc", model.DataOnHost}, m, DataSession{}, 0))); status != http.StatusServiceUnavailable || msg != "win-pc isn't connected" {
		t.Errorf("not connected: %d %s", status, msg)
	}
	if status, _ := refusedAs(second(cl.DataMissing(context.Background(), DataTarget{"nobody", model.DataOnHost}, m, DataSession{}, 0))); status != http.StatusNotFound {
		t.Errorf("no such machine: %d", status)
	}
	// Half a list of missing files never reads as a whole one.
	calls := testWorkerCalls("win-pc")
	calls["data-missing"] = func(_ context.Context, _ []string, in io.Reader, out io.Writer) (any, error) {
		_, _ = io.Copy(io.Discard, in)
		fmt.Fprintf(out, "%s 0\n", shaOf("x"))
		return nil, errors.New("the rest is unknown")
	}
	delete(calls, "data-verify")
	linkWorkerCalls(t, c, "win-pc", false, calls)
	if want, err := cl.DataMissing(context.Background(), DataTarget{"win-pc", model.DataOnHost}, m, DataSession{}, 0); err == nil {
		t.Errorf("half a list: %+v", want)
	}
	if status, msg := refusedAs(second(cl.DataVerify(context.Background(), DataTarget{"win-pc", model.DataOnHost}, m))); status != http.StatusConflict || msg != "win-pc "+sched.TooOldForData {
		t.Errorf("a worker from before: %d %s", status, msg)
	}
}

func TestProbeKeepsAFreshCommit(t *testing.T) {
	c, _, _ := powerCoord(t)
	m := model.Machine{Name: "win-pc", Online: true}
	if err := c.store.UpsertMachine(m); err != nil {
		t.Fatal(err)
	}
	fresh, older := model.DataHolding{ID: "new", Side: model.DataOnHost}, model.DataHolding{ID: "old", Side: model.DataOnHost}
	asked, answer := make(chan bool), make(chan []model.DataHolding)
	c.probeFn = func(_ context.Context, m model.Machine) (model.Machine, error) {
		asked <- true
		m.Data = <-answer
		return m, nil
	}
	has := func() (ids []string) {
		m, _, _ := c.store.GetMachine("win-pc")
		for _, h := range m.Data {
			ids = append(ids, h.ID)
		}
		return ids
	}
	done := make(chan error)
	probe := func() { done <- c.probeRemoteSince(m, false, time.Now()) }
	go probe()
	<-asked // before the set was whole
	if err := c.dataCommitted("win-pc", fresh); err != nil {
		t.Fatal(err)
	}
	if got := has(); !slices.Equal(got, []string{"new"}) {
		t.Fatalf("right after the commit: %v", got)
	}
	answer <- []model.DataHolding{older}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := has(); !slices.Equal(got, []string{"old", "new"}) {
		t.Errorf("a probe from before it: %v", got)
	}
	// One asked after it knows better.
	go probe()
	<-asked
	answer <- []model.DataHolding{older}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := has(); !slices.Equal(got, []string{"old"}) {
		t.Errorf("a probe from after it: %v", got)
	}
	if err := c.dataCommitted("gone", fresh); err == nil {
		t.Error("a machine that left is back")
	}
}

func TestMachineReceivingDataStaysAwake(t *testing.T) {
	c, slept, _ := powerCoord(t)
	m := model.Machine{Name: "win-pc", Online: true, AutoSleep: true, Power: ready()}
	if err := c.store.UpsertMachine(m); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tick := func(at time.Time) string {
		c.mu.Lock()
		c.powerTickLocked([]model.Machine{m}, nil, nil, nil, at)
		c.mu.Unlock()
		select {
		case n := <-slept:
			return n
		case <-time.After(100 * time.Millisecond):
			return ""
		}
	}
	tick(now)
	leave, err := c.data.enter(context.Background(), "win-pc", true)
	if err != nil {
		t.Fatal(err)
	}
	if n := tick(now.Add(AutoSleepAfter + time.Hour)); n != "" {
		t.Fatal("slept in the middle of a transfer")
	}
	if err := c.beginSleep("win-pc", false); err == nil {
		t.Fatal("put to sleep in the middle of a transfer")
	}
	leave()
	c.lastBusy["win-pc"] = now
	c.data.last["win-pc"] = now.Add(AutoSleepAfter)
	if n := tick(now.Add(AutoSleepAfter + dataAwakeFor - time.Second)); n != "" {
		t.Fatal("slept between two packs")
	}
	if n := tick(now.Add(2*AutoSleepAfter + dataAwakeFor)); n != "win-pc" {
		t.Fatal("never sleeps again")
	}
}

// A machine that is to get data stays awake for it from the moment the
// submitter was told so, before the first byte. One that has it all needn't.
func TestMachineThatIsToGetDataStaysAwake(t *testing.T) {
	c, slept, _ := powerCoord(t)
	id := strings.Repeat("a", 64)
	j := model.Job{Command: "x", Container: &model.Container{Image: "x"}, Data: []model.DataSet{{Path: "data", ID: id}}}
	for _, held := range []bool{true, false} {
		m := dataMachine("server", func(m *model.Machine) { m.AutoSleep, m.Power = true, ready() })
		if held {
			m.Data = []model.DataHolding{{ID: id, Side: model.DataOnHost}}
		}
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
		if plan, err := c.PlanData(j); err != nil || plan.Machine != "server" || plan.Held != held {
			t.Fatalf("%+v %v", plan, err)
		}
		if got := c.data.receiving("server", time.Now()); got == held {
			t.Errorf("held %v: data is on its way: %v", held, got)
		}
		if held {
			continue
		}
		c.mu.Lock()
		c.lastBusy = map[string]time.Time{"server": time.Now().Add(-AutoSleepAfter - time.Hour)}
		c.powerTickLocked([]model.Machine{m}, nil, nil, nil, time.Now())
		c.mu.Unlock()
		select {
		case <-slept:
			t.Error("it slept before the data came")
		case <-time.After(100 * time.Millisecond):
		}
		if err := c.beginSleep("server", false); err == nil {
			t.Error("put to sleep before the data came")
		}
	}
}

func TestUploadRowSaysSubmitterWentQuiet(t *testing.T) {
	c, cfg := remoteFleet(t)
	calls := testWorkerCalls("win-pc")
	calls["data-put"] = func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
		n, err := io.Copy(io.Discard, in)
		return dataset.PutResult{Bytes: n}, err
	}
	linkWorkerCalls(t, c, "win-pc", false, calls)
	cl, at := NewRemoteClient(cfg), DataTarget{"win-pc", model.DataOnHost}
	ctx := ForJob(context.Background(), &model.Job{Kind: "train", Project: "webapp", Priority: model.PriorityShip})
	s := DataSession{Token: "t", Folder: "data/images", Total: 10 << 20}
	// Asking what is missing shows nothing: most folders are there already.
	if _, err := cl.DataMissing(ctx, at, testData{"a": "x"}.manifest(t), s, 0); err != nil {
		t.Fatal(err)
	}
	if ups := c.Uploads(); len(ups) != 0 {
		t.Fatalf("before the first pack: %+v", ups)
	}
	for range 2 {
		if _, err := cl.DataPut(ctx, at, s, io.LimitReader(zeros{}, 2<<20)); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	row := func(after time.Duration) model.Upload {
		t.Helper()
		ups := c.uploadsAt(now.Add(after))
		if len(ups) != 1 {
			t.Fatalf("after %s: %+v", after, ups)
		}
		return ups[0]
	}
	u := row(50 * time.Second)
	if u.Name != "train" || u.Project != "webapp" || u.Priority != model.PriorityShip || u.Bytes != 4<<20 || u.WaitShort != "data 40%" ||
		u.WaitReason != "sending data/images from gpubox to win-pc (4 MB of 10 MB): it can start once they are there" {
		t.Errorf("on its way: %+v", u)
	}
	if u = row(3*time.Minute + 5*time.Second); u.WaitShort != "data 40%" ||
		u.WaitReason != "gpubox went quiet 3 min ago while sending data/images to win-pc: it goes on from 4 MB when gpubox is back" {
		t.Errorf("quiet: %+v", u)
	}
	// It is back: a new coordinator, too, knows how far it was.
	s.Sent = 6 << 20
	if _, err := cl.DataPut(ctx, at, s, io.LimitReader(zeros{}, 1<<20)); err != nil {
		t.Fatal(err)
	}
	if u = row(0); u.Bytes != 7<<20 || u.QuietSec != 0 {
		t.Errorf("back: %+v", u)
	}
	if ups := c.uploadsAt(time.Now().Add(dataForgetAfter)); len(ups) != 0 {
		t.Errorf("quiet for good: %+v", ups)
	}
	if got := (model.Upload{Folder: "data", To: "win-pc", Bytes: 3 << 29, QuietSec: 60}); model.UploadReason(got) != "the submitter went quiet 1 min ago while sending data to win-pc: it goes on from 1.5 GB when it is back" || got.Progress() != "data 1.5 GB" {
		t.Errorf("from the coordinator's machine: %s, %s", got.Progress(), model.UploadReason(got))
	}
}

// The machines keep what jobs wait for, and hear so with each sweep.
func TestMachinesKeepTheDataJobsWaitFor(t *testing.T) {
	c, _ := remoteFleet(t)
	calls := testWorkerCalls("win-pc")
	heard := make(chan worker.ReapRequest, 1)
	calls["reap"] = func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
		var req worker.ReapRequest
		err := json.NewDecoder(in).Decode(&req)
		heard <- req
		return worker.ReapResult{}, err
	}
	linkWorkerCalls(t, c, "win-pc", false, calls)
	m, _, _ := c.store.GetMachine("win-pc")
	m.OS = "windows"
	sweep := func() []string {
		pins, ok := c.dataPins([]model.Machine{m})
		if !ok {
			t.Fatal("no pins")
		}
		c.reapMachine(m, nil, pins[m.Name])
		return (<-heard).Data
	}
	if got := sweep(); got == nil || len(got) != 0 {
		t.Errorf("no job needs data: %#v (nil says this coordinator is too old to know)", got)
	}
	a, b, held, stopping := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("e", 64), strings.Repeat("f", 64)
	for _, j := range []model.Job{
		{ID: "wait1", State: model.StateQueued, Data: []model.DataSet{{Path: "data", ID: a}}},
		{ID: "wait2", State: model.StateQueued, Data: []model.DataSet{{Path: "data", ID: a}}, Container: &model.Container{}},
		{ID: "here1", State: model.StateRunning, Machine: "win-pc", Data: []model.DataSet{{Path: "data", ID: b}}},
		{ID: "there", State: model.StateRunning, Machine: "laptop", Data: []model.DataSet{{Path: "data", ID: strings.Repeat("c", 64)}}},
		{ID: "ended", State: model.StateDone, Machine: "win-pc", Data: []model.DataSet{{Path: "data", ID: strings.Repeat("d", 64)}}},
		// They may go on there: its link dropped, or it hasn't answered the stop.
		{ID: "held", State: model.StateRunning, Machine: "win-pc", Held: true, StopUnheard: true, Data: []model.DataSet{{Path: "data", ID: held}}},
		{ID: "stopping", State: model.StateQueued, Stopping: &model.Job{ID: "stopping", State: model.StateRunning, Machine: "win-pc"}, Data: []model.DataSet{{Path: "data", ID: stopping}}},
	} {
		if err := c.store.SaveJob(j); err != nil {
			t.Fatal(err)
		}
	}
	got := sweep()
	slices.Sort(got)
	if want := []string{"host/" + a, "host/" + b, "host/" + held, "host/" + stopping, "vm/" + a}; !slices.Equal(got, want) {
		t.Errorf("kept %v, want %v", got, want)
	}
}

// Every sweep tells a machine which data to keep: the one as it connects,
// and those after.
func TestEverySweepNamesTheDataJobsNeed(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir(), ReapInterval: time.Hour}) // on, with no sweep of its own during the test
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.probeFn = idleProbe
	id := strings.Repeat("a", 64)
	if err := c.store.SaveJob(model.Job{ID: "waits", Command: "x", State: model.StateQueued, CreatedAt: time.Now(), Data: []model.DataSet{{Path: "data", ID: id}}}); err != nil {
		t.Fatal(err)
	}
	heard := make(chan worker.ReapRequest, 4)
	calls := testWorkerCalls("server")
	calls["reap"] = func(_ context.Context, _ []string, in io.Reader, _ io.Writer) (any, error) {
		var req worker.ReapRequest
		err := json.NewDecoder(in).Decode(&req)
		heard <- req
		return worker.ReapResult{}, err
	}
	keeps := func(when string) {
		t.Helper()
		select {
		case req := <-heard:
			if want := []string{"host/" + id}; !slices.Equal(req.Data, want) {
				t.Errorf("%s: it keeps %v, want %v", when, req.Data, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: no sweep", when)
		}
	}
	linkWorkerCalls(t, c, "server", false, calls)
	keeps("as it connects")
	c.reapAllMachines()
	keeps("later")
}

func TestDataFoldersOfAJobAreChecked(t *testing.T) {
	id := strings.Repeat("a", 64)
	for name, c := range map[string]struct {
		j  model.Job
		ok bool
	}{
		"two folders":         {model.Job{Data: []model.DataSet{{Path: "data/a", ID: id}, {Path: "data/ab", ID: id}}}, true},
		"beside a repository": {model.Job{RepoPath: "app", With: []model.WithRepo{{Path: "data"}}, Data: []model.DataSet{{Path: "data", ID: id}}}, true},
		"no id":               {model.Job{Data: []model.DataSet{{Path: "data", ID: "../x"}}}, false},
		"out of the checkout": {model.Job{Data: []model.DataSet{{Path: "../data", ID: id}}}, false},
		"absolute":            {model.Job{Data: []model.DataSet{{Path: "/data", ID: id}}}, false},
		"git's own":           {model.Job{Data: []model.DataSet{{Path: ".git/data", ID: id}}}, false},
		"a stream of a file":  {model.Job{Data: []model.DataSet{{Path: "data:x", ID: id}}}, false},
		"one in another":      {model.Job{Data: []model.DataSet{{Path: "data/a/b", ID: id}, {Path: "Data/a", ID: id}}}, false},
		"in a submodule":      {model.Job{With: []model.WithRepo{{Path: "vendor/lib", Submodule: true}}, Data: []model.DataSet{{Path: "vendor/lib/data", ID: id}}}, false},
		"a submodule in it":   {model.Job{RepoPath: "app", With: []model.WithRepo{{Path: "app/data/lib"}}, Data: []model.DataSet{{Path: "data", ID: id}}}, false},
		"too many":            {model.Job{Data: make([]model.DataSet, maxDataFolders+1)}, false},
		"a bad declaration":   {model.Job{DataDirs: []string{"../data"}}, false},
	} {
		if err := checkData(&c.j); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	here := model.Job{Here: true, DataDirs: []string{"data"}, Data: []model.DataSet{{Path: "data", ID: id}}}
	if err := checkData(&here); err != nil || here.Data != nil {
		t.Errorf("a --here job has its folders: %v %+v", err, here.Data)
	}
}

// dataMachine is a machine that takes container jobs and data folders.
func dataMachine(name string, change func(*model.Machine)) model.Machine {
	m := model.Machine{Name: name, OS: "linux", Arch: "amd64", Online: true, Cores: 16, MemTotalMB: 65536, MemAvailMB: 60000,
		Features: []string{"linux", "docker", "git", "on:" + name, model.DataFeature}, LastProbeAt: time.Now(),
		Docker: &model.DockerEngine{Platform: "linux/amd64", CPUs: 16, MemMB: 65536, Compose: true}}
	if change != nil {
		change(&m)
	}
	return m
}

func TestWhereDataGoes(t *testing.T) {
	id := strings.Repeat("a", 64)
	holds := func(side string) []model.DataHolding { return []model.DataHolding{{ID: id, Side: side}} }
	asleep := func(m *model.Machine) {
		m.Online, m.AutoSleep, m.AsleepSince, m.Power = false, true, time.Now().Add(-time.Hour), ready()
	}
	off := func(m *model.Machine) { m.Online = false }
	windows := func(m *model.Machine) {
		m.OS, m.Features = "windows", append(m.Features, "windows", "linux-vm", "mxc")
	}
	both := func(fs ...func(*model.Machine)) func(*model.Machine) {
		return func(m *model.Machine) {
			for _, f := range fs {
				f(m)
			}
		}
	}
	cuda := func(m *model.Machine) {
		m.Features = append(m.Features, "cuda")
		m.GPUs, m.Docker.GPU = []model.GPU{{Vendor: "nvidia", MemMB: 8192, Caps: []string{"cuda"}}}, true
	}
	standIn := func(change func(*model.Machine)) model.Machine {
		return dataMachine("laptop", func(m *model.Machine) {
			if m.Fallback = true; change != nil {
				change(m)
			}
		})
	}
	container := model.Job{Command: "python train.py", Project: "webapp", Submitter: "laptop", Container: &model.Container{Image: "x"}, Data: []model.DataSet{{Path: "data/images", ID: id}}}
	gpu := container
	gpu.Needs.Features = []string{"cuda"}
	unknown := container
	unknown.Data, unknown.DataDirs = nil, []string{"data/images"}
	native := container
	native.Container, native.Needs.Features = nil, []string{"windows"}
	inVM := native
	inVM.Needs.Features = []string{"windows", "windows-vm"}
	laptop := dataMachine("laptop", nil)

	for name, tc := range map[string]struct {
		j        model.Job
		machines []model.Machine
		want     DataPlan
		wakes    string
		err      string
	}{
		"the other machine first": {container, []model.Machine{laptop, dataMachine("server", nil)}, DataPlan{Machine: "server", Side: "host", SelfSide: "host"}, "", ""},
		"even when the submitter has it": {container, []model.Machine{dataMachine("laptop", func(m *model.Machine) { m.Data = holds("host") }), dataMachine("server", nil)},
			DataPlan{Machine: "server", Side: "host", SelfSide: "host"}, "", ""},
		"the submitter alone": {container, []model.Machine{laptop}, DataPlan{Machine: "laptop", Side: "host", SelfSide: "host"}, "", ""},
		"one that has it, though asleep": {container, []model.Machine{laptop, dataMachine("server", nil), dataMachine("win-pc", both(windows, asleep, func(m *model.Machine) { m.Data = holds("vm") }))},
			DataPlan{Machine: "win-pc", Side: "vm", Held: true, SelfSide: "host"}, "", ""},
		"on its other side it doesn't": {container, []model.Machine{dataMachine("win-pc", both(windows, func(m *model.Machine) { m.Data = holds("host") }))},
			DataPlan{Machine: "win-pc", Side: "vm"}, "", ""},
		"awake before asleep":       {container, []model.Machine{dataMachine("win-pc", both(windows, asleep)), dataMachine("server", nil)}, DataPlan{Machine: "server", Side: "host"}, "", ""},
		"asleep before the laptop":  {container, []model.Machine{laptop, dataMachine("server", asleep)}, DataPlan{Machine: "server", Side: "host", SelfSide: "host", Wait: "waking server", Waking: true}, "server", ""},
		"woken before it is hashed": {unknown, []model.Machine{laptop, dataMachine("server", asleep)}, DataPlan{Machine: "server", Side: "host", SelfSide: "host", Wait: "waking server", Waking: true}, "server", ""},
		"nothing known is not held": {unknown, []model.Machine{dataMachine("server", nil)}, DataPlan{Machine: "server", Side: "host"}, "", ""},
		"away without it":           {container, []model.Machine{dataMachine("server", off)}, DataPlan{Wait: "server is offline and doesn't have data/images"}, "", ""},
		"away with it":              {container, []model.Machine{dataMachine("server", both(off, func(m *model.Machine) { m.Data = holds("host") }))}, DataPlan{Machine: "server", Side: "host", Held: true}, "", ""},
		"never the laptop for a GPU": {gpu, []model.Machine{dataMachine("laptop", func(m *model.Machine) {
			m.Features = append(m.Features, "cuda")
			m.GPUs = []model.GPU{{Vendor: "nvidia", MemMB: 8192, Caps: []string{"cuda"}}}
		})}, DataPlan{Machine: "laptop", Side: "host"}, "", ""},
		"an old worker": {container, []model.Machine{dataMachine("server", func(m *model.Machine) { m.Features = []string{"linux", "docker", "git", "on:server"} })},
			DataPlan{Wait: "server " + sched.TooOldForData}, "", ""},
		"pinned":            {func() model.Job { j := container; j.PinMachine = "win-pc"; return j }(), []model.Machine{laptop, dataMachine("server", nil), dataMachine("win-pc", windows)}, DataPlan{Machine: "win-pc", Side: "vm"}, "", ""},
		"jobs off":          {container, []model.Machine{laptop, dataMachine("server", func(m *model.Machine) { m.PausedSince = time.Now() })}, DataPlan{Machine: "laptop", Side: "host", SelfSide: "host"}, "", ""},
		"on Windows itself": {native, []model.Machine{dataMachine("win-pc", windows)}, DataPlan{Machine: "win-pc", Side: "host", WindowsNames: true}, "", ""},
		"in a Windows VM":   {inVM, []model.Machine{dataMachine("server", func(m *model.Machine) { m.Features = append(m.Features, "windows", "windows-vm") })}, DataPlan{}, "", "data folders don't reach Windows VMs yet"},
		"what nothing runs": {func() model.Job { j := container; j.Needs.Features = []string{"rocm"}; return j }(), []model.Machine{dataMachine("server", nil)}, DataPlan{}, "", "no machine can run a job that needs rocm"},
		"a --here job":      {model.Job{Command: "x", Here: true}, []model.Machine{laptop}, DataPlan{}, "", "has its data folders already"},
		"a bad data folder": {func() model.Job { j := container; j.Data = []model.DataSet{{Path: "../x", ID: id}}; return j }(), []model.Machine{laptop}, DataPlan{}, "", "bad data folder"},
		"no one trusts it":  {container, []model.Machine{dataMachine("laptop", func(m *model.Machine) { m.SubmitOff = true }), dataMachine("server", nil)}, DataPlan{Machine: "laptop", Side: "host", SelfSide: "host"}, "", ""},
		"the lid is closed": {container, []model.Machine{dataMachine("server", both(asleep, func(m *model.Machine) { m.LidClosed = true }))}, DataPlan{Wait: "server is asleep (its lid is closed) and doesn't have data/images"}, "", ""},
		"a regular one before the fallback one that has it": {container, []model.Machine{standIn(both(func(m *model.Machine) { m.Data = holds("host") })), dataMachine("server", nil)},
			DataPlan{Machine: "server", Side: "host", SelfSide: "host"}, "", ""},
		"also one that has to wake": {container, []model.Machine{dataMachine("spare", func(m *model.Machine) { m.Fallback, m.Data = true, holds("host") }), dataMachine("server", asleep)},
			DataPlan{Machine: "server", Side: "host", Wait: "waking server", Waking: true}, "server", ""},
		"the fallback one when no other can": {container, []model.Machine{standIn(nil), dataMachine("server", off)}, DataPlan{Machine: "laptop", Side: "host", SelfSide: "host", Away: "server is offline and doesn't have data/images"}, "", ""},
		"nor is it the submitter's":          {container, []model.Machine{dataMachine("spare", func(m *model.Machine) { m.Fallback = true }), dataMachine("server", off)}, DataPlan{Machine: "spare", Side: "host", Away: "server is offline and doesn't have data/images"}, "", ""},
		"never the fallback one for a GPU":   {gpu, []model.Machine{standIn(cuda), dataMachine("server", both(off, cuda))}, DataPlan{Wait: "server is offline and doesn't have data/images"}, "", ""},
		"sandboxed is no VM":                 {native, []model.Machine{dataMachine("win-pc", both(windows, func(m *model.Machine) { m.Data = holds("host") }))}, DataPlan{Machine: "win-pc", Side: "host", Held: true, WindowsNames: true}, "", ""},
	} {
		c, _, woke := powerCoord(t)
		for _, m := range tc.machines {
			if err := c.store.UpsertMachine(m); err != nil {
				t.Fatal(err)
			}
		}
		plan, err := c.PlanData(tc.j)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: %+v %v, want %q", name, plan, err, tc.err)
			}
			continue
		}
		tc.want.Self = "laptop"
		if err != nil || plan != tc.want {
			t.Errorf("%s: %+v %v, want %+v", name, plan, err, tc.want)
		}
		if tc.wakes != "" && got(woke) != tc.wakes {
			t.Errorf("%s: %s wasn't woken", name, tc.wakes)
		}
		if tc.wakes == "" && len(woke) > 0 {
			t.Errorf("%s: %s was woken", name, <-woke)
		}
		if again, _ := c.PlanData(tc.j); tc.wakes != "" && (again != plan || len(woke) > 0) {
			t.Errorf("%s: asked again it sends another packet or says %+v", name, again)
		}
	}
}

// A job that learned to be bigger than the regular machine runs there with
// less, so its data goes there too, not to a bigger fallback machine.
func TestDataForABigJobSkipsTheFallbackMachine(t *testing.T) {
	machines := []model.Machine{
		dataMachine("laptop", func(m *model.Machine) { m.Fallback = true }),
		dataMachine("server", func(m *model.Machine) { m.MemTotalMB, m.MemAvailMB, m.Docker.MemMB = 16384, 16000, 16384 }),
	}
	places, _, _ := dataPlaces(machines, model.Job{Container: &model.Container{Image: "x"}}, model.Needs{Cores: 2, MemMB: 30000}, time.Now())
	if best := bestDataPlace(places, 1, ""); best == nil || best.m.Name != "server" {
		t.Errorf("it goes to %+v", best)
	}
}

func TestPlanDataOverHTTPS(t *testing.T) {
	c, cfg := remoteFleet(t)
	if err := c.store.UpsertMachine(dataMachine("server", nil)); err != nil {
		t.Fatal(err)
	}
	plan, err := NewRemoteClient(cfg).PlanData(context.Background(), model.Job{Command: "x", Container: &model.Container{Image: "x"}, DataDirs: []string{"data"}})
	if err != nil || plan.Machine != "server" {
		t.Errorf("%+v %v", plan, err)
	}
	if _, err := readWanted(iotest.ErrReader(io.ErrUnexpectedEOF), dataset.Manifest{}); err == nil {
		t.Error("a list that broke off is whole")
	}
}

func TestDedupeKeyKnowsData(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	with := func(data ...model.DataSet) string {
		return dedupeKey(model.Job{Command: "x", GitCommit: "c", Data: data})
	}
	images := model.DataSet{Path: "data/images", ID: a, Files: 3}
	key := with(images)
	for name, other := range map[string]string{
		"no data":        with(),
		"other files":    with(model.DataSet{Path: "data/images", ID: b, Files: 3}),
		"another folder": with(model.DataSet{Path: "data/labels", ID: a, Files: 3}),
		"one more":       with(images, model.DataSet{Path: "data/labels", ID: b}),
	} {
		if other == key {
			t.Errorf("%s: the same run", name)
		}
	}
	// Who sent how much of it says nothing about the run.
	sent := images
	sent.SentFiles, sent.SentBytes, sent.Seconds = 3, 100, 2
	labels := model.DataSet{Path: "data/labels", ID: b}
	if with(sent) != key || with(images, labels) != with(labels, images) {
		t.Error("the same data makes another run")
	}
}

// The scheduler itself ends a job whose data stays gone, and until then lets
// it wait.
func TestSchedulerEndsAJobWithoutItsData(t *testing.T) {
	c, _, _ := powerCoord(t)
	if err := c.store.UpsertMachine(dataMachine("server", nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.store.SaveJob(model.Job{ID: "j1", Command: "x", State: model.StateQueued, Detached: true, RepoID: "r", SnapshotRef: "s", CreatedAt: time.Now(),
		Container: &model.Container{Image: "x"}, Data: []model.DataSet{{Path: "data", ID: strings.Repeat("a", 64)}}, LogPath: filepath.Join(t.TempDir(), "log")}); err != nil {
		t.Fatal(err)
	}
	c.scheduleTick()
	if j, _, _ := c.store.GetJob("j1"); j.State != model.StateQueued {
		t.Fatalf("at once it is %s: %s", j.State, j.Reason)
	}
	c.mu.Lock()
	since, ok := c.noDataSince["j1"]
	if ok {
		c.noDataSince["j1"] = since.Add(-noDataFor)
	}
	c.mu.Unlock()
	if !ok {
		t.Fatal("the scheduler never looked for its data")
	}
	c.scheduleTick()
	if j, _, _ := c.store.GetJob("j1"); j.State != model.StateFailed || !strings.HasPrefix(j.Reason, "no machine has data any more") {
		t.Errorf("it is %s: %s", j.State, j.Reason)
	}
}

// A job whose data is gone from the fleet ends and says so, but only when it
// stays gone; a machine that is only away still has it.
func TestQueuedJobFailsWhenNoMachineHasItsData(t *testing.T) {
	c, _, _ := powerCoord(t)
	id := strings.Repeat("a", 64)
	j := model.Job{ID: "j1", Command: "x", State: model.StateQueued, Detached: true, RepoID: "r", SnapshotRef: "s", CreatedAt: time.Now(),
		Container: &model.Container{Image: "x"}, Data: []model.DataSet{{Path: "data/images", ID: id}}, LogPath: filepath.Join(t.TempDir(), "log")}
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	without := []model.Machine{dataMachine("server", nil), dataMachine("laptop", nil)}
	with := []model.Machine{without[1], dataMachine("server", func(m *model.Machine) {
		m.Online, m.Data = false, []model.DataHolding{{ID: id, Side: model.DataOnHost}}
	})}
	t0 := time.Now()
	waits := func(ms []model.Machine, at time.Duration) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.failWithoutDataLocked(ms, []model.Job{j}, t0.Add(at))) == 1
	}
	if !waits(without, 0) || !waits(without, noDataFor-time.Second) {
		t.Fatal("gone too soon")
	}
	if !waits(with, noDataFor) || !waits(without, noDataFor+time.Second) || !waits(without, 2*noDataFor) {
		t.Fatal("a machine had it in between")
	}
	c.noDataSince = nil // a coordinator that just started
	if !waits(without, 3*noDataFor) {
		t.Fatal("a new coordinator ended it at once")
	}
	if waits(without, 4*noDataFor) {
		t.Fatal("it waits forever")
	}
	const why = "no machine has data/images any more: run it again, and Takt sends it again"
	got, _, _ := c.store.GetJob("j1")
	if got.State != model.StateFailed || got.Reason != why {
		t.Errorf("ended as %s: %s", got.State, got.Reason)
	}

	words := func(ms []model.Machine) waitWords {
		var st []model.MachineStatus
		for _, m := range ms {
			st = append(st, model.MachineStatus{Machine: m})
		}
		return waitWordsFor(j, st, map[string]sched.Usage{}, "", nil, false, t0)
	}
	if w := words(without); w.why != "no machine has data/images any more; Takt ends the job if that stays so for 5 minutes" || !w.person {
		t.Errorf("gone: %+v", w)
	}
	if w := words(with); w.why != "only server has its data; server: offline" || w.short != "Waits for server, which has its data" {
		t.Errorf("away: %+v", w)
	}
	with[1].Online, with[1].MemAvailMB = true, 100
	if w := words(with); !strings.HasPrefix(w.why, "waits for server: ") || strings.Contains(w.why, "laptop") {
		t.Errorf("full: %+v", w)
	}
}

// Data that only a machine has that can never run the job is as good as gone:
// the job ends after the same five minutes, and until then says which machine
// has it, why that doesn't help and what does. One that could run it once it
// is awake, or once someone does something there, is waited for.
func TestDataOnAMachineThatCantRunTheJobIsLost(t *testing.T) {
	id := strings.Repeat("a", 64)
	has := func(m *model.Machine) { m.Data = []model.DataHolding{{ID: id, Side: model.DataOnHost}} }
	cuda := func(mb int) func(*model.Machine) {
		return func(m *model.Machine) {
			m.Features = append(m.Features, "cuda")
			m.GPUs = []model.GPU{{Vendor: "nvidia", MemMB: mb, Caps: []string{"cuda"}}}
			m.Docker.GPU = true
		}
	}
	machine := func(name string, fs ...func(*model.Machine)) model.Machine {
		return dataMachine(name, func(m *model.Machine) {
			for _, f := range fs {
				f(m)
			}
		})
	}
	job := model.Job{Command: "x", Project: "webapp", Detached: true, RepoID: "r", SnapshotRef: "s", Container: &model.Container{Image: "x"}, Data: []model.DataSet{{Path: "data/images", ID: id}}}
	with := func(change func(*model.Job)) model.Job { j := job; change(&j); return j }
	gpu := with(func(j *model.Job) { j.Needs.Features = []string{"cuda"} })
	bigGPU := with(func(j *model.Job) { j.Needs.Features, j.Needs.GPUMemMB = []string{"cuda"}, 16384 })
	pinned := with(func(j *model.Job) { j.PinMachine = "server" })

	for name, c := range map[string]struct {
		j        model.Job
		machines []model.Machine
		lost     string // why it ends, "" when it waits on
		says     string // what it says while it waits on
	}{
		"no GPU there": {gpu, []model.Machine{machine("server", cuda(24576)), machine("laptop", has)},
			"only laptop has data/images, and it can't run this job (missing feature cuda)", ""},
		"sent to another": {pinned, []model.Machine{machine("server"), machine("laptop", has)},
			"only laptop has data/images, and it can't run this job (it was sent to server)", ""},
		"a small GPU": {bigGPU, []model.Machine{machine("server", cuda(24576)), machine("laptop", has, cuda(8192))},
			"only laptop has data/images, and it can't run this job (has 8 GB GPU memory in all, needs 16 GB)", ""},
		"two of them": {gpu, []model.Machine{machine("server", cuda(24576)), machine("laptop", has), machine("old", has)},
			"only laptop and old have data/images, and they can't run this job (laptop: missing feature cuda · old: missing feature cuda)", ""},
		"a fallback machine": {gpu, []model.Machine{machine("server", cuda(24576)), machine("laptop", has, cuda(24576), func(m *model.Machine) { m.Fallback = true })},
			"only laptop has data/images, and it can't run this job (a fallback machine runs no GPU jobs)", ""},
		"its Docker is down": {job, []model.Machine{machine("server", func(m *model.Machine) { m.Online = false }), machine("gpubox", has, func(m *model.Machine) {
			with := *m
			m.Docker, m.Features = nil, []string{"linux", "git", "on:gpubox", model.DataFeature}
			m.KeepWithDocker(with, time.Now())
		}), machine("old", func(m *model.Machine) { m.Docker.Compose = false })}, "", "waits for Docker on gpubox"},
		"another's Docker is down": {job, []model.Machine{machine("server", has, func(m *model.Machine) { m.Online = false }), machine("gpubox", func(m *model.Machine) {
			with := *m
			m.Docker, m.Features = nil, []string{"linux", "git", "on:gpubox", model.DataFeature}
			m.KeepWithDocker(with, time.Now())
		})}, "", "only server has its data; server: offline"},
		"off": {gpu, []model.Machine{machine("laptop", has), machine("server", has, cuda(24576), func(m *model.Machine) { m.Online = false })},
			"", "only server has its data; server: offline"},
		"jobs off": {gpu, []model.Machine{machine("laptop", has), machine("server", has, cuda(24576), func(m *model.Machine) { m.PausedSince = time.Now() })},
			"", "waits for server to run jobs again"},
		"its Docker lost the GPU": {gpu, []model.Machine{machine("server", cuda(24576)), machine("gpubox", has, func(m *model.Machine) { m.GPUs = []model.GPU{{Vendor: "nvidia", MemMB: 24576}} })},
			"", "only gpubox has its data; gpubox: needs cuda: gpubox's Docker can't use its GPU yet"},
	} {
		c1, _, _ := powerCoord(t)
		for _, m := range c.machines {
			if err := c1.store.UpsertMachine(m); err != nil {
				t.Fatal(err)
			}
		}
		// As it is submitted: the pin is a feature from then on.
		j, err := c1.Submit(c.j)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		waits := func(at time.Duration) bool {
			c1.mu.Lock()
			defer c1.mu.Unlock()
			return len(c1.failWithoutDataLocked(c.machines, []model.Job{j}, time.Now().Add(at))) == 1
		}
		var st []model.MachineStatus
		for _, m := range c.machines {
			st = append(st, model.MachineStatus{Machine: m})
		}
		w := waitWordsFor(j, st, map[string]sched.Usage{}, "", nil, false, time.Now())
		if !waits(0) || !waits(noDataFor-time.Second) {
			t.Errorf("%s: gone too soon", name)
		}
		if waits(noDataFor+time.Second) != (c.lost == "") {
			t.Errorf("%s: waits on: %v", name, c.lost != "")
		}
		if c.lost == "" {
			if !strings.Contains(w.why, c.says) {
				t.Errorf("%s: says %q, want %q", name, w.why, c.says)
			}
			continue
		}
		const fix = ": run it again, and Takt sends data/images to a machine that can"
		if want := c.lost + fix + "; Takt ends the job if that stays so for 5 minutes"; w.why != want || !w.person {
			t.Errorf("%s: says\n%s, want\n%s", name, w.why, want)
		}
		if got, _, _ := c1.store.GetJob(j.ID); got.State != model.StateFailed || got.Reason != c.lost+fix {
			t.Errorf("%s: ended as %s: %s", name, got.State, got.Reason)
		}
	}
}

func TestSubmitKeepsAJobsData(t *testing.T) {
	c, _, _ := powerCoord(t)
	if err := c.store.UpsertMachine(dataMachine("server", nil)); err != nil {
		t.Fatal(err)
	}
	j := model.Job{Command: "x", Project: "webapp", Detached: true, Container: &model.Container{Image: "x"}, RepoID: strings.Repeat("a", 16), SnapshotRef: "refs/takt/snap-1",
		Data: []model.DataSet{{Path: "data", ID: strings.Repeat("a", 64)}}}
	got, err := c.Submit(j)
	if err != nil || len(got.Data) != 1 {
		t.Fatalf("%+v %v", got.Data, err)
	}
	j.Data[0].Path = "../data"
	if _, err := c.Submit(j); err == nil {
		t.Error("a folder outside the checkout was taken")
	}
	if got := sentLine(model.DataSet{Path: "data/images", Files: 6722, Bytes: 28 << 30, SentFiles: 3, SentBytes: 6<<20 + 104858}); got != "data/images: 6722 files (28.0 GB) checked, 3 sent (6.1 MB), 6719 already there" {
		t.Error(got)
	}
}

// A sleeping machine that has a waiting job's data is woken for it, and one
// that doesn't have it sleeps on.
func TestOnlyAMachineWithTheDataIsWokenForAJob(t *testing.T) {
	id := strings.Repeat("a", 64)
	j := model.Job{ID: "j1", Command: "x", State: model.StateQueued, RepoID: "r", SnapshotRef: "s", CreatedAt: time.Now(),
		Container: &model.Container{Image: "x"}, Data: []model.DataSet{{Path: "data", ID: id}}}
	asleep := func(name string, held ...model.DataHolding) model.Machine {
		return dataMachine(name, func(m *model.Machine) {
			m.Online, m.AutoSleep, m.AsleepSince, m.Power, m.Data = false, true, time.Now().Add(-time.Hour), ready(), held
		})
	}
	c, _, woke := powerCoord(t)
	now := time.Now()
	tick := func(ms ...model.Machine) string {
		c.mu.Lock()
		c.powerTickLocked(ms, nil, []model.Job{j}, nil, now)
		c.mu.Unlock()
		return got(woke)
	}
	if n := tick(asleep("empty")); n != "" {
		t.Errorf("%s was woken without the data", n)
	}
	if n := tick(asleep("empty"), asleep("server", model.DataHolding{ID: id, Side: model.DataOnHost})); n != "server" {
		t.Errorf("woken: %q", n)
	}
}
