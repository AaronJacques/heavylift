//go:build taktsim

package sched

import "time"

// In a simulated fleet (internal/simfleet) a fallback machine stands in
// within seconds, so its tests needn't wait for it.
func init() { FallbackAfter = 5 * time.Second }
