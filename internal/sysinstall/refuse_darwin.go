package sysinstall

import (
	"fmt"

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
	if sys.CoordinatorOnly() {
		if at := foreignFleet(o.person()); at != "" {
			return fmt.Errorf("this Mac is a worker of %s: takt uninstall takes it out of that fleet first", at)
		}
	}
	return nil
}
