//go:build taktsim

package power

import (
	"bytes"
	"net"
	"testing"
	"time"
)

// Under the test fleet's tag every packet goes to the fleet's sink, the one
// for the whole network too.
func TestSimWakeGoesToTheSink(t *testing.T) {
	sink, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	t.Setenv("TAKT_SIM_WAKE", sink.LocalAddr().String())
	const mac = "02:00:00:00:00:01"
	if err := Wake(mac, "192.0.2.255", "255.255.255.255"); err != nil {
		t.Fatal(err)
	}
	want, _ := MagicPacket(mac)
	buf := make([]byte, 200)
	for i := range 2 {
		_ = sink.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, _, err := sink.ReadFrom(buf)
		if err != nil || !bytes.Equal(buf[:n], want) {
			t.Fatalf("packet %d: %x, %v", i, buf[:n], err)
		}
	}
}

// Without a sink on this machine nothing is sent: a simulated coordinator
// never wakes a real machine.
func TestSimWakeRefusesWithoutASink(t *testing.T) {
	for _, sink := range []string{"", "127.0.0.1", "255.255.255.255:9", "192.0.2.1:9", "localhost:9"} {
		t.Setenv("TAKT_SIM_WAKE", sink)
		if addr, err := wakeAddr("127.0.0.1"); err == nil {
			t.Errorf("sink %q: would send to %s", sink, addr)
		}
		if err := Wake("02:00:00:00:00:01", "127.0.0.1"); err == nil {
			t.Errorf("sink %q: Wake said it sent the packet", sink)
		}
	}
}
