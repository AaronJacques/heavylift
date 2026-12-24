package sysinstall

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"takt.now/takt/internal/paths"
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
	return nil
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
