//go:build taktsim

package coord

import "time"

// In a simulated fleet (internal/simfleet) a job waits seconds for its
// machine's link, so its tests needn't wait longer.
func init() { LinkReattachWait = 5 * time.Second }
