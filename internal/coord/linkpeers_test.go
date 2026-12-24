package coord

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/link"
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

// So is the dashboard's.
func TestServeWebRetriesABusyPort(t *testing.T) {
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
	go func() { ended <- c.ServeWeb(ctx, busy.Addr().String()) }()
	defer func() { cancel(); <-ended; linkRetry = was }()

	problem := func() string {
		st, err := c.Status()
		if err != nil {
			t.Fatal(err)
		}
		return st.WebProblem
	}
	waitFor(t, "word of the busy port in status", 20*time.Second, func() bool { return strings.Contains(problem(), busy.Addr().String()) })
	busy.Close()
	waitFor(t, "the dashboard", 20*time.Second, func() bool {
		resp, err := http.Get("http://" + busy.Addr().String() + "/")
		if err == nil {
			resp.Body.Close()
		}
		return err == nil && resp.StatusCode == http.StatusOK
	})
	if p := problem(); p != "" {
		t.Errorf("status still says %q", p)
	}
	if err := c.ServeWeb(ctx, "127.0.0.1:nope"); err == nil {
		t.Error("127.0.0.1:nope was tried for ever")
	}
}

// Each worker that links up hears where the coordinator is reached now.
func TestTheCoordinatorTellsItsAddresses(t *testing.T) {
	t.Setenv("TAKT_LINK_HOSTS", "192.168.1.77,100.101.102.103")
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	port := serveLink(t, c)
	waitFor(t, "its addresses", 20*time.Second, func() bool { return c.currentURLs() != nil })
	tok, err := c.tokens.mintToken(joinToken{For: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	told := make(chan []string, 1)
	cfg := link.WorkerConfig{URL: "https://127.0.0.1:" + port, Token: tok, Pin: c.linkPin, Name: "laptop",
		OnAddresses: func(_ string, at []string) []string { told <- at; return nil }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = link.Serve(ctx, cfg, link.Hello{Machine: "laptop"}, http.NotFoundHandler(), t.Logf) }()
	select {
	case got := <-told:
		if want := []string{"https://192.168.1.77:" + port, "https://100.101.102.103:" + port}; !slices.Equal(got, want) {
			t.Errorf("told %v, want %v", got, want)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("told nothing")
	}
}

// The coordinator's account on a Mac has no tailscale on its PATH. The
// address is on an interface, and the app's CLI knows the name; where it
// doesn't answer, the address is enough.
func TestTailnetAddressWithoutItsCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the app's CLI is a shell script here")
	}
	const ip = "100.101.102.103"
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	app := filepath.Join(bin, "Tailscale")
	script := "#!/bin/sh\n[ \"$TAILSCALE_BE_CLI\" = 1 ] || exit 1\necho '{\"BackendState\":\"Running\",\"Self\":{\"DNSName\":\"coordinator.tail1234.ts.net.\",\"TailscaleIPs\":[\"" + ip + "\"]}}'\n"
	if err := os.WriteFile(app, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what, app string
		ips, want []string
	}{
		{"the app knows the name", app, []string{ip}, []string{"coordinator.tail1234.ts.net", ip}},
		{"no app either", filepath.Join(bin, "none"), []string{ip}, []string{ip}},
		{"Tailscale is off", app, nil, nil}, // the app isn't asked, which might start it
	} {
		if got := tailnetHosts(c.ips, c.app); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.what, got, c.want)
		}
	}
}

// Where no CLI answers, a worker still hears of the tailnet address that an
// interface has. A container's bridge is no tailnet.
func TestATailnetInterfaceIsAnAddress(t *testing.T) {
	was := upAddrs
	defer func() { upAddrs = was }()
	addr := func(cidr string) []net.Addr {
		ip, n, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		return []net.Addr{&net.IPNet{IP: ip, Mask: n.Mask}}
	}
	upAddrs = func() map[string][]net.Addr {
		return map[string][]net.Addr{"en0": addr("192.168.1.10/24"), "utun4": addr("100.101.102.103/32"), "docker0": addr("100.64.9.1/24")}
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("TAKT_LINK_HOSTS", "")
	t.Setenv("TAKT_LINK_HOST", "")
	hosts := linkHosts()
	if !slices.Contains(hosts, "100.101.102.103") || slices.Contains(hosts, "100.64.9.1") {
		t.Errorf("reached at %v", hosts)
	}
}

// hungTailscale puts a tailscale on the PATH as its app installs it on a
// Mac, a shell script without exec, while the app hangs: what the script
// started holds its output open. It returns that program's pid, once it runs.
func hungTailscale(t *testing.T, wait time.Duration) (pid func() int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the CLI is a shell script here")
	}
	was := tailscaleWait
	tailscaleWait = wait
	t.Cleanup(func() { tailscaleWait = was })
	bin := t.TempDir()
	pidFile := filepath.Join(bin, "pid")
	script := "#!/bin/sh\n/bin/sleep 60 &\necho $! >'" + pidFile + "'\nwait\necho '{}'\n"
	if err := os.WriteFile(filepath.Join(bin, "tailscale"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return func() (pid int) {
		waitFor(t, "the CLI", 20*time.Second, func() bool {
			raw, _ := os.ReadFile(pidFile)
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			return pid > 0
		})
		return pid
	}
}

// A worker links up while the coordinator still waits for Tailscale.
func TestNoWorkerWaitsForTailscale(t *testing.T) {
	pid := hungTailscale(t, time.Minute)
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	linkWorker(t, c, "win-pc", false)
	if urls := c.currentURLs(); urls != nil {
		t.Errorf("Tailscale hadn't answered, and the coordinator is at %v", urls)
	}
	if p, err := os.FindProcess(pid()); err == nil {
		_ = p.Kill()
	}
	waitFor(t, "the coordinator's addresses", 20*time.Second, func() bool { return c.currentURLs() != nil })
}

// The coordinator gives up on a CLI that hangs, and leaves nothing of it
// behind: it asks again every minute.
func TestAHungTailscaleIsEnded(t *testing.T) {
	pid := hungTailscale(t, time.Second)
	started := time.Now()
	tailnetHosts(nil, "")
	if took := time.Since(started); took > 20*time.Second {
		t.Errorf("it waited %s", took)
	}
	waitFor(t, "the end of what the script started", 20*time.Second, func() bool { return !processAlive(pid()) })
}
