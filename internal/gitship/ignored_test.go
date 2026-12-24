package gitship

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestFilesIn(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	git("init", "-q")
	for name, body := range map[string]string{
		".gitignore":        "data/images/\nraw/*.jpg\n",
		"data/images/a.jpg": "a", "data/images/sub/b.jpg": "b",
		"raw/a.jpg": "a", "raw/.gitkeep": "", "raw/new.txt": "new",
		"src/[a]/main.go": "package main", "src/a/new.go": "package a",
	} {
		p := filepath.Join(repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".gitignore", "raw/.gitkeep", ":(literal)src/[a]/main.go")
	for folder, want := range map[string]FolderFiles{
		"data/images":     {Ignored: true},
		"data/images/sub": {Ignored: true},
		"data/nothing":    {},
		"raw":             {New: "raw/new.txt", Ignored: true, Tracked: true},
		"src/[a]":         {Tracked: true}, // no pattern: src/a isn't it
	} {
		if got, err := FilesIn(repo, folder); err != nil || got != want {
			t.Errorf("%s: %+v %v, want %+v", folder, got, err, want)
		}
	}
	if _, err := FilesIn(t.TempDir(), "data"); err == nil {
		t.Error("no repository, and no error")
	}
}
