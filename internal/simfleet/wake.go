package simfleet

import (
	"bytes"
	"net"
	"sync"
	"time"
)

// WakePacket is one wake the coordinator sent.
type WakePacket struct {
	At  time.Time
	MAC string
}

// sameWake is how close together packets for a machine are one wake: each
// goes to the machine's subnet and to the whole network at once, and again
// only 15 seconds later.
const sameWake = time.Second

// Sink catches the wake packets that would go out on the network.
type Sink struct {
	conn   net.PacketConn
	onWake func(mac string)

	mu    sync.Mutex
	last  map[string]time.Time
	wakes []WakePacket
}

// NewSink listens on a free loopback port and calls onWake for each wake.
func NewSink(onWake func(mac string)) (*Sink, error) {
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Sink{conn: conn, onWake: onWake, last: map[string]time.Time{}}
	go s.serve()
	return s, nil
}

// Addr is what TAKT_SIM_WAKE is set to.
func (s *Sink) Addr() string { return s.conn.LocalAddr().String() }

// Close stops listening.
func (s *Sink) Close() { s.conn.Close() }

// Wakes are the wakes caught so far, oldest first.
func (s *Sink) Wakes() []WakePacket {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]WakePacket(nil), s.wakes...)
}

func (s *Sink) serve() {
	buf := make([]byte, 1500)
	for {
		n, _, err := s.conn.ReadFrom(buf)
		if err != nil {
			return
		}
		mac, ok := magicMAC(buf[:n])
		if !ok {
			continue
		}
		now := time.Now()
		s.mu.Lock()
		repeat := now.Sub(s.last[mac]) < sameWake
		s.last[mac] = now
		if !repeat {
			s.wakes = append(s.wakes, WakePacket{At: now, MAC: mac})
		}
		s.mu.Unlock()
		if !repeat && s.onWake != nil {
			s.onWake(mac)
		}
	}
}

// magicMAC is the address a magic packet wakes: six 0xff bytes, then the
// address sixteen times, and nothing else.
func magicMAC(pkt []byte) (string, bool) {
	if len(pkt) != 102 || !bytes.Equal(pkt[:6], bytes.Repeat([]byte{0xff}, 6)) {
		return "", false
	}
	mac := pkt[6:12]
	if !bytes.Equal(pkt[6:], bytes.Repeat(mac, 16)) {
		return "", false
	}
	return net.HardwareAddr(mac).String(), true
}
