package coord

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// With --link-peers local the port answers the local network and the
// tailnet, over IPv4 and IPv6, and nobody else.
func TestLinkPeers(t *testing.T) {
	own := func() []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix("2001:db8:1:2::/64")} }
	for ip, want := range map[string]bool{
		"127.0.0.1": true, "::1": true,
		"192.168.1.20": true, "10.1.2.3": true, "172.16.0.9": true, "172.31.255.1": true, "169.254.7.7": true,
		"100.64.0.1": true, "100.127.255.254": true, "fd7a:115c:a1e0::1": true, "fd7a:115c:a1e0:ab12::9": true,
		"fd12:3456::1": true, "fe80::1%en0": true, "2001:db8:1:2::9": true,
		"::ffff:192.168.1.20": true,

		"8.8.8.8": false, "100.63.255.255": false, "100.128.0.1": false, "172.32.0.1": false, "192.169.0.1": false,
		"2001:db8:1:3::9": false, "2606:4700::1111": false, "::ffff:8.8.8.8": false, "0.0.0.0": false, "224.0.0.1": false, "::": false,
	} {
		if got := localPeer(netip.MustParseAddr(ip).Unmap().WithZone(""), own); got != want {
			t.Errorf("%s: let in %v, want %v", ip, got, want)
		}
	}
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.LimitLinkPeers("friends"); err == nil {
		t.Error("--link-peers friends was taken")
	}
	for who, want := range map[string]bool{LinkPeersAny: false, LinkPeersLocal: true} {
		if err := c.LimitLinkPeers(who); err != nil {
			t.Fatal(err)
		}
		ln, err := c.listenLink(context.Background(), "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		if _, got := ln.(*localListener); got != want {
			t.Errorf("--link-peers %s turns others away: %v, want %v", who, got, want)
		}
	}
}

// fakeConn is a connection from an address no test can dial from.
type fakeConn struct {
	net.Conn
	from           string
	read, isClosed bool
}

func (c *fakeConn) RemoteAddr() net.Addr {
	a, _ := net.ResolveTCPAddr("tcp", c.from)
	return a
}
func (c *fakeConn) Read([]byte) (int, error) { c.read = true; return 0, io.EOF }
func (c *fakeConn) Close() error             { c.isClosed = true; return nil }

type fakeListener struct{ conns []*fakeConn }

func (l *fakeListener) Accept() (net.Conn, error) {
	if len(l.conns) == 0 {
		return nil, net.ErrClosed
	}
	c := l.conns[0]
	l.conns = l.conns[1:]
	return c, nil
}
func (l *fakeListener) Close() error   { return nil }
func (l *fakeListener) Addr() net.Addr { return nil }

// Someone else is closed unread, and logged once a minute.
func TestStrangersAreClosedUnread(t *testing.T) {
	stranger, neighbour := &fakeConn{from: "8.8.8.8:4000"}, &fakeConn{from: "192.168.1.20:4000"}
	asked := 0
	l := &localListener{Listener: &fakeListener{conns: []*fakeConn{stranger, {from: "[2606:4700::1]:1"}, {from: "[2606:4700::2]:1"}, neighbour}},
		own: func() []netip.Prefix { asked++; return nil }, said: map[netip.Addr]time.Time{}}
	got, err := l.Accept()
	if err != nil || got != net.Conn(neighbour) {
		t.Fatalf("let in %v, %v", got, err)
	}
	if !stranger.isClosed || stranger.read || neighbour.isClosed {
		t.Errorf("the stranger: closed %v, read %v; the neighbour: closed %v", stranger.isClosed, stranger.read, neighbour.isClosed)
	}
	if asked != 1 {
		t.Errorf("asked for this machine's networks %d times", asked)
	}
	ip, now := netip.MustParseAddr("8.8.4.4"), time.Now()
	if !l.worthSaying(ip, now) || l.worthSaying(ip, now.Add(59*time.Second)) || !l.worthSaying(ip, now.Add(time.Minute)) {
		t.Error("not one line a minute")
	}
	n := 0
	for a := netip.MustParseAddr("8.9.0.0"); a.Less(netip.MustParseAddr("8.9.8.0")); a = a.Next() {
		if l.worthSaying(a, now.Add(2*time.Minute)) {
			n++
		}
	}
	if n > 100 || len(l.said) > 100 {
		t.Errorf("a scan made %d lines and is remembered %d times", n, len(l.said))
	}
}

// A worker on this machine still gets through the filter and TLS.
func TestLocalPeersReachThePort(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.LimitLinkPeers(LinkPeersLocal); err != nil {
		t.Fatal(err)
	}
	linkWorker(t, c, "win-pc", false)
}

// A port that is still taken when the coordinator starts is tried again,
// and status says so until it is free. An address that is none is an error.
func TestServeLinkRetriesABusyPort(t *testing.T) {
	was := linkRetry
	linkRetry = 20 * time.Millisecond
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- c.ServeLink(ctx, busy.Addr().String()) }()
	defer func() { cancel(); <-ended; linkRetry = was }()

	problem := func() string {
		st, err := c.Status()
		if err != nil {
			t.Fatal(err)
		}
		return st.LinkProblem
	}
	waitFor(t, "word of the busy port in status", 20*time.Second, func() bool { return strings.Contains(problem(), busy.Addr().String()) })
	busy.Close()
	waitFor(t, "the port", 20*time.Second, func() bool {
		conn, err := tls.Dial("tcp", busy.Addr().String(), &tls.Config{InsecureSkipVerify: true})
		if err == nil {
			conn.Close()
		}
		return err == nil
	})
	if p := problem(); p != "" {
		t.Errorf("status still says %q", p)
	}
	if err := c.ServeLink(ctx, "127.0.0.1:nope"); err == nil {
		t.Error("127.0.0.1:nope was tried for ever")
	}
}
