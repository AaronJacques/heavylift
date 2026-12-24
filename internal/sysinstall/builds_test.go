//go:build !windows

package sysinstall

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
)

func folder(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func holds(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		raw, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		out = append(out, e.Name()+"="+strings.TrimSpace(string(raw)))
	}
	return strings.Join(out, " ")
}

// The builds a coordinator serves change all at once, with the version they
// are of, and only once it stopped. Builds of another version than the takt
// that installs them would be dropped at its start, so they change nothing.
func TestBuildsAreSwappedWithTheirVersion(t *testing.T) {
	home := t.TempDir()
	served := folder(t, filepath.Join(home, "builds"), map[string]string{"takt-linux-amd64": "old", "takt-darwin-amd64": "old", "VERSION": "0.0.1+old"})
	const before = "VERSION=0.0.1+old takt-darwin-amd64=old takt-linux-amd64=old"
	sys := paths.System{Home: home}
	stopped := 0
	stop := func() {
		if got := holds(t, served); got != before {
			t.Errorf("changed while the coordinator still ran: %s", got)
		}
		stopped++
	}
	for _, c := range []struct {
		files map[string]string
		err   string
	}{
		{map[string]string{"takt-linux-amd64": "new", "VERSION": "0.0.2+other"}, "use the takt in that folder"},
		{map[string]string{"takt-linux-amd64": "new"}, "script/fleet-build"},
		{map[string]string{"VERSION": model.BuildVersion}, "holds no builds"},
	} {
		_, err := replaceBuilds(sys, folder(t, t.TempDir(), c.files), os.Getuid(), os.Getgid(), stop)
		if err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%v: %v", c.files, err)
		}
		if got := holds(t, home+"/builds"); got != before || stopped != 0 {
			t.Fatalf("%v: serves %s, stopped %d times", c.files, got, stopped)
		}
	}

	folder(t, served+".new", map[string]string{"takt-windows-amd64.exe": "cut short"})
	src := folder(t, t.TempDir(), map[string]string{"takt-linux-amd64": "new", "takt-windows-amd64.exe": "new", "notes.txt": "mine", "VERSION": model.BuildVersion + "\n"})
	if note, err := replaceBuilds(sys, src, os.Getuid(), os.Getgid(), stop); err != nil || note != "" {
		t.Fatal(note, err)
	}
	if got, want := holds(t, served), "VERSION="+model.BuildVersion+" takt-linux-amd64=new takt-windows-amd64.exe=new"; got != want || stopped != 1 {
		t.Errorf("serves %s, want %s; stopped %d times", got, want, stopped)
	}
	if got := holds(t, home); got != "builds=" {
		t.Errorf("left %s", got)
	}
	if st, err := os.Stat(filepath.Join(served, "takt-linux-amd64")); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("a build people can't run: %v, %v", st.Mode(), err)
	}
}

// A swap that fails leaves the builds there were, and one that only leaves
// the old ones behind is no failure.
func TestAFailedSwapKeepsTheOldBuilds(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write anywhere")
	}
	files := func(text string) map[string]string {
		return map[string]string{"takt-linux-amd64": text, "VERSION": model.BuildVersion}
	}
	for _, c := range []struct {
		what         string
		stop         func(home string) // what goes wrong once it stopped
		serves, note string
		fails        bool
	}{
		{"nothing may be renamed", func(home string) { _ = os.Chmod(home, 0o555) }, "old", "", true},
		{"the old ones can't be removed", func(home string) { _ = os.Chmod(filepath.Join(home, "builds", "canary"), 0o555) }, "new", "are still in", false},
	} {
		home := t.TempDir()
		served := folder(t, filepath.Join(home, "builds"), files("old"))
		folder(t, filepath.Join(served, "canary"), files("staged"))
		note, err := replaceBuilds(paths.System{Home: home}, folder(t, t.TempDir(), files("new")), os.Getuid(), os.Getgid(), func() { c.stop(home) })
		for _, dir := range []string{home, filepath.Join(home, "builds", "canary"), filepath.Join(home, "builds.old", "canary")} {
			_ = os.Chmod(dir, 0o755) // for the test's end
		}
		raw, _ := os.ReadFile(filepath.Join(served, "takt-linux-amd64"))
		if (err != nil) != c.fails || string(raw) != c.serves || !strings.Contains(note, c.note) || (note == "") != (c.note == "") {
			t.Errorf("%s: %v, note %q, serves %s", c.what, err, note, raw)
		}
	}
}
