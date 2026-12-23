//go:build taktsim

package link

import "time"

// A simulated fleet (internal/simfleet) notices a machine that went to
// sleep or lost its power in seconds, so its tests needn't wait for it.
func init() {
	PingEvery, PingTimeout = time.Second, 8*time.Second
}
