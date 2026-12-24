package sysinstall

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/selfupdate"
)

// installedOrNew is this Mac's system install, or the one it would get.
func installedOrNew() (sys paths.System, had bool) {
	if sys, had = paths.SystemInstall(); !had {
		sys = macLayout()
	}
	return sys, had
}

// Refusal is why Install would refuse o before it changes anything, as far
// as this user sees; nil when it wouldn't. Setup says it before it asks for
// a password, and in a dry run.
func Refusal(o Options) error {
	sys, _ := installedOrNew()
	if err := o.setRole(&sys); err != nil {
		return err
	}
	return o.refuse(sys)
}

// refuse is Refusal for sys with its role set.
func (o Options) refuse(sys paths.System) error {
	if foreign(cliLink) {
		return errForeign(cliLink)
	}
	if sys.CoordinatorOnly() {
		if at := foreignFleet(o.person()); at != "" {
			return fmt.Errorf("this Mac is a worker of %s: takt uninstall takes it out of that fleet first", at)
		}
	}
	return o.refuseWithoutBuilds(sys)
}

// refuseWithoutBuilds keeps the other machines from being left on an old
// version. The coordinator drops the builds of any version but its own when
// it starts, and one that is no release's has none to fetch in their place.
func (o Options) refuseWithoutBuilds(sys paths.System) error {
	coordinator := o.Coordinator || !o.WorkerOnly && (sys.CoordinatorOnly() || exists(DaemonPlistPath(CoordinatorLabel)))
	if !coordinator || o.Builds != "" || selfupdate.IsRelease(model.BuildVersion) {
		return nil
	}
	dir := servedBuilds(sys, o.person())
	if dir == "" {
		return nil // no machine gets one from here yet: CoordinatorNotes
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "VERSION"))
	served := strings.TrimSpace(string(raw))
	if served == model.BuildVersion {
		return nil
	}
	if served == "" {
		served = "an unknown version"
	}
	again := "system update"
	if o.CoordinatorOnly {
		again = "setup --coordinator-only"
	}
	return fmt.Errorf("the coordinator here gives the other machines builds of %s, and this takt is %s, which no release has: they would stay on the old one. Bring this version's builds along: script/fleet-build DIR makes them, then run in that folder: sudo ./takt-darwin-%s %s --builds \"$PWD\"", served, model.BuildVersion, runtime.GOARCH, again)
}

// servedBuilds is the folder with builds that sys's coordinator serves, or
// that a person's own coordinator serves which becomes a coordinator-only
// Mac's; "" when there are none.
func servedBuilds(sys paths.System, person string) string {
	dirs := []string{filepath.Join(sys.Home, "builds")}
	if home, _, _, err := LookupPerson(person); err == nil && person != "" && sys.CoordinatorOnly() {
		dirs = append(dirs, filepath.Join(home, ".local", "share", "takt", "bin"))
	}
	for _, dir := range dirs {
		if found, _ := filepath.Glob(filepath.Join(dir, "takt-*")); len(found) > 0 {
			return dir
		}
	}
	return ""
}

// foreign says whether p is there and no takt: some other tool of that name,
// which is its owner's to move. A link counts as what it leads to, and one
// that leads nowhere as what it is named for.
func foreign(p string) bool {
	if !exists(p) {
		return false
	}
	data, err := os.ReadFile(p) // through a link
	if errors.Is(err, fs.ErrNotExist) {
		to, _ := os.Readlink(p)
		return filepath.Base(to) != "takt"
	}
	return err != nil || !bytes.Contains(data, []byte("takt.now/takt/"))
}

func errForeign(p string) error {
	return fmt.Errorf("%s is another program, not Takt, and Takt's command goes there: move it away first", p)
}

// Replaces says what an install for person puts something of its own in place
// of, and which shared folders it adds: what takt uninstall doesn't undo.
func Replaces(person string) (lines []string) {
	sys, _ := installedOrNew()
	if to, _ := os.Readlink(cliLink); exists(cliLink) && !strings.HasPrefix(to, sys.Bin+"/") {
		lines = append(lines, "the takt that is "+cliLink+" now replaced, for good")
	}
	if home, _, _, err := LookupPerson(person); err == nil && person != "" && person != "root" {
		l := filepath.Join(home, ".local", "bin", "takt")
		if to, _ := os.Readlink(l); exists(l) && to != cliLink && !foreign(l) {
			lines = append(lines, l+", an earlier takt, replaced by a link to "+cliLink)
		}
	}
	for _, dir := range []string{filepath.Dir(cliLink), filepath.Dir(sys.Bin)} {
		if !exists(dir) {
			lines = append(lines, "the folder "+dir+", which stays after takt uninstall")
		}
	}
	return lines
}

// noBuildsNote says that a coordinator-only Mac has no builds for other
// machines when o is installed: none of its own, and no release's to fetch.
func (o Options) noBuildsNote(sys paths.System) []string {
	if o.Builds != "" || selfupdate.IsRelease(model.BuildVersion) || servedBuilds(sys, o.person()) != "" {
		return nil
	}
	return []string{fmt.Sprintf("this takt (%s) is no release's, so other machines can't join or update until this coordinator has builds for them: script/fleet-build makes them, and --builds brings them along", model.BuildVersion)}
}

// CoordinatorNotes are what the owner of a coordinator-only Mac should know
// before o is installed.
func CoordinatorNotes(o Options) []string {
	sys, _ := installedOrNew()
	if err := o.setRole(&sys); err != nil {
		return nil // the install says it
	}
	return o.coordinatorNotes(sys)
}

func (o Options) coordinatorNotes(sys paths.System) []string {
	custom, _ := exec.Command("pmset", "-g", "custom").Output()
	return append(coordinatorNotes(fileVaultOn(), string(custom)), o.noBuildsNote(sys)...)
}

// Leftovers says what stays of the jobs a Mac ran once it is a coordinator
// only, and how to be rid of it: no worker is left to tidy up after them.
func Leftovers(person string) (lines []string) {
	sys, _ := installedOrNew()
	var kept []string
	for _, p := range []string{filepath.Join(sys.Home, ".tart"), filepath.Join(sys.Bin, "tart.app"), sys.Cache} {
		if exists(p) {
			kept = append(kept, p)
		}
	}
	if len(kept) > 0 {
		lines = append(lines, "what its jobs left stays until takt uninstall: "+strings.Join(kept, ", "))
	}
	if home, _, _, err := LookupPerson(person); err == nil && person != "" && person != "root" {
		if tart := filepath.Join(home, ".tart"); exists(tart) {
			lines = append(lines, tart+" stays, with the VM images Takt has there: it uses them no more")
		}
	}
	return lines
}
