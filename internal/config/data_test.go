package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDataKeyInTaktYML(t *testing.T) {
	dir := writeFiles(t, map[string]string{"takt.yml": `data: data/images/
jobs:
  lint: golint
  train:
    run: python train.py
    data: [data/raw, ./data/labels, data/images]
  label:
    run: python label.py
    data: data/raw
`})
	cfg, _, err := FindAndLoad(dir)
	if err != nil {
		t.Fatal(err)
	}
	for job, want := range map[string][]string{
		"":      {"data/images"},
		"lint":  {"data/images"},
		"train": {"data/images", "data/raw", "data/labels"},
		"label": {"data/images", "data/raw"},
	} {
		if got := cfg.DataFor(job); !slices.Equal(got, want) {
			t.Errorf("job %q gets %q, want %q", job, got, want)
		}
	}
	if len(cfg.Warnings) > 0 {
		t.Errorf("warnings: %q", cfg.Warnings)
	}
	if got := (*Config)(nil).DataFor("x"); got != nil {
		t.Errorf("without a takt.yml: %q", got)
	}

	var many []string
	for i := range MaxDataFolders + 1 {
		many = append(many, fmt.Sprintf("data/%d", i))
	}
	for body, want := range map[string]string{
		"data: /srv/images\n":         "takt.yml:1: data: /srv/images: give a folder below takt.yml's",
		"data: ~/images\n":            "takt.yml:1: data: ~/images: give a folder below takt.yml's",
		"data: ../images\n":           "takt.yml:1: data: ../images: give a folder below takt.yml's",
		"data: data/../../images\n":   "takt.yml:1: data: data/../../images: give a folder below takt.yml's",
		"data: ..\n":                  "takt.yml:1: data: ..: give a folder below takt.yml's",
		"data: 'data\\images'\n":      `takt.yml:1: data: data\images: write folders with /`,
		"data: data/*\n":              "takt.yml:1: data: data/*: name the folder itself",
		"data: 'data/im?ges'\n":       "takt.yml:1: data: data/im?ges: name the folder itself",
		"data: 'data/[ab]'\n":         "takt.yml:1: data: data/[ab]: name the folder itself",
		"data: .\n":                   "takt.yml:1: data: . is the whole project",
		"data: ./\n":                  "takt.yml:1: data: ./ is the whole project",
		"data: .git/lfs\n":            "takt.yml:1: data: .git/lfs can't be a data folder",
		"data: vendor/.GIT\n":         "takt.yml:1: data: vendor/.GIT can't be a data folder",
		"data: 'C:/images'\n":         "takt.yml:1: data: C:/images",
		"data:\n":                     "takt.yml:1: data: names no folder",
		"data: []\n":                  "takt.yml:1: data: names no folder",
		"data: ['']\n":                "takt.yml:1: data: has an empty entry",
		"data: {a: b}\n":              "takt.yml:1: data: expected a value or a list",
		"data: [data, data/images]\n": "takt.yml:1: data: data and data/images lie in one another",
		"data: [Data/images, data]\n": "takt.yml:1: data: Data/images and data lie in one another",
		"data: [Data, data]\n":        "takt.yml:1: data: Data and data lie in one another",
		"data: [" + strings.Join(many, ", ") + "]\n": "takt.yml:1: data: 33 folders, and a job may have 32",
		// What a job adds counts with what every job gets, wherever each stands.
		"jobs:\n  a:\n    run: x\n    data: data/images\ndata: data\n": "takt.yml:4: jobs.a.data: data and data/images lie in one another",
	} {
		dir := writeFiles(t, map[string]string{"takt.yml": body})
		if _, _, err := FindAndLoad(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q:\n got %v\nwant %q", body, err, want)
		}
	}
	// A name that only looks like one of those.
	if err := os.WriteFile(filepath.Join(dir, "takt.yml"), []byte("data: [data/..images, dataset, data/a]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := FindAndLoad(dir); err != nil {
		t.Error(err)
	}
}
