package simfleet

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
)

// NetMode is what a machine's network does.
type NetMode int

const (
	Up   NetMode = iota // it works
	Cut                 // every connection is reset, and new ones too
	Hole                // connections stay open and nothing comes through
)

// Proxy is one machine's network: its worker and its command line reach the
// coordinator only through it.
type Proxy struct {
	ln     net.Listener
	target string
	sent   atomic.Int64 // the bytes that went from the machine to the coordinator

	mu    sync.Mutex
	moved *sync.Cond // the mode or a connection's state changed
	mode  NetMode
	conns map[*proxied]bool
}

// proxied is one connection through the proxy: the machine's end, and the
// coordinator's once dialed.
type proxied struct {
	near, far *net.TCPConn
	gone      bool
}

// NewProxy listens on a free loopback port and forwards to target.
func NewProxy(target string) (*Proxy, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &Proxy{ln: ln, target: target, conns: map[*proxied]bool{}}
	p.moved = sync.NewCond(&p.mu)
	go p.serve()
	return p, nil
}

// Addr is where the machine finds the coordinator.
func (p *Proxy) Addr() string { return p.ln.Addr().String() }

// Set changes what the network does, for the open connections too.
func (p *Proxy) Set(mode NetMode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = mode
	if mode == Cut {
		p.resetLocked()
	}
	p.moved.Broadcast()
}

// Close resets every connection and stops listening.
func (p *Proxy) Close() {
	p.ln.Close()
	p.Set(Cut)
}

func (p *Proxy) resetLocked() {
	for c := range p.conns {
		c.gone = true
		reset(c.near)
		if c.far != nil {
			reset(c.far)
		}
		delete(p.conns, c)
	}
}

// reset closes c with a RST, as a network that lost its state does.
func reset(c *net.TCPConn) {
	_ = c.SetLinger(0)
	_ = c.Close()
}

func (p *Proxy) serve() {
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		c := &proxied{near: conn.(*net.TCPConn)}
		p.mu.Lock()
		if p.mode == Cut {
			reset(c.near)
		} else {
			p.conns[c] = true
			go p.carry(c)
		}
		p.mu.Unlock()
	}
}

// carry forwards c both ways until both ends are done with it.
func (p *Proxy) carry(c *proxied) {
	defer p.drop(c)
	if !p.waitUp(c) {
		return
	}
	far, err := net.Dial("tcp4", p.target)
	if err != nil {
		return
	}
	p.mu.Lock()
	if c.gone {
		p.mu.Unlock()
		far.Close()
		return
	}
	c.far = far.(*net.TCPConn)
	p.mu.Unlock()
	var both sync.WaitGroup
	both.Go(func() { p.pump(c, c.far, c.near, &p.sent) })
	both.Go(func() { p.pump(c, c.near, c.far, new(atomic.Int64)) })
	both.Wait()
}

// pump forwards src to dst. In a hole it holds what it read, and src's end
// too, until the network is back. passed counts the bytes.
func (p *Proxy) pump(c *proxied, dst, src *net.TCPConn, passed *atomic.Int64) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if !p.waitUp(c) {
			return
		}
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				err = werr
			}
			passed.Add(int64(n))
		}
		if err == io.EOF {
			_ = dst.CloseWrite()
			return
		}
		if err != nil {
			p.drop(c)
			return
		}
	}
}

// waitUp waits out a hole; false means c was reset meanwhile.
func (p *Proxy) waitUp(c *proxied) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.mode != Up && !c.gone {
		p.moved.Wait()
	}
	return !c.gone
}

func (p *Proxy) drop(c *proxied) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c.gone = true
	_ = c.near.Close()
	if c.far != nil {
		_ = c.far.Close()
	}
	delete(p.conns, c)
	p.moved.Broadcast()
}
