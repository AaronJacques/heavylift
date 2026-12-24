package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/dataset"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// dataWorker is a worker with a home and a cache dir of its own, on a disk
// with free of size bytes free: its probe and reap leave this machine's own
// worker alone.
func dataWorker(t *testing.T, free, size uint64) (root string, disk *tidyDisk) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
		t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
		t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	}
	root = t.TempDir()
	t.Setenv("TAKT_CACHE_DIR", root)
	disk = fakeDisk(free, size, 0)
	old := dataDisk
	dataDisk = func() (uint64, uint64, bool) { return disk.free, disk.size, true }
	t.Cleanup(func() { dataDisk = old })
	return root, disk
}

func dataSet(t *testing.T, files map[string]string) dataset.Manifest {
	t.Helper()
	var list []dataset.File
	for p, content := range files {
		sum := sha256.Sum256([]byte(content))
		list = append(list, dataset.File{Path: p, Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:])})
	}
	m, err := dataset.NewManifest(list)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func dataPack(t *testing.T, contents ...string) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	w := dataset.NewPackWriter(&b)
	for _, c := range contents {
		sum := sha256.Sum256([]byte(c))
		if err := w.Add(hex.EncodeToString(sum[:]), int64(len(c)), 0, int64(len(c)), strings.NewReader(c)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &b
}

// call runs one of the worker's calls as the coordinator does.
func call[T any](t *testing.T, in io.Reader, args ...string) (T, string, error) {
	t.Helper()
	var result T
	var out bytes.Buffer
	got, err := Calls("win-pc")[args[0]](context.Background(), args[1:], in, &out)
	if err == nil && got != nil {
		raw, _ := json.Marshal(got)
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
	}
	return result, out.String(), err
}

// sendData puts files on the worker over its calls, and returns their set.
func sendData(t *testing.T, label string, files map[string]string) string {
	t.Helper()
	m := dataSet(t, files)
	var contents []string
	for _, c := range files {
		contents = append(contents, c)
	}
	if _, _, err := call[dataset.PutResult](t, dataPack(t, contents...), "data-put", "host"); err != nil {
		t.Fatal(err)
	}
	done, out, err := call[DataCommitted](t, bytes.NewReader(m.Encode()), "data-commit", "host", label)
	if err != nil || done.Holding == nil || out != "" {
		t.Fatalf("commit: %+v, %q, %v", done, out, err)
	}
	return m.ID()
}

// unused makes a set's last use age ago.
func unused(t *testing.T, root, id string, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	if err := os.Chtimes(filepath.Join(root, "data", "used", id), at, at); err != nil {
		t.Fatal(err)
	}
}

func heldData(root string) map[string]bool {
	out := map[string]bool{}
	for _, s := range dataStore(root).Sets() {
		out[s.ID] = true
	}
	return out
}

func TestDataCalls(t *testing.T) {
	root, _ := dataWorker(t, 50*gb, 100*gb)
	files := map[string]string{"a.jpg": "one", "b/c.jpg": "two", "empty.txt": ""}
	m := dataSet(t, files)
	manifest := func() io.Reader { return bytes.NewReader(m.Encode()) }
	shas := map[string]string{}
	for _, f := range m.Files {
		shas[f.Path] = f.SHA256
	}

	_, out, err := call[any](t, manifest(), "data-missing", "host", "data/images")
	if want := shas["a.jpg"] + " 0\n" + shas["b/c.jpg"] + " 0\n"; err != nil || out != want {
		t.Fatalf("missing %q: %v", out, err)
	}
	if put, _, err := call[dataset.PutResult](t, dataPack(t, "one"), "data-put", "host"); err != nil || put.Files != 1 || put.Bytes != 3 {
		t.Fatalf("put %+v: %v", put, err)
	}
	done, out, err := call[DataCommitted](t, manifest(), "data-commit", "host", "data/images")
	if err != nil || done.Holding != nil || done.Missing != 1 || out != shas["b/c.jpg"]+" 0\n" {
		t.Fatalf("commit with a gap: %+v, %q, %v", done, out, err)
	}
	if got := Probe("win-pc", false).Data; len(got) != 0 {
		t.Errorf("the probe tells of a set with a gap: %+v", got)
	}
	if _, _, err := call[dataset.PutResult](t, dataPack(t, "two"), "data-put", "host"); err != nil {
		t.Fatal(err)
	}
	done, _, err = call[DataCommitted](t, manifest(), "data-commit", "host", "data/images")
	if err != nil || done.Holding == nil {
		t.Fatalf("commit: %+v, %v", done, err)
	}
	h := *done.Holding
	if h.ID != m.ID() || h.Side != "host" || h.Label != "data/images" || h.Files != 3 || h.Bytes != 6 || time.Since(h.LastUsed) > time.Minute {
		t.Errorf("it holds %+v", h)
	}
	same := func(a, b model.DataHolding) bool {
		eq := a.LastUsed.Equal(b.LastUsed)
		a.LastUsed, b.LastUsed = time.Time{}, time.Time{}
		return eq && a == b
	}
	if got := Probe("win-pc", false).Data; len(got) != 1 || !same(got[0], h) {
		t.Errorf("the probe tells %+v, want %+v", got, h)
	}
	if res, _, err := call[dataset.VerifyResult](t, manifest(), "data-verify", "host"); err != nil || res != (dataset.VerifyResult{Files: 3, Bytes: 6}) {
		t.Errorf("verify %+v: %v", res, err)
	}
	blob := filepath.Join(root, "data", "blobs", shas["a.jpg"][:2], shas["a.jpg"])
	_ = os.Chmod(blob, 0o644)
	if err := os.WriteFile(blob, []byte("ONE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, _, err := call[dataset.VerifyResult](t, manifest(), "data-verify", "host"); err != nil || res.Damaged != 1 {
		t.Errorf("verify a changed file: %+v, %v", res, err)
	}
	if got := Probe("win-pc", false).Data; len(got) != 0 {
		t.Errorf("the probe tells of a damaged set: %+v", got)
	}

	for _, name := range []string{"data-missing", "data-put", "data-commit", "data-verify"} {
		for _, args := range [][]string{{}, {"guest"}, {"host", "../up"}, {"host", "a\nb"}, {"host", "a", "-1"}, {"host", "a", "1", "2"}} {
			if _, _, err := call[any](t, manifest(), append([]string{name}, args...)...); !errors.Is(err, errArgs) {
				t.Errorf("%s %q: %v", name, args, err)
			}
		}
		if _, _, err := call[any](t, manifest(), name, "vm"); err == nil || errors.Is(err, errArgs) {
			t.Errorf("%s for a VM: %v", name, err)
		}
	}
	if _, _, err := call[any](t, strings.NewReader("takt-data 1\n"+shas["a.jpg"]+" 3 ../a\n"), "data-commit", "host"); err == nil {
		t.Error("a set with a path out of its folder was entered")
	}
}

// failRead is a pack that must not be read.
type failRead struct{ t *testing.T }

func (r failRead) Read([]byte) (int, error) {
	r.t.Error("it read from a pack it has no room for")
	return 0, io.EOF
}

func TestDataRefusedWhenDiskIsShort(t *testing.T) {
	root, disk := dataWorker(t, 12*gb, 100*gb)
	big := dataset.File{Path: "a.bin", Size: int64(14 * gb), SHA256: strings.Repeat("a", 64)}
	m, err := dataset.NewManifest([]dataset.File{big})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(args ...string) error {
		_, _, err := call[any](t, bytes.NewReader(m.Encode()), append([]string{"data-missing", "host"}, args...)...)
		return err
	}
	name := tidyMachineName()
	err = ask("data/images")
	if want := name + " has 12 GB free; data/images needs 14 GB more and Takt leaves 5% free"; err == nil || err.Error() != want {
		t.Errorf("refused with %v, want %s", err, want)
	}
	disk.free = 20 * gb
	if err := ask("data/images"); err != nil {
		t.Errorf("with room for it: %v", err)
	}
	// A native job's own copy needs as much again.
	if err := ask("data/images", "15032385536"); err == nil || !strings.Contains(err.Error(), "needs 28 GB more") {
		t.Errorf("with no room for the job's copy: %v", err)
	}
	disk.free = 5 * gb
	if _, _, err := call[any](t, failRead{t}, "data-put", "host"); err == nil || !strings.Contains(err.Error(), "5.0 GB free") {
		t.Errorf("a pack without room: %v", err)
	}

	// Sets nobody uses make room, but only when that is enough, and never
	// one a job may need.
	disk.free = 50 * gb
	old := sendData(t, "data/old", map[string]string{"a": "one"})
	pinned := sendData(t, "data/pinned", map[string]string{"a": "two"})
	fresh := sendData(t, "data/fresh", map[string]string{"a": "three"})
	unused(t, root, old, 48*time.Hour)
	unused(t, root, pinned, 72*time.Hour) // the first to go, but for its job
	if _, _, err := call[any](t, strings.NewReader(`{"keep":[],"grace_sec":60,"owner":"o","data":["host/`+pinned+`"]}`), "reap"); err != nil {
		t.Fatal(err)
	}
	disk.free = 19*gb - 10 // ten bytes short, and the old set has three
	if err := ask("data/images"); err == nil {
		t.Error("ten bytes short, it was taken")
	}
	if !heldData(root)[old] {
		t.Error("a set went although that made too little room")
	}
	disk.free = 19*gb - 2
	if err := ask("data/images"); err != nil {
		t.Errorf("an unused set could make room: %v", err)
	}
	if held := heldData(root); held[old] || !held[pinned] || !held[fresh] {
		t.Errorf("held then: %v", held)
	}
}

// Who waits for another transfer names only the files it waits for. Nothing
// goes to make room for these: not what else its own folder needs, nor sets
// and leftovers of others.
func TestALookMakesNoRoom(t *testing.T) {
	root, disk := dataWorker(t, 50*gb, 100*gb)
	old := sendData(t, "data/images", map[string]string{"a": "one", "b": "two"})
	unused(t, root, old, 48*time.Hour)
	disk.free = 5*gb + 2 // the model has five bytes, the old set six
	m := dataSet(t, map[string]string{"model.bin": "model"})
	if _, out, err := call[any](t, bytes.NewReader(m.Encode()), "data-missing", "host", "data/images", DataLook); err != nil || out != m.Files[0].SHA256+" 0\n" {
		t.Errorf("%q %v", out, err)
	}
	if !heldData(root)[old] {
		t.Error("the set went for a look")
	}
	if _, _, err := call[any](t, bytes.NewReader(m.Encode()), "data-missing", "host", "data/images", "0"); err != nil || heldData(root)[old] {
		t.Errorf("for a file about to come it stayed: %v", err)
	}
}

func TestTidyKeepsDataInUse(t *testing.T) {
	root, disk := dataWorker(t, 50*gb, 100*gb)
	sets := map[string]string{}
	for _, name := range []string{"unused", "locked", "pinned", "fresh"} {
		sets[name] = sendData(t, "data/"+name, map[string]string{"a": name, "b": "shared"})
		if name != "fresh" {
			unused(t, root, sets[name], 40*24*time.Hour)
		}
	}
	held, err := dataStore(root).Use(sets["locked"])
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	unused(t, root, sets["locked"], 40*24*time.Hour) // a job of 40 days
	if _, _, err := call[any](t, strings.NewReader(`{"keep":[],"grace_sec":60,"owner":"o","data":["host/`+sets["pinned"]+`","vm/`+sets["unused"]+`"]}`), "reap"); err != nil {
		t.Fatal(err)
	}

	disk.free = 1 * gb // full
	e := &tidyEnv{now: time.Now(), root: root, jobs: t.TempDir(), cacheDisk: disk}
	var log bytes.Buffer
	rep := runTidy(context.Background(), e.steps(), &log)
	got := heldData(root)
	if got[sets["unused"]] {
		t.Error("an unused set stayed on a full disk")
	}
	for _, name := range []string{"locked", "pinned", "fresh"} {
		if !got[sets[name]] {
			t.Errorf("the %s set went", name)
		}
	}
	if rep.Freed[tidyData] != uint64(len("unused")) {
		t.Errorf("freed %v: what sets share must stay", rep.Freed)
	}
	if !strings.Contains(rep.message("win-pc"), "data folders") || strings.Contains(rep.message("win-pc"), "data/unused") {
		t.Errorf("the event says %q", rep.message("win-pc"))
	}
	if !strings.Contains(log.String(), "data/unused") {
		t.Errorf("the log says %q", log.String())
	}
	if slices.Contains(unknownDirs(root), "data") {
		t.Error("the store is called not Takt's")
	}
	// The job ended, and nothing waits for the pinned one any more.
	held.Release()
	if _, _, err := call[any](t, strings.NewReader(`{"keep":[],"grace_sec":60,"owner":"o","data":[]}`), "reap"); err != nil {
		t.Fatal(err)
	}
	runTidy(context.Background(), e.steps(), io.Discard)
	if got := heldData(root); len(got) != 1 || !got[sets["fresh"]] {
		t.Errorf("held then: %v", got)
	}
}

// An older coordinator names no sets: that is not the same as none.
func TestReapWithoutDataLeavesPins(t *testing.T) {
	root, _ := dataWorker(t, 50*gb, 100*gb)
	reap := func(body string) {
		t.Helper()
		if _, _, err := call[any](t, strings.NewReader(body), "reap"); err != nil {
			t.Fatal(err)
		}
	}
	id := strings.Repeat("a", 64)
	reap(`{"keep":[],"grace_sec":60,"owner":"o","data":["host/` + id + `"]}`)
	if _, err := os.Stat(filepath.Join(root, "data")); !os.IsNotExist(err) {
		t.Error("a worker without data got a folder for it")
	}
	sendData(t, "d", map[string]string{"a": "one"})
	reap(`{"keep":[],"grace_sec":60,"owner":"o","data":["host/` + id + `","host/../x","elsewhere"]}`)
	reap(`{"keep":[],"grace_sec":60,"owner":"o"}`)
	if pins, err := dataStore(root).Pins(); err != nil || len(pins) != 1 || !pins[id] {
		t.Errorf("pinned %v: %v", pins, err)
	}
}

func TestTidyDataBudgetOldestFirst(t *testing.T) {
	root, _ := dataWorker(t, 50*gb, 100*gb)
	disk := fakeDisk(9000, 10000, 0) // of which 2,000 are for data
	content := func(c string, n int) string { return strings.Repeat(c, n) }
	oldest := sendData(t, "oldest", map[string]string{"a": content("a", 700), "s": content("s", 200)})
	older := sendData(t, "older", map[string]string{"a": content("b", 900)})
	newer := sendData(t, "newer", map[string]string{"a": content("c", 900), "s": content("s", 200)})
	inUse := sendData(t, "in use", map[string]string{"a": content("d", 1500)}) // counts for nothing
	for id, age := range map[string]time.Duration{oldest: 72 * time.Hour, older: 48 * time.Hour, newer: 24 * time.Hour} {
		unused(t, root, id, age)
	}
	e := &tidyEnv{now: time.Now(), root: root, jobs: t.TempDir(), cacheDisk: disk}
	pass := func() map[string]bool {
		runTidy(context.Background(), e.steps(), io.Discard)
		return heldData(root)
	}
	// 1,100 + 900 is the budget: the 700 only the oldest has are over it.
	if got := pass(); got[oldest] || !got[older] || !got[newer] || !got[inUse] {
		t.Errorf("held %v", got)
	}
	if got := pass(); len(got) != 3 {
		t.Errorf("within the budget, a second pass left %v", got)
	}
	unused(t, root, older, 31*24*time.Hour)
	if got := pass(); got[older] || !got[newer] {
		t.Errorf("after 31 days unused: held %v", got)
	}
	if limit := dataBudget(1000 * gb); limit != 100*gb {
		t.Errorf("on a large disk the budget is %d GB", limit/gb)
	}
}

// seedOwnData is sendData for a folder of this machine's own.
func seedOwnData(t *testing.T, root, label string, files map[string]string) string {
	t.Helper()
	id := sendData(t, label, files)
	// As Seed leaves it (internal/dataset), on a disk that can't clone too.
	raw, err := os.ReadFile(filepath.Join(root, "data", "used", id))
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte("}"), []byte(`,"seeded":true}`), 1)
	if err := os.WriteFile(filepath.Join(root, "data", "used", id), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return id
}

// What a machine keeps of its own folders takes no room, so it drives out no
// other cache and frees nothing. It goes after a week, or on a full disk.
func TestSeededDataCountsNothing(t *testing.T) {
	root, _ := dataWorker(t, 50*gb, 100*gb)
	disk := fakeDisk(9000, 10000, 0) // of which 2,000 are for data
	content := func(c string, n int) string { return strings.Repeat(c, n) }
	sent := sendData(t, "sent", map[string]string{"a": content("a", 1500)})
	own := seedOwnData(t, root, "own", map[string]string{"b": content("b", 4000)})
	unused(t, root, sent, 72*time.Hour)
	unused(t, root, own, 48*time.Hour)
	e := &tidyEnv{now: time.Now(), root: root, jobs: t.TempDir(), cacheDisk: disk}
	if free, kept := e.dataStorage(t.Context()); free != 1500 || kept != 0 {
		t.Errorf("counts %d and %d", free, kept)
	}
	pass := func() map[string]bool {
		runTidy(context.Background(), e.steps(), io.Discard)
		return heldData(root)
	}
	if got := pass(); !got[sent] || !got[own] {
		t.Errorf("own data drove out other data: %v", got)
	}
	// Its use for a job doesn't make it count.
	if _, _, err := call[DataCommitted](t, bytes.NewReader(dataSet(t, map[string]string{"b": content("b", 4000)}).Encode()), "data-commit", "host", "own"); err != nil {
		t.Fatal(err)
	}
	if _, kept := e.dataStorage(t.Context()); kept != 0 || !dataHoldingsOf(own).Seeded {
		t.Errorf("used again it counts %d", kept)
	}
	unused(t, root, own, 8*24*time.Hour)
	unused(t, root, sent, 8*24*time.Hour)
	if got := pass(); !got[sent] || got[own] {
		t.Errorf("after a week unused: %v", got)
	}
}

func dataHoldingsOf(id string) (h model.DataHolding) {
	for _, h = range dataHoldings() {
		if h.ID == id {
			return h
		}
	}
	return model.DataHolding{}
}

// Room for a job's data isn't made by dropping what frees none.
func TestSeededDataMakesNoRoom(t *testing.T) {
	root, disk := dataWorker(t, 6*gb, 100*gb)
	own := seedOwnData(t, root, "own", map[string]string{"b": "2"})
	unused(t, root, own, 48*time.Hour)
	m := dataSet(t, map[string]string{"a": "1"})
	if _, err := makeDataRoom(dataStore(root), m, "data", 2*gb, 1<<62, time.Now()); err == nil || !heldData(root)[own] {
		t.Errorf("%v, held %v, %+v", err, heldData(root), disk)
	}
}

// A laptop with little free room takes no more on, not even names.
func TestSeedingHeedsTheDisk(t *testing.T) {
	root, _ := dataWorker(t, 4*gb, 100*gb)
	s := SeedData()
	if err := s.Take(t.Context(), dataSet(t, map[string]string{"a": "1"}), "data", nil); err == nil || !strings.Contains(err.Error(), "Takt leaves 5% free") {
		t.Errorf("got %v", err)
	}
	if s.IsTheWorkers() {
		t.Error("nobody asked the worker")
	}
	if _, _, err := call[DataCommitted](t, bytes.NewReader(dataSet(t, map[string]string{"a": "1"}).Encode()), "data-commit", "host", "data"); err != nil {
		t.Fatal(err)
	}
	if !s.IsTheWorkers() {
		t.Errorf("the worker of %s was asked", root)
	}
}

// Files of a transfer that never ended go in time, sooner on a full disk.
func TestTidyDataLeftovers(t *testing.T) {
	root, disk := dataWorker(t, 50*gb, 100*gb)
	if _, _, err := call[dataset.PutResult](t, dataPack(t, "orphan"), "data-put", "host"); err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(root, "data", "incoming", strings.Repeat("a", 64)+".part")
	if err := os.WriteFile(part, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	left := func(after time.Duration) (n int) {
		e := &tidyEnv{now: time.Now().Add(after), root: root, jobs: t.TempDir(), cacheDisk: disk}
		runTidy(context.Background(), e.steps(), io.Discard)
		left, err := dataStore(root).Leftovers(nil)
		if err != nil {
			t.Fatal(err)
		}
		return len(left)
	}
	if n := left(23 * time.Hour); n != 2 {
		t.Errorf("after 23 hours: %d left", n)
	}
	if n := left(25 * time.Hour); n != 1 {
		t.Errorf("after 25 hours: %d left, want the part", n)
	}
	disk.free = 1 * gb
	if n := left(30 * time.Minute); n != 1 {
		t.Errorf("a transfer may still go on, but on a full disk its part went")
	}
	if n := left(2 * time.Hour); n != 0 {
		t.Errorf("on a full disk, after 2 hours: %d left", n)
	}
}

// A worker whose disk hangs reads no pack any more. However many come, it
// must still hear of jobs over the same connection.
func TestStalledPacksLeaveTheLinkUsable(t *testing.T) {
	dataWorker(t, 50*gb, 100*gb)
	hang := make(chan bool)
	dataDisk = func() (uint64, uint64, bool) { <-hang; return 50 * gb, 100 * gb, true } // dataWorker puts it back
	cert, pin, err := link.LoadOrCreateCert(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	connected := make(chan bool, 1)
	hub := &link.Hub{
		Auth:      func(_ string, h link.Hello) (string, error) { return h.Machine, nil },
		OnConnect: func(string, link.Hello) { connected <- true },
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	mux := http.NewServeMux()
	mux.Handle(link.ConnectPath, hub)
	go (&http.Server{Handler: mux}).Serve(ln)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan bool)
	go func() {
		defer close(served)
		cfg := link.WorkerConfig{URL: "https://" + ln.Addr().String(), Token: "t", Pin: pin, Name: "win-pc"}
		_ = link.Serve(ctx, cfg, link.Hello{Machine: "win-pc"}, link.Handler(Calls("win-pc")), t.Logf)
	}()
	defer func() { cancel(); <-served }()
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("the worker never connected")
	}

	const packs = 8 // as many as a coordinator takes at once
	type answer struct {
		put dataset.PutResult
		err error
	}
	answers := make(chan answer, packs)
	pack := dataPack(t, strings.Repeat("x", 8<<20)).Bytes()
	for range packs {
		go func() {
			var a answer
			a.err = hub.Call(ctx, "win-pc", []string{"data-put", "host"}, bytes.NewReader(pack), nil, &a.put)
			answers <- a
		}()
	}
	for range packs - link.MaxStalled {
		select {
		case a := <-answers:
			if a.err != nil || !reflect.DeepEqual(a.put, dataset.PutResult{Full: true}) {
				t.Errorf("a pack too many: %+v, %v", a.put, a.err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a pack too many isn't turned away")
		}
	}
	time.Sleep(200 * time.Millisecond) // until no more of the others gets through
	files := map[string]string{}
	for i := range 40_000 {
		files[strconv.Itoa(i)] = strconv.Itoa(i)
	}
	m := dataSet(t, files).Encode() // over 2 MB: more than one buffer
	callCtx, done := context.WithTimeout(ctx, 20*time.Second)
	defer done()
	var got DataCommitted
	if err := hub.Call(callCtx, "win-pc", []string{"data-commit", "host"}, bytes.NewReader(m), nil, &got); err != nil || got.Missing != len(files) {
		t.Errorf("beside the stalled packs, a call says %+v: %v", got, err)
	}

	close(hang) // and once the disk answers, so do they
	for range link.MaxStalled {
		if a := <-answers; a.err != nil || a.put.Full {
			t.Errorf("a pack that had to wait: %+v, %v", a.put, a.err)
		}
	}
	var put dataset.PutResult
	if err := hub.Call(ctx, "win-pc", []string{"data-put", "host"}, bytes.NewReader(pack), nil, &put); err != nil || put.Full {
		t.Errorf("the next pack: %+v, %v", put, err)
	}
}

func TestStorageCountsData(t *testing.T) {
	root, disk := dataWorker(t, 50*gb, 100*gb)
	unusedSet := sendData(t, "old", map[string]string{"a": "123", "s": "shared"})
	sendData(t, "new", map[string]string{"a": "45", "s": "shared"})
	unused(t, root, unusedSet, 2*time.Hour)
	e := &tidyEnv{now: time.Now(), root: root, jobs: t.TempDir(), cacheDisk: disk}
	e.measure(t.Context())
	if disk.takt != 3 {
		t.Errorf("%d bytes count for Takt's share, want what it could remove", disk.takt)
	}
	if s := e.storage(t.Context()); s == nil || s.ReclaimableBytes != 3 || s.ProtectedBytes != 8 {
		t.Errorf("storage %+v", s)
	}
}

// While it can't be read what a set needs or what jobs wait for, a full
// disk is no reason to remove what takes hours to send again.
func TestTidyDataNothingWhileInDoubt(t *testing.T) {
	// tidy makes reading path fail, and tidies a full disk 40 days from now.
	tidy := func(t *testing.T, root string, disk *tidyDisk, path string) (stored int, log string) {
		t.Helper()
		_ = os.Remove(path)
		if err := os.Mkdir(path, 0o755); err != nil { // which reads as no file
			t.Fatal(err)
		}
		disk.free = 1 * gb
		e := &tidyEnv{now: time.Now().Add(40 * 24 * time.Hour), root: root, jobs: t.TempDir(), cacheDisk: disk}
		var out bytes.Buffer
		runTidy(context.Background(), e.steps(), &out)
		files, _ := filepath.Glob(filepath.Join(root, "data", "blobs", "*", "*"))
		return len(files), out.String()
	}
	t.Run("what a set needs", func(t *testing.T) {
		root, disk := dataWorker(t, 50*gb, 100*gb)
		sendData(t, "data/first", map[string]string{"a": "one"})
		waited := sendData(t, "data/second", map[string]string{"a": "two"})
		if _, _, err := call[dataset.PutResult](t, dataPack(t, "orphan"), "data-put", "host"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "data", "pins.json"),
			[]byte(`{"o":{"at":"`+time.Now().Add(40*24*time.Hour).Format(time.RFC3339)+`","sets":["`+waited+`"]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		n, log := tidy(t, root, disk, filepath.Join(root, "data", "sets", waited))
		if n != 3 || !strings.Contains(log, "can't tell what the data set "+waited[:12]+" needs") {
			t.Errorf("%d of 3 files are left, and the log says %q", n, log)
		}
	})
	t.Run("what jobs wait for", func(t *testing.T) {
		root, disk := dataWorker(t, 50*gb, 100*gb)
		unused(t, root, sendData(t, "data/first", map[string]string{"a": "one"}), 48*time.Hour)
		if n, log := tidy(t, root, disk, filepath.Join(root, "data", "pins.json")); n != 1 || len(heldData(root)) != 1 {
			t.Errorf("the set went: %s", log)
		}
		// Nor does it make room for another data folder.
		more := dataSet(t, map[string]string{"b": "two"})
		disk.free = 5*gb + 1
		if _, _, err := call[any](t, bytes.NewReader(more.Encode()), "data-missing", "host", "data/more"); err == nil || len(heldData(root)) != 1 {
			t.Errorf("another folder came in its place: %v", err)
		}
	})
}

// On a disk short of space, a slow transfer must still end: what came first
// stays until all of it is here.
func TestTidyKeepsWhatAnOngoingTransferSent(t *testing.T) {
	root, disk := dataWorker(t, 50*gb, 100*gb)
	if _, _, err := call[dataset.PutResult](t, dataPack(t, "one", "two"), "data-put", "host"); err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(root, "data", "incoming", strings.Repeat("a", 64)+".part")
	if err := os.WriteFile(part, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	disk.free = 1 * gb
	// left is how many of the three are left after a pass a while after they
	// came, with something of the transfer heard quiet before it.
	left := func(after, quiet time.Duration) int {
		t.Helper()
		e := &tidyEnv{now: time.Now().Add(after), root: root, jobs: t.TempDir(), cacheDisk: disk}
		heard := e.now.Add(-quiet)
		if err := os.Chtimes(filepath.Join(root, "data", "arrived"), heard, heard); err != nil {
			t.Fatal(err)
		}
		if items := e.dataItems(t.Context()); quiet < time.Hour && len(items) != 0 {
			t.Errorf("it counts these as space it can free: %+v", items)
		}
		runTidy(context.Background(), e.steps(), io.Discard)
		all, err := dataStore(root).Leftovers(nil)
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}
	if n := left(80*time.Minute, time.Minute); n != 3 {
		t.Errorf("80 minutes into a transfer, %d of 3 files are left", n)
	}
	// Or it went on after days, and counts on what it was told is here.
	if n := left(8*24*time.Hour, 59*time.Minute); n != 3 {
		t.Errorf("a transfer goes on after a week, and %d of 3 files are left", n)
	}
	if n := left(3*time.Hour, 61*time.Minute); n != 0 {
		t.Errorf("nothing came for an hour, and %d of 3 files are left on a full disk", n)
	}
}

// Lists of data sets that are damaged or can't be read must not keep a full
// disk full for good.
func TestTidyDataGetsPastDamagedLists(t *testing.T) {
	stored := func(root string) int {
		files, _ := filepath.Glob(filepath.Join(root, "data", "blobs", "*", "*"))
		return len(files)
	}
	tidy := func(root string, disk *tidyDisk) string {
		e := &tidyEnv{now: time.Now().Add(3 * time.Hour), root: root, jobs: t.TempDir(), cacheDisk: disk}
		var out bytes.Buffer
		runTidy(context.Background(), e.steps(), &out)
		return out.String()
	}
	begin := func(t *testing.T) (root string, disk *tidyDisk, lists []string) {
		root, disk = dataWorker(t, 50*gb, 100*gb)
		for i, c := range []string{"one", "two", "three"} {
			id := sendData(t, "data/"+c, map[string]string{"a": c, "s": "shared"})
			unused(t, root, id, time.Duration(3-i)*24*time.Hour)
			lists = append(lists, filepath.Join(root, "data", "sets", id))
		}
		disk.free = 1 * gb
		return root, disk, lists
	}
	t.Run("two damaged", func(t *testing.T) {
		root, disk, lists := begin(t)
		for _, list := range lists[1:] {
			if err := os.WriteFile(list, []byte("takt-data 1"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		log := tidy(root, disk)
		if log += tidy(root, disk); stored(root) != 0 || len(heldData(root)) != 0 {
			t.Errorf("%d files and %d sets are left: %s", stored(root), len(heldData(root)), log)
		}
	})
	t.Run("one that can't be read", func(t *testing.T) {
		root, disk, lists := begin(t)
		if err := errors.Join(os.Remove(lists[1]), os.Mkdir(lists[1], 0o755)); err != nil { // which reads as no file
			t.Fatal(err)
		}
		if log := tidy(root, disk); stored(root) != 4 || !strings.Contains(log, "no file goes") {
			t.Errorf("at first, %d of 4 files are left, and the log says %q", stored(root), log)
		}
		disk.free = 5*gb + 1
		more := dataSet(t, map[string]string{"b": "more"})
		if _, _, err := call[any](t, bytes.NewReader(more.Encode()), "data-missing", "host", "data/more"); err == nil ||
			!strings.Contains(err.Error(), "couldn't make room for more: can't tell what the data set "+filepath.Base(lists[1])[:12]+" needs") {
			t.Errorf("another data folder isn't told why there is no room: %v", err)
		}
		disk.free = 1 * gb
		if held := DataHoldings(); len(held) != 2 {
			t.Errorf("the coordinator hears of a set no job can use: %+v", held)
		}
		since := time.Now().Add(-25 * time.Hour)
		if err := os.Chtimes(lists[1]+".unread", since, since); err != nil {
			t.Fatal(err)
		}
		log := tidy(root, disk)
		if log += tidy(root, disk); stored(root) != 0 || len(heldData(root)) != 0 {
			t.Errorf("a day later, %d files and %d sets are left: %s", stored(root), len(heldData(root)), log)
		}
	})
}

// A transfer that is refused, or has nothing to send, must not keep what
// would make room for it, however often it is tried.
func TestRefusedTransferKeepsNoLeftovers(t *testing.T) {
	root, _ := dataWorker(t, 50*gb, 100*gb)
	if _, _, err := call[dataset.PutResult](t, dataPack(t, "orphan", "wanted"), "data-put", "host"); err != nil {
		t.Fatal(err)
	}
	arrived := filepath.Join(root, "data", "arrived")
	quiet := func(d time.Duration) time.Time {
		t.Helper()
		at := time.Now().Add(-d).Truncate(time.Second)
		if err := os.Chtimes(arrived, at, at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	lastArrival := func() time.Time { return dataStore(root).LastArrival() }
	ask := func(name string, m dataset.Manifest) error {
		_, _, err := call[any](t, bytes.NewReader(m.Encode()), name, "host", "data/images")
		return err
	}
	big, err := dataset.NewManifest([]dataset.File{{Path: "a.bin", Size: int64(60 * gb), SHA256: strings.Repeat("a", 64)}})
	if err != nil {
		t.Fatal(err)
	}
	at := quiet(50 * time.Minute)
	if err := ask("data-missing", big); err == nil {
		t.Fatal("60 GB fit on 50")
	}
	if got := lastArrival(); !got.Equal(at) {
		t.Errorf("a refused transfer counts as one that goes on: %v, not %v", got, at)
	}
	here := dataSet(t, map[string]string{"a": "wanted"})
	for _, name := range []string{"data-missing", "data-commit", "data-missing", "data-commit"} {
		if err := ask(name, here); err != nil {
			t.Fatal(err)
		}
	}
	if got := lastArrival(); !got.Equal(at) {
		t.Errorf("a set that is here counts as one that comes: %v, not %v", got, at)
	}
	if err := ask("data-missing", dataSet(t, map[string]string{"a": "new"})); err != nil {
		t.Fatal(err)
	}
	if got := lastArrival(); time.Since(got) > time.Minute {
		t.Errorf("one that is to come doesn't count: %v", got)
	}
}

// What old transfers left makes room for a new one, but for files the new
// one names.
func TestLeftoversMakeRoom(t *testing.T) {
	root, disk := dataWorker(t, 50*gb, 100*gb)
	if _, _, err := call[dataset.PutResult](t, dataPack(t, "orphan"), "data-put", "host"); err != nil {
		t.Fatal(err)
	}
	sendData(t, "data/old", map[string]string{"a": "old"})
	store := dataStore(root)
	disk.free = 5*gb + 10 // the leftover has 6 bytes, the set nobody uses 3
	now := time.Now().Add(2 * time.Hour)
	stored := func() int {
		files, _ := filepath.Glob(filepath.Join(root, "data", "blobs", "*", "*"))
		return len(files)
	}
	room := func(files map[string]string, need uint64) error {
		_, err := makeDataRoom(store, dataSet(t, files), "data/images", need, math.MaxUint64, now)
		return err
	}
	if _, err := makeDataRoom(store, dataSet(t, map[string]string{"a": "new"}), "data/images", 16, math.MaxUint64, time.Now()); err == nil || stored() != 2 {
		t.Errorf("its transfer may go on, but %d files are left: %v", stored(), err)
	}
	if err := room(map[string]string{"a": "new"}, 20); err == nil || stored() != 2 {
		t.Errorf("it went although that made too little room: %v", err)
	}
	if err := room(map[string]string{"a": "orphan"}, 16); err == nil || stored() != 2 {
		t.Errorf("a file the new set names counts as room for it: %v", err)
	}
	if err := room(map[string]string{"a": "new"}, 16); err != nil || stored() != 1 || len(heldData(root)) != 1 {
		t.Errorf("what an old transfer left could make room, but %d files are left, or the set nobody uses went for nothing: %v", stored(), err)
	}
}
