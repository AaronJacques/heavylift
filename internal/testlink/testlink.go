// Package testlink makes links for tests, on Windows too, where most accounts
// may make only some.
package testlink

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// Make makes a link at path that names to. An account that Windows lets make
// none gets a junction, which only leads to a folder that is there.
func Make(to, path string) error {
	err := os.Symlink(to, path)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	if !filepath.IsAbs(to) {
		to = filepath.Join(filepath.Dir(path), to)
	}
	if st, serr := os.Stat(to); serr != nil || !st.IsDir() {
		return err
	}
	return exec.Command("cmd", "/c", "mklink", "/J", path, to).Run()
}
