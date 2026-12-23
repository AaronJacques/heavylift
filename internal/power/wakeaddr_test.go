//go:build !taktsim

package power

import "testing"

func TestWakeUsesPortNine(t *testing.T) {
	t.Setenv("TAKT_SIM_WAKE", "127.0.0.1:4000") // means nothing outside a test fleet
	for addr, want := range map[string]string{"192.0.2.255": "192.0.2.255:9", "255.255.255.255": "255.255.255.255:9"} {
		if got, err := wakeAddr(addr); err != nil || got != want {
			t.Errorf("wakeAddr(%s) = %q, %v, want %s", addr, got, err, want)
		}
	}
}
