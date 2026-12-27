package worker

import (
	"fmt"
	"strings"
	"time"
)

// StopGrace is how long a job Takt stops (takt cancel, a timeout, a
// machine stopped) has between TERM and KILL: time for a trap to remove
// what the job made, a test runner to shut its browsers, a container's
// init to pass the signal on. A cancelled job used to be killed outright,
// and left a file its TERM trap would have removed.
const StopGrace = 10 * time.Second

// leftNamed is how many programs LeftRunning names.
const leftNamed = 3

// LeftRunning says which programs a stop left alone on machine on ("" for
// this one), as it can't tell whether the job started them (StopNaming).
// On a Mac in use many may have come while the job ran, so it names a few.
func LeftRunning(on string, unsure []string) string {
	if on != "" {
		on = " on " + on
	}
	them, names := "it", strings.Join(unsure, ", ")
	if len(unsure) > 1 {
		them = "them"
	}
	if more := len(unsure) - leftNamed; more > 0 {
		names = fmt.Sprintf("%s and %d more", strings.Join(unsure[:leftNamed], ", "), more)
	}
	return fmt.Sprintf("left running%s, as Takt can't tell whether this job started %s: %s", on, them, names)
}
