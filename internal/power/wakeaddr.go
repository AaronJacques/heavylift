//go:build !taktsim

package power

import "net"

// wakeAddr is where a magic packet for addr goes: UDP port 9.
func wakeAddr(addr string) (string, error) { return net.JoinHostPort(addr, "9"), nil }
