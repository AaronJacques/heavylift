//go:build !windows

package simfleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/dataset"
	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// halfway calls cut once half of what it reads is read.
type halfway struct {
	io.Reader
	left int
	cut  func()
}

func (h *halfway) Read(p []byte) (int, error) {
	if h.left > 0 && len(p) > h.left {
		p = p[:h.left]
	}
	n, err := h.Reader.Read(p)
	if h.left -= n; h.left <= 0 && h.cut != nil {
		h.cut()
		h.cut = nil
	}
	return n, err
}

// arrivedFiles are the files of packs still on their way that a machine wrote
// to its disk: they get their places when their pack ends or breaks off.
func arrivedFiles(t testing.TB, f *Fleet, machine string) (files []string) {
	t.Helper()
	must(t, filepath.WalkDir(computerDir(f.cfg.Dir, machine), func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), "new-") && filepath.Base(filepath.Dir(p)) == "incoming" {
			files = append(files, p)
		}
		return nil // what is gone since doesn't matter
	}))
	return files
}

// A data folder goes from the laptop over the coordinator to the PC, and a
// job reads it there. Whatever breaks on the way, what arrived stays, only
// the rest is sent, and nothing counts as there before all of it is. A
// second time nothing is sent.
func TestDataReachesTheJobThatNeedsIt(t *testing.T) {
	f := Start(t, WinPC(), Laptop())
	dir, err := f.Project("laptop", "webapp")
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("/data/\n"), 0o600))
	const files, size = 24, 128 << 10
	body := func(i int) []byte { return bytes.Repeat([]byte(fmt.Sprintf("picture %02d of 24\n", i)), size/17) }
	for i := range files {
		p := filepath.Join(dir, "data", "images", fmt.Sprintf("%d", i%3), fmt.Sprintf("%02d.jpg", i))
		must(t, os.MkdirAll(filepath.Dir(p), 0o700))
		must(t, os.WriteFile(p, body(i), 0o600))
	}

	raw, err := os.ReadFile(linkConfig(filepath.Join(computerDir(f.cfg.Dir, "laptop"), "home")))
	must(t, err)
	var cfg link.WorkerConfig
	must(t, json.Unmarshal(raw, &cfg))
	cl := coord.NewRemoteClient(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 2*patience)
	defer cancel()

	listing, err := dataset.Scan(dir, "data/images")
	must(t, err)
	hashed, err := listing.Hash(ctx, dataset.Options{})
	must(t, err)
	m := hashed.Manifest
	j := model.Job{Command: "cat data/images/*/*.jpg | cksum; test ! -e data/images/none", WorkDir: dir, Detached: true, DataDirs: []string{"data/images"}}
	must(t, cl.Ship(ctx, &j))
	set := model.DataSet{Path: "data/images", ID: m.ID(), Files: len(m.Files), Bytes: m.Bytes()}
	j.Data = []model.DataSet{set}
	plan, err := cl.PlanData(ctx, j)
	if err != nil || plan.Machine != "win-pc" || plan.Side != model.DataInVM || plan.Held {
		t.Fatalf("plan %+v: %v", plan, err)
	}
	at := coord.DataTarget{Machine: plan.Machine, Side: plan.Side}
	s := coord.DataSession{Token: "t1", Folder: "data/images", Total: m.Bytes()}

	bodies := map[string][]byte{}
	for i, f := range m.Files {
		b, err := os.ReadFile(filepath.Join(dir, "data", "images", filepath.FromSlash(f.Path)))
		must(t, err)
		bodies[m.Files[i].SHA256] = b
	}
	pack := func(want []dataset.Wanted) *bytes.Buffer {
		var b bytes.Buffer
		w := dataset.NewPackWriter(&b)
		for _, f := range want {
			must(t, w.Add(f.SHA256, f.Size, f.Have, f.Size-f.Have, bytes.NewReader(bodies[f.SHA256][f.Have:])))
		}
		must(t, w.Close())
		return &b
	}
	// missing asks until the way to the PC is open again.
	missing := func() (want []dataset.Wanted) {
		t.Helper()
		eventually(t, patience, "answer about what is missing", func() bool {
			var err error
			want, err = cl.DataMissing(ctx, at, m, s, 0)
			return err == nil
		})
		return want
	}
	want := missing()
	if len(want) != files {
		t.Fatalf("%d files are missing at first", len(want))
	}
	sent := 0
	for _, breaks := range []struct {
		what     string
		cut, fix func()
	}{
		{"the submitter's network", func() { must(t, f.Net("laptop", Cut)) }, func() { must(t, f.Net("laptop", Up)) }},
		{"the PC's network", func() { must(t, f.Net("win-pc", Cut)) }, func() { must(t, f.Net("win-pc", Up)) }},
		{"the coordinator", func() { must(t, f.PowerOff("")) }, func() { must(t, f.Boot("")) }},
	} {
		p := pack(want[:8])
		half := &halfway{Reader: p, left: p.Len() / 2, cut: func() {
			// What is still in a buffer goes with the connection.
			eventually(t, 20*time.Second, "file of the pack on the PC", func() bool { return len(arrivedFiles(t, f, "win-pc")) > 1 })
			breaks.cut()
		}}
		if put, err := cl.DataPut(ctx, at, s, half); err == nil {
			t.Fatalf("%s broke, and the pack arrived: %+v", breaks.what, put)
		}
		breaks.fix()
		eventually(t, 20*time.Second, "end of the broken pack on the PC", func() bool { return len(arrivedFiles(t, f, "win-pc")) == 0 })
		now := missing()
		if len(now) >= len(want) || len(now) <= len(want)-8 {
			t.Fatalf("%s broke in the middle of 8 files: %d were missing, now %d", breaks.what, len(want), len(now))
		}
		sent += len(want) - len(now)
		want = now
		if pc, err := f.Machine("win-pc"); err != nil || len(pc.Data) != 0 {
			t.Fatalf("part of a folder counts as there: %+v %v", pc.Data, err)
		}
		if h, still, err := cl.DataCommit(ctx, at, m, s); err != nil || len(still) != len(want) {
			t.Fatalf("a commit with %d files missing: %+v, %d, %v", len(want), h, len(still), err)
		}
	}
	if put, err := cl.DataPut(ctx, at, s, pack(want)); err != nil || put.Files != len(want) || sent+put.Files != files {
		t.Fatalf("the rest: %+v %v, after %d files", put, err, sent)
	}
	if _, still, err := cl.DataCommit(ctx, at, m, s); err != nil || len(still) != 0 {
		t.Fatalf("commit: %d missing, %v", len(still), err)
	}

	set.SentFiles, set.SentBytes = files, m.Bytes()
	j.Data = []model.DataSet{set}
	job, err := cl.Submit(ctx, j)
	must(t, err)
	done, err := cl.Wait(ctx, job.ID)
	must(t, err)
	log, err := cl.Logs(ctx, job.ID)
	must(t, err)
	if done.State != model.StateDone || done.Machine != "win-pc" {
		t.Fatalf("%s on %q: %s\n%s", done.State, done.Machine, done.Reason, log)
	}
	if !strings.Contains(log, " "+fmt.Sprint(m.Bytes())+"\n") { // cksum: a sum, then the bytes it read
		t.Errorf("the job didn't read all of the data:\n%s", log)
	}
	if !strings.Contains(log, "takt: data/images: 24 files (") || !strings.Contains(log, "takt: data/images: copied for this job") {
		t.Errorf("the log says nothing of the data:\n%s", log)
	}

	// The second time.
	eventually(t, patience, "probe that tells of the data", func() bool {
		pc, err := f.Machine("win-pc")
		must(t, err)
		return len(pc.Data) == 2 && pc.LastProbeAt.After(done.EndedAt)
	})
	if plan, err = cl.PlanData(ctx, j); err != nil || !plan.Held || plan.Machine != "win-pc" {
		t.Errorf("a second plan %+v: %v", plan, err)
	}
	if want, err := cl.DataMissing(ctx, at, m, s, 0); err != nil || len(want) != 0 {
		t.Errorf("a second time %d files go: %v", len(want), err)
	}
	st, err := f.status()
	must(t, err)
	if len(st.Uploads) != 0 {
		t.Errorf("still on their way: %+v", st.Uploads)
	}
}

// dataProject is a project on the laptop with n pictures in data/images,
// which git ignores and takt.yml declares.
func dataProject(t *testing.T, f *Fleet, n int) string {
	t.Helper()
	dir, err := f.Project("laptop", "webapp")
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("/data/\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "takt.yml"), []byte("jobs:\n  train:\n    run: cat data/images/*.jpg | cksum\n    data: data/images\n"), 0o600))
	must(t, os.MkdirAll(filepath.Join(dir, "data", "images"), 0o700))
	for i := range n {
		must(t, os.WriteFile(filepath.Join(dir, "data", "images", fmt.Sprintf("%02d.jpg", i)), []byte(fmt.Sprintf("picture %02d\n", i)), 0o600))
	}
	return dir
}

// train runs the project's job from the laptop, and returns what it said.
func train(t *testing.T, f *Fleet, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := f.CLI("laptop", append([]string{"run"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// storedFiles are the files of data folders that a machine keeps, by hash.
func storedFiles(t *testing.T, f *Fleet, machine string) map[string]os.FileInfo {
	t.Helper()
	files := map[string]os.FileInfo{}
	must(t, filepath.WalkDir(computerDir(f.cfg.Dir, machine), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && filepath.Base(filepath.Dir(filepath.Dir(p))) == "blobs" {
			if info, err := d.Info(); err == nil {
				files[d.Name()] = info
			}
		}
		return nil
	}))
	return files
}

// Of takt run three times, the first sends the folder, the second none of it,
// and the third, after a change, the one file that changed: as takt says it,
// as the laptop's network counts it, and as the PC's disk has it.
func TestOnlyWhatChangedGoesAgain(t *testing.T) {
	f := Start(t, WinPC(), Laptop())
	const files, size = 4, 1 << 20
	dir := dataProject(t, f, files)
	picture := func(i, version int) {
		t.Helper()
		body := make([]byte, size) // which nothing on the way makes smaller
		_, _ = rand.NewChaCha8([32]byte{byte(i), byte(version)}).Read(body)
		must(t, os.WriteFile(filepath.Join(dir, "data", "images", fmt.Sprintf("%02d.jpg", i)), body, 0o600))
	}
	for i := range files {
		picture(i, 1)
	}
	before := map[string]os.FileInfo{}
	for _, run := range []struct {
		what string
		sent int
		says string
	}{
		{"the first", files, "4 sent (4.0 MB), 0 already there"},
		{"the second", 0, "0 sent (0 B), 4 already there"},
		{"one after a change", 1, "1 sent (1.0 MB), 3 already there"},
	} {
		if run.sent == 1 {
			picture(2, 2)
		}
		start := f.nodes["laptop"].proxy.sent.Load()
		out, err := train(t, f, dir, "train")
		if err != nil || !strings.Contains(out, "data/images: on win-pc: 4 files (4.0 MB) checked, "+run.says) {
			t.Fatalf("%s: %v\n%s", run.what, err, out)
		}
		went := f.nodes["laptop"].proxy.sent.Load() - start
		if least := int64(run.sent) * size; went < least || went >= least+size/2 {
			t.Errorf("%s: %d bytes left the laptop, with %d files of %d to send", run.what, went, run.sent, size)
		}
		now, fresh := storedFiles(t, f, "win-pc"), 0
		for sha, info := range now {
			if old := before[sha]; old == nil || !os.SameFile(old, info) {
				fresh++
			}
		}
		if fresh != run.sent {
			t.Errorf("%s: %d files are new on the PC, want %d", run.what, fresh, run.sent)
		}
		t.Logf("%s: %d bytes left the laptop, %d files are new on the PC", run.what, went, fresh)
		before = now
	}
}

// The laptop has the data as well once a job got it, and stands in when the
// PC is away. With the PC away from the start, only the laptop gets it, and
// the submitter reads why.
func TestTheLaptopStandsInWithItsOwnData(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs a disk that clones files")
	}
	f := fallbackFleet(t)
	dir := dataProject(t, f, 6)
	out, err := train(t, f, dir, "train")
	if err != nil || !strings.Contains(out, "data/images: on win-pc: 6 files (66 B) checked, 6 sent (66 B), 0 already there") || strings.Contains(out, "can't stand in") {
		t.Fatalf("%v\n%s", err, out)
	}
	laptop, err := f.Machine("laptop")
	must(t, err)
	if len(laptop.Data) != 1 || !laptop.Data[0].Seeded {
		t.Errorf("the laptop has %+v", laptop.Data)
	}
	must(t, f.PowerOff("win-pc"))
	online(t, f, "win-pc", false)
	must(t, os.WriteFile(filepath.Join(dir, "data", "images", "03.jpg"), []byte("another 03\n"), 0o600))
	out, err = train(t, f, dir, "train")
	if err != nil || !strings.Contains(out, "win-pc is offline and doesn't have data/images, so only laptop can run this job") ||
		!strings.Contains(out, "data/images: on laptop: 6 files (66 B) checked, 0 sent (0 B), 6 already there") || !strings.Contains(out, " 66\n") {
		t.Errorf("%v\n%s", err, out)
	}
}
