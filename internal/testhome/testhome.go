// Package testhome gives a package's tests a home folder of their own, so
// they never write to the one of the person running them, whose Takt may be
// at work in it. script/check fails when tests leave something in the home
// they were given: a package that writes to one calls Use in its TestMain.
package testhome

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Use makes the folder home in dir this process's home, and that of all it
// starts. Go keeps its caches and settings where they are.
func Use(dir string) {
	for _, k := range []string{"GOCACHE", "GOMODCACHE", "GOPATH", "GOENV"} {
		if os.Getenv(k) == "" {
			if out, err := exec.Command("go", "env", k).Output(); err == nil {
				set(k, strings.TrimSpace(string(out)))
			}
		}
	}
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		panic(err)
	}
	set("HOME", home)
	if runtime.GOOS == "windows" {
		set("USERPROFILE", home)
		set("APPDATA", filepath.Join(home, "AppData", "Roaming"))
		set("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	}
	for _, k := range []string{"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "TAKT_CACHE_DIR", "TAKT_STATE_DIR"} {
		if err := os.Unsetenv(k); err != nil {
			panic(err)
		}
	}
}

func set(k, v string) {
	if err := os.Setenv(k, v); err != nil {
		panic(err)
	}
}

// Left are the files and empty folders in home, but for what the go command
// keeps there.
func Left(home string) (left []string, err error) {
	err = filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == home {
			return err
		}
		if d.IsDir() {
			if d.Name() == "go" || d.Name() == "go-build" {
				return fs.SkipDir
			}
			if in, err := os.ReadDir(path); err != nil || len(in) > 0 {
				return err
			}
		}
		left = append(left, path)
		return nil
	})
	return left, err
}
