package simfleet

import (
	"bufio"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// echoServer answers each line with the same line.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().String()
}

func testProxy(t *testing.T) *Proxy {
	t.Helper()
	p, err := NewProxy(echoServer(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// line sends s on c and reads the answer, waiting no longer than within.
func line(c net.Conn, s string, within time.Duration) (string, error) {
	_ = c.SetDeadline(time.Now().Add(within))
	if _, err := io.WriteString(c, s+"\n"); err != nil {
		return "", err
	}
	got, err := bufio.NewReader(c).ReadString('\n')
	return got, err
}

func dialProxy(t *testing.T, p *Proxy) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp4", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func timedOut(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func TestProxyCutResetsAndRestores(t *testing.T) {
	p := testProxy(t)
	c := dialProxy(t, p)
	if got, err := line(c, "one", 10*time.Second); got != "one\n" {
		t.Fatalf("up: %q, %v", got, err)
	}
	p.Set(Cut)
	if _, err := line(c, "two", 10*time.Second); err == nil || timedOut(err) {
		t.Fatalf("an open connection outlived the cut: %v", err)
	}
	// A new one is turned away at once, whether at the dial or after it.
	if fresh, err := net.Dial("tcp4", p.Addr()); err == nil {
		defer fresh.Close()
		if _, err := line(fresh, "three", 10*time.Second); err == nil || timedOut(err) {
			t.Fatalf("a new connection got through the cut: %v", err)
		}
	}
	p.Set(Up)
	if got, err := line(dialProxy(t, p), "four", 10*time.Second); got != "four\n" {
		t.Fatalf("restored: %q, %v", got, err)
	}
}

func TestProxyHoleKeepsConnections(t *testing.T) {
	p := testProxy(t)
	c := dialProxy(t, p)
	if got, err := line(c, "one", 10*time.Second); got != "one\n" {
		t.Fatalf("up: %q, %v", got, err)
	}
	p.Set(Hole)
	if got, err := line(c, "two", 300*time.Millisecond); !timedOut(err) {
		t.Fatalf("in the hole: %q, %v, want silence", got, err)
	}
	fresh := dialProxy(t, p)
	if got, err := line(fresh, "three", 300*time.Millisecond); !timedOut(err) {
		t.Fatalf("a new connection in the hole: %q, %v, want silence", got, err)
	}
	p.Set(Up)
	// What was sent into the hole arrives, as TCP sends it again.
	for c, want := range map[net.Conn]string{c: "two\n", fresh: "three\n"} {
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if got, err := bufio.NewReader(c).ReadString('\n'); got != want {
			t.Fatalf("after the hole: %q, %v, want %q", got, err, want)
		}
	}
	// A hole can end in a cut.
	p.Set(Hole)
	p.Set(Cut)
	if _, err := line(c, "four", 10*time.Second); err == nil || timedOut(err) {
		t.Fatalf("a connection outlived the hole and the cut: %v", err)
	}
}
