package simfleet

import (
	"net"
	"testing"
	"time"

	"takt.now/takt/internal/power"
)

func TestSinkCountsWakesNotPackets(t *testing.T) {
	woken := make(chan string, 10)
	s, err := NewSink(func(mac string) { woken <- mac })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	conn, err := net.Dial("udp4", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	first, _ := power.MagicPacket("02:00:00:00:00:01")
	second, _ := power.MagicPacket("02:00:00:00:00:02")
	broken := append([]byte(nil), first...)
	broken[50]++
	// Each wake is sent twice; what isn't a magic packet wakes nothing.
	for _, pkt := range [][]byte{[]byte("hello"), broken, first[:101], first, first, second, second} {
		if _, err := conn.Write(pkt); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"02:00:00:00:00:01", "02:00:00:00:00:02"} {
		select {
		case got := <-woken:
			if got != want {
				t.Fatalf("woke %s, want %s", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("nothing woke %s", want)
		}
	}
	time.Sleep(50 * time.Millisecond) // the second one's copy
	if got := s.Wakes(); len(got) != 2 || len(woken) != 0 {
		t.Fatalf("%d wakes, %d more to come, want 2 and none: %v", len(got), len(woken), got)
	}
}
