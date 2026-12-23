package coord

import (
	"takt.now/takt/internal/paths"
	"takt.now/takt/internal/sysinstall"
	"takt.now/takt/internal/worker"
)

// A coordinator-only machine (takt setup --coordinator-only) holds the
// fleet's queue and never runs a job: it has no worker of its own, so the
// fleet doesn't list it.

// refuseOwnWorker is why this machine gets no worker, nil where it may.
func refuseOwnWorker() error {
	if sys, ok := paths.SystemInstall(); ok && sys.CoordinatorOnly() {
		return sysinstall.ErrCoordinatorOnly
	}
	return nil
}

// ForgetOwnWorker drops the worker this machine had before it became a
// coordinator only. Its record would stay offline in the fleet for good.
func (c *Coordinator) ForgetOwnWorker() error {
	if name := c.selfName(); name != "" {
		return c.RemoveMachine(name)
	}
	return nil
}

// displayName is what the coordinator's machine is called to those who look
// for it. selfName is where its jobs run, "" where none do.
func (c *Coordinator) displayName() string {
	if name := c.selfName(); name != "" {
		return name
	}
	return worker.DefaultMachineName()
}
