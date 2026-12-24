package coord

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"takt.now/takt/internal/link"
)

// The coordinator's port is for the fleet's machines. They come with a token
// over TLS pinned to its key, and that is what keeps others out. Where it
// needs to serve the local network and the tailnet only (LinkPeersLocal),
// an address from anywhere else is turned away before that, so a router
// that forwards the port by mistake costs no TLS handshake.

const (
	LinkPeersAny   = "any"
	LinkPeersLocal = "local"
)

// linkListener is how the coordinator listens for its workers. c.mu guards
// problem.
type linkListener struct {
	localOnly bool
	problem   string // why nobody can dial in now, "" when they can

	urls atomic.Pointer[[]string] // as last looked up: keepURLs
}

// LimitLinkPeers sets who may dial in, before ServeLink.
func (c *Coordinator) LimitLinkPeers(who string) error {
	switch who {
	case LinkPeersAny, LinkPeersLocal:
		c.linkIn.localOnly = who == LinkPeersLocal
		return nil
	}
	return fmt.Errorf("--link-peers is any or local, not %q", who)
}

// linkRetry is how long the coordinator waits for a busy port; tests shorten
// it.
var linkRetry = 5 * time.Second

// listenLink listens on addr for the workers.
func (c *Coordinator) listenLink(ctx context.Context, addr string) (net.Listener, error) {
	ln, err := c.listen(ctx, addr, [2]string{"workers can dial in", "workers can't dial in"}, &c.linkIn.problem)
	if ln != nil && c.linkIn.localOnly {
		ln = &localListener{Listener: ln, own: ownPrefixes, said: map[netip.Addr]time.Time{}}
	}
	return ln, err
}

// listen listens on addr. A port that is taken, as by a coordinator that is
// still stopping, or an address this machine doesn't have yet, is tried
// again until ctx ends: giving up would leave the fleet without a
// coordinator, or without its dashboard, while this one runs. It returns no
// listener then. problem, which c.mu guards, is why it doesn't listen yet, and
// say what the log calls it once it does and until then.
func (c *Coordinator) listen(ctx context.Context, addr string, say [2]string, problem *string) (net.Listener, error) {
	for {
		ln, err := net.Listen("tcp", addr)
		var refused *os.SyscallError
		if err != nil && !errors.As(err, &refused) {
			return nil, err // no address at all
		}
		now := ""
		if err != nil {
			now = err.Error()
		}
		c.mu.Lock()
		said := *problem
		*problem = now
		c.mu.Unlock()
		if err == nil {
			if said != "" {
				fmt.Fprintf(os.Stderr, "takt: %s on %s now\n", say[0], addr)
			}
			return ln, nil
		}
		if now != said {
			fmt.Fprintf(os.Stderr, "takt: %s on %s (%v); trying again every %s\n", say[1], addr, err, linkRetry)
		}
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(linkRetry):
		}
	}
}

func (c *Coordinator) webProblemNow() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.webProblem
}

func (c *Coordinator) linkProblem() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.linkIn.problem
}

// localListener lets in connections from this machine's networks and closes
// the rest unread.
type localListener struct {
	net.Listener
	own    func() []netip.Prefix // this machine's IPv6 networks
	ownNow []netip.Prefix
	ownAt  time.Time
	said   map[netip.Addr]time.Time // who was turned away lately, and logged
}

func (l *localListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		from, err := netip.ParseAddrPort(conn.RemoteAddr().String())
		ip := from.Addr().Unmap().WithZone("")
		if err == nil && localPeer(ip, l.networks) {
			return conn, nil
		}
		if l.worthSaying(ip, time.Now()) {
			fmt.Fprintf(os.Stderr, "takt: turned away %s, which is on neither this network nor the tailnet (--link-peers local)\n", ip)
		}
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0) // nothing of it stays, however many come
		}
		_ = conn.Close()
	}
}

// networks are l.own, asked at most every 30 seconds. Only Accept calls it,
// one connection at a time.
func (l *localListener) networks() []netip.Prefix {
	if now := time.Now(); l.ownAt.IsZero() || now.Sub(l.ownAt) >= 30*time.Second {
		l.ownNow, l.ownAt = l.own(), now
	}
	return l.ownNow
}

// worthSaying is true once a minute for an address, and for at most 100 of
// them, so a scan fills neither the log nor the memory.
func (l *localListener) worthSaying(ip netip.Addr, now time.Time) bool {
	if at, ok := l.said[ip]; ok && now.Sub(at) < time.Minute {
		return false
	}
	maps.DeleteFunc(l.said, func(_ netip.Addr, at time.Time) bool { return now.Sub(at) >= time.Minute })
	if len(l.said) >= 100 {
		return false
	}
	l.said[ip] = now
	return true
}

// localPeer says whether ip, unmapped and without a zone, is on this
// machine, its network or its tailnet, whose IPv6 addresses are unique local
// ones (fd7a:115c:a1e0::/48), as IsPrivate has it. A home's machines have
// public IPv6 addresses too, so those in one of own's networks count.
func localPeer(ip netip.Addr, own func() []netip.Prefix) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || link.Tailnet4.Contains(ip) {
		return true
	}
	if ip.Is6() {
		for _, p := range own() {
			if p.Contains(ip) {
				return true
			}
		}
	}
	return false
}

// ownPrefixes are the /64s of this machine's public IPv6 addresses.
func ownPrefixes() []netip.Prefix {
	addrs, _ := net.InterfaceAddrs()
	var out []netip.Prefix
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err == nil && p.Addr().Is6() && p.Addr().IsGlobalUnicast() && !p.Addr().IsPrivate() {
			out = append(out, netip.PrefixFrom(p.Addr(), 64).Masked())
		}
	}
	return out
}

// macTailscale is the CLI in Tailscale's app on a Mac, which puts none on
// the PATH.
const macTailscale = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"

// tailscaleWait is how long Tailscale's CLI may take; tests shorten it.
var tailscaleWait = 3 * time.Second

// tailnetHosts are this machine's name and IPv4 address in its tailnet, as
// Tailscale's CLI has them, and ips, the tailnet addresses its interfaces
// have: a service account may find no CLI, or one that doesn't answer it.
// app is the CLI to ask when the PATH has none, and Tailscale runs.
func tailnetHosts(ips []string, app string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), tailscaleWait)
	defer cancel()
	status := func(cli string, env ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, cli, "status", "--json")
		cmd.Env = append(os.Environ(), env...)
		// The app installs its CLI as a shell script. What that started ends
		// with it, and doesn't hold its output open.
		killWithGroup(cmd)
		cmd.WaitDelay = tailscaleWait / 3
		return cmd.Output()
	}
	out, err := status("tailscale")
	if err != nil && len(ips) > 0 {
		out, _ = status(app, "TAILSCALE_BE_CLI=1") // never its window
	}
	return splitHosts(strings.Join(append(parseTailscaleStatus(out), ips...), ","))
}

// upAddrs are the addresses of this machine's interfaces that are up, by the
// interface's name; tests replace it.
var upAddrs = func() map[string][]net.Addr {
	ifaces, _ := net.Interfaces()
	out := map[string][]net.Addr{}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp != 0 {
			out[ifc.Name], _ = ifc.Addrs()
		}
	}
	return out
}

// tailnetIPv4s are the tailnet addresses of this machine's interfaces.
func tailnetIPv4s() []string {
	var out []string
	for name, addrs := range upAddrs() {
		if virtualInterface(name) && !strings.HasPrefix(name, "tailscale") {
			continue
		}
		for _, a := range addrs {
			if p, err := netip.ParsePrefix(a.String()); err == nil && link.Tailnet4.Contains(p.Addr()) {
				out = append(out, p.Addr().String())
			}
		}
	}
	slices.Sort(out)
	return out
}

// urlsEvery is how often keepURLs looks again.
const urlsEvery = time.Minute

// keepURLs looks up where the coordinator is reached, now and every minute
// until ctx ends, for the workers that link up (currentURLs). Tailscale's CLI
// may take its time or hang, and no worker waits for that.
func (c *Coordinator) keepURLs(ctx context.Context) {
	for {
		urls := c.linkURLs("")
		c.linkIn.urls.Store(&urls)
		select {
		case <-ctx.Done():
			return
		case <-time.After(urlsEvery):
		}
	}
}

// currentURLs are linkURLs as last looked up, none before the first time: a
// worker told nothing keeps what it knows, and is told when it next links up.
func (c *Coordinator) currentURLs() []string {
	if urls := c.linkIn.urls.Load(); urls != nil {
		return *urls
	}
	return nil
}
