package coord

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// idleProbe stands in for probing a worker: the machine as an idle box of a
// fixed size, so placement never depends on how busy the machine running
// the tests is.
func idleProbe(_ context.Context, m model.Machine) (model.Machine, error) {
	m.OS, m.Arch = workerOS(), runtime.GOARCH
	m.Cores, m.MemTotalMB, m.MemAvailMB = 8, 16384, 16000
	m.CPUUsePct, m.MemPSI = 0, 0
	m.Features = []string{workerOS(), "amd64"}
	return m, nil
}

// joinWith dials c's link as name with tok, as the line takt join-command
// printed would, and returns once the worker connected.
func joinWith(t *testing.T, c *Coordinator, name, tok string) {
	t.Helper()
	port := serveLink(t, c)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := link.WorkerConfig{URL: "https://127.0.0.1:" + port, Token: tok, Pin: c.linkPin, Name: name}
	hello := link.Hello{Machine: name, Version: model.BuildVersion, OS: runtime.GOOS, Arch: runtime.GOARCH}
	go func() { _ = link.Serve(ctx, cfg, hello, link.Handler(testWorkerCalls(name)), func(string, ...any) {}) }()
	waitFor(t, name+" to connect", 30*time.Second, func() bool {
		m, ok, _ := c.store.GetMachine(name)
		return ok && m.Online && c.hub.Connected(name)
	})
}

// A new cloud machine took a fleet job before anyone could stop using it:
// takt machine set <name> --jobs off said "no machine named" until it had
// connected. Joined with --not-used, it is recorded not used in the very
// write that first records it, and a queued fleet job never lands there.
func TestAMachineJoinsNotUsed(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.probeFn = idleProbe
	serveLink(t, c)
	c.StartLoops()

	queued, err := c.Submit(model.Job{Command: "true", Kind: "fleet job", Detached: true, Needs: model.Needs{Cores: 1, MemMB: 256}})
	if err != nil {
		t.Fatal(err)
	}
	lines, tok, err := c.joinLine(JoinOptions{NotUsed: true})
	if err != nil || !strings.Contains(lines.Sh, tok) {
		t.Fatalf("join line: %+v %v", lines, err)
	}

	// Every state the machine is ever seen in, from before it joins.
	var mu sync.Mutex
	var seen []model.Machine
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if m, ok, _ := c.store.GetMachine("fresh-box"); ok {
				mu.Lock()
				seen = append(seen, m)
				mu.Unlock()
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	joinWith(t, c, "fresh-box", tok)
	time.Sleep(300 * time.Millisecond) // several scheduler ticks
	close(stop)
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 {
		t.Fatal("never saw fresh-box")
	}
	for _, m := range seen {
		if !m.Paused() {
			t.Fatalf("fresh-box was seen in use: %+v", m)
		}
	}
	if j, _, _ := c.store.GetJob(queued.ID); j.State != model.StateQueued || j.Machine != "" {
		t.Fatalf("a fleet job landed on the machine that joined not used: %+v", j)
	}

	// Applied once: used again, a reconnect keeps it in use.
	if _, err := c.StopUsing("fresh-box", false); err != nil {
		t.Fatal(err)
	}
	c.linkConnected("fresh-box", link.Hello{Machine: "fresh-box", OS: runtime.GOOS, Arch: runtime.GOARCH, Version: model.BuildVersion})
	if m, _, _ := c.store.GetMachine("fresh-box"); m.Paused() {
		t.Fatal("a reconnect stopped using it again")
	}
}

// A machine that the fleet already knows, joined again with its jobs off, runs
// none either: what the link writes of a machine it knows changes none of its
// settings, so the join line's goes in by itself.
func TestAKnownMachineJoinsNotUsed(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.probeFn = idleProbe
	serveLink(t, c)
	if err := c.AddMachine(model.Machine{Name: "old-box", OS: "linux", Arch: "amd64", Cores: 8, MemTotalMB: 16384, Features: []string{"linux", "amd64"}}); err != nil {
		t.Fatal(err)
	}
	c.StartLoops()
	_, tok, err := c.joinLine(JoinOptions{NotUsed: true})
	if err != nil {
		t.Fatal(err)
	}
	joinWith(t, c, "old-box", tok)
	queued, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // several scheduler ticks
	if m, _, _ := c.store.GetMachine("old-box"); !m.Online || !m.Paused() {
		t.Fatalf("online %v, jobs off %v", m.Online, m.Paused())
	}
	if j, _, _ := c.store.GetJob(queued.ID); j.State != model.StateQueued || j.Machine != "" {
		t.Fatalf("a fleet job landed on it: %+v", j)
	}
}

// Someone turns jobs off, or on again, just as the machine connects. Its
// link's write of the record it read before put back what was there: jobs
// went to a machine someone had just stopped, or never to one in use again.
func TestJobsOffWinsOverAConnectingLink(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.probeFn = idleProbe
	if err := c.AddMachine(model.Machine{Name: "win-pc", OS: "windows", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	for i := range 200 {
		off := i%2 == 0
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.linkConnected("win-pc", link.Hello{Machine: "win-pc", OS: "windows", Arch: "amd64", Version: model.BuildVersion})
		}()
		if _, err := c.StopUsing("win-pc", off); err != nil {
			t.Fatal(err)
		}
		if err := c.SetInteractive("win-pc", off, "a test"); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if m, _, _ := c.store.GetMachine("win-pc"); m.Paused() != off || m.InteractiveMode() != off {
			t.Fatalf("round %d: jobs off %v and Interactive mode %v, someone set both to %v", i, m.Paused(), m.InteractiveMode(), off)
		}
	}
}

// takt join-command --host puts the address a tunnel or a tailnet reaches
// the coordinator at first: the line fetches the installer from it, and the
// worker tries it first.
func TestJoinLineWithAHostFirst(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	port := serveLink(t, c)
	t.Setenv("TAKT_LINK_HOSTS", "workstation.local,192.168.1.20")

	lines, _, err := c.joinLine(JoinOptions{Host: "100.64.0.7"})
	if err != nil || !strings.Contains(lines.Sh, "https://100.64.0.7:"+port+"/install") || !strings.Contains(lines.PowerShell, "https://100.64.0.7:"+port+"/install.ps1") {
		t.Fatalf("host without a port: %+v %v", lines, err)
	}
	if lines, _, _ := c.joinLine(JoinOptions{Host: "tunnel.example:443"}); !strings.Contains(lines.Sh, "https://tunnel.example:443/install") {
		t.Fatalf("host with a port: %s", lines.Sh)
	}
	if lines, _, _ := c.joinLine(JoinOptions{}); !strings.Contains(lines.Sh, "https://workstation.local:"+port+"/install") {
		t.Fatalf("no host: %s", lines.Sh)
	}
	if _, _, err := c.joinLine(JoinOptions{Host: "evil' | sh"}); err == nil || !strings.Contains(err.Error(), "--host") {
		t.Fatalf("a host that isn't one: %v", err)
	}
	if hosts := joinHosts(JoinOptions{Host: "100.64.0.7"}); strings.Join(hosts, ",") != "100.64.0.7,workstation.local,192.168.1.20" {
		t.Fatalf("hosts %v", hosts)
	}
}

// A fresh Linux server resolves no .local name (no avahi, no mDNS in
// resolved), so the line a person pastes leads with an IP address, the
// LAN's before the tailnet's; the name stays among the addresses the worker
// tries.
func TestJoinLineLeadsWithAnAddress(t *testing.T) {
	for _, c := range []struct{ hosts, want string }{
		{"vma.local,10.10.0.1,192.168.1.5,vma.tail1234.ts.net,100.101.102.103", "10.10.0.1"},
		{"vma.local,vma.tail1234.ts.net,100.101.102.103", "100.101.102.103"},
		{"vma.local,[fd00::5]", "[fd00::5]"},
		{"vma.local", "vma.local"},
	} {
		if got := firstAddress(strings.Split(c.hosts, ",")); got != c.want {
			t.Errorf("%s: %s, want %s", c.hosts, got, c.want)
		}
	}
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	port := serveLink(t, c)
	t.Setenv("TAKT_LINK_HOSTS", "")
	t.Setenv("TAKT_LINK_HOST", "")
	hosts := linkHosts()
	want := firstAddress(hosts)
	lines, _, err := c.joinLine(JoinOptions{})
	if err != nil || !strings.Contains(lines.Sh, "https://"+net.JoinHostPort(strings.Trim(want, "[]"), port)+"/install ") {
		t.Fatalf("line %q, want %s first among %v: %v", lines.Sh, want, hosts, err)
	}
	got := joinHosts(JoinOptions{})
	if got[0] != want || len(got) != len(hosts) {
		t.Fatalf("hosts %v, want %s first and all of %v", got, want, hosts)
	}
}

// An older coordinator ignores --not-used and --host: its line would join a
// machine that takes fleet jobs at once, so the client refuses it.
func TestJoinOptionsNeedACoordinatorThatKnowsThem(t *testing.T) {
	dir := socketDir(t)
	ln, err := net.Listen("unix", SocketPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Takt-Version", model.BuildVersion)
		_ = json.NewEncoder(w).Encode(map[string]any{"line": "curl … | sh -s -- --token tkj_x", "hosts": []string{"workstation.local"}})
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	cl := NewClient(dir)
	ctx := context.Background()
	if _, _, err := cl.JoinCommand(ctx, JoinOptions{}); err != nil {
		t.Fatalf("a plain line from an older coordinator: %v", err)
	}
	for _, opts := range []JoinOptions{{NotUsed: true}, {Host: "100.64.0.7"}} {
		if _, _, err := cl.JoinCommand(ctx, opts); err == nil || !strings.Contains(err.Error(), "update it") {
			t.Fatalf("%+v from an older coordinator: %v", opts, err)
		}
	}
}
