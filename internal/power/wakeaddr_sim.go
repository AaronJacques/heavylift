//go:build taktsim

package power

import (
	"fmt"
	"net/netip"
	"os"
)

// wakeAddr sends every magic packet to the test fleet's sink
// (internal/simfleet), and refuses when there is none on this machine: a
// simulated fleet never wakes a real one.
func wakeAddr(string) (string, error) {
	sink := os.Getenv("TAKT_SIM_WAKE")
	if a, err := netip.ParseAddrPort(sink); err != nil || !a.Addr().IsLoopback() {
		return "", fmt.Errorf("TAKT_SIM_WAKE is %q, not a loopback address and port", sink)
	}
	return sink, nil
}
