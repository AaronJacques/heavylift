package main

import (
	"flag"
	"time"
)

// moveFlags are takt setup's and takt system install's flags for the move of a
// per-user install (movejobs.go). Windows has them too, for its help.
type moveFlags struct {
	running   *string
	wait      *time.Duration
	copyCache *bool
}

func addMoveFlags(fs *flag.FlagSet) moveFlags {
	return moveFlags{
		running:   fs.String("running", "", "Jobs still running in your per-user install after --wait: requeue (stop them, they run again after the move), leave (they run on outside Takt), or wait (longer); asked on a terminal, else requeue"),
		wait:      fs.Duration("wait", 10*time.Minute, "How long the move waits for jobs running in your per-user install to finish"),
		copyCache: fs.Bool("copy-cache", false, "Copy your per-user install's cache when it can be neither moved nor copied by reflinks (another file system), without asking"),
	}
}
