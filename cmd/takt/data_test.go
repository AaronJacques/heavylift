package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/config"
	"takt.now/takt/internal/model"
)

func TestDataJobs(t *testing.T) {
	dir := t.TempDir()
	load := func(yml string) *config.Config {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "takt.yml"), []byte(yml), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.LoadYAML(filepath.Join(dir, "takt.yml"))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	const jobs = `jobs:
  train: {run: a, data: data/images}
  retrain: {run: b, data: data/images}
  export: {run: c, data: data/images, runs-on: windows}
  lint: {run: d}
`
	const none = `data: data/images
jobs:
  a-local: {run: a, here: true}
  vm: {run: b, runs-on: windows-vm}
`
	const local, vm = "the job a-local runs in the checkout (here: true), which has its folders", "the job vm runs in a Windows VM, and data folders don't reach those yet"
	for _, tc := range []struct{ yml, name, want, err, skipped string }{
		{jobs, "", "export retrain", "", ""}, // train sends what retrain does
		{jobs, "train", "train", "", ""},
		{jobs, "lint", "", "takt.yml gives the job lint no data folder", ""},
		{jobs, "deploy", "", "deploy is not a job in this project's takt.yml (it has export, lint, retrain, train)", ""},
		{"data: data/images\n", "", "-", "", ""},
		{"image: x\n", "", "", "declares no data folder", ""},
		// Those that get none sent keep nobody else from theirs.
		{none + "  train: {run: c}\n", "", "train", "", local + vm},
		{none, "", "", "no job in this project's takt.yml gets its data folders sent", local + vm},
		{none, "a-local", "a-local", "", ""}, // asked for, the answer is an error
		{jobs + "windows: {env: {A: b}}\n", "", "retrain", "", "the job export runs in a Windows VM, and data folders don't reach those yet"},
	} {
		got, skipped, err := dataJobs(load(tc.yml), dir, tc.name)
		if said := strings.ReplaceAll(strings.Join(skipped, ""), ": nothing to send for it", ""); said != tc.skipped {
			t.Errorf("%q of %q skips %q, want %q", tc.name, tc.yml, said, tc.skipped)
		}
		var names []string
		for _, j := range got {
			name := j.NamedJob
			if name == "" {
				name = "-"
			}
			names = append(names, name)
		}
		if strings.Join(names, " ") != tc.want || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q of %q: %q %v", tc.name, tc.yml, names, err)
		}
	}
}

func TestDataStatusLists(t *testing.T) {
	now := time.Now()
	id := strings.Repeat("ab", 32)
	var b strings.Builder
	writeDataStatus(&b, []model.Machine{
		{Name: "win-pc", OS: "windows", Data: []model.DataHolding{
			{ID: id, Side: model.DataInVM, Label: "data/images", Files: 6722, Bytes: 28 << 30, LastUsed: now.Add(-3 * time.Minute)},
			{ID: id, Side: model.DataOnHost, Label: "data/images", Files: 6722, Bytes: 28 << 30, LastUsed: now.Add(-72 * time.Hour)}}},
		{Name: "laptop", OS: "darwin", Online: true, Data: []model.DataHolding{{ID: id, Side: model.DataOnHost, Label: "data/images", Files: 6722, Bytes: 28 << 30, Seeded: true, LastUsed: now}}},
		{Name: "empty", Online: true},
	}, now)
	want := `win-pc (away; as last seen)
  data/images  abababababab  6722 files  28.0 GB  used 3 days ago  for jobs on Windows itself
  data/images  abababababab  6722 files  28.0 GB  used 3 min ago   for container jobs
laptop
  data/images  abababababab  6722 files  28.0 GB  used just now  takes no room beside the folder itself
`
	if b.String() != want {
		t.Errorf("got\n%s\nwant\n%s", b.String(), want)
	}
	b.Reset()
	writeDataStatus(&b, []model.Machine{{Name: "empty"}}, now)
	if !strings.Contains(b.String(), "No machine has a data folder.") {
		t.Errorf("got %q", b.String())
	}
}
