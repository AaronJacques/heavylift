package link

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// What the coordinator says replaces what the worker knew, and nothing that
// could cut the worker off: the address in use stays, and so do those of a
// kind the coordinator names none of now.
func TestFreshAddresses(t *testing.T) {
	const (
		name, lan, newLAN = "https://coordinator.local:7743", "https://192.168.1.10:7743", "https://192.168.1.77:7743"
		ts, tsName, own   = "https://100.101.102.103:7743", "https://coordinator.tail1234.ts.net:7743", "https://takt.example.com:7743"
	)
	for _, c := range []struct {
		what              string
		inUse             string
		known, told, want []string
	}{
		{"a new LAN address", ts, []string{name, lan, tsName, ts}, []string{name, newLAN, tsName, ts}, []string{name, newLAN, tsName, ts}},
		{"Tailscale came later", lan, []string{name, lan}, []string{name, lan, ts}, []string{name, lan, ts}},
		{"Tailscale isn't up yet", newLAN, []string{name, lan, tsName, ts}, []string{name, newLAN}, []string{name, newLAN, tsName, ts}},
		{"the LAN isn't up yet", ts, []string{lan, ts}, []string{ts}, []string{ts, lan}},
		{"the address in use isn't named", lan, []string{lan}, []string{newLAN}, []string{newLAN, lan}},
		{"a name of its owner's", lan, []string{own, lan}, []string{lan}, []string{lan, own}},
		{"nothing told", lan, []string{lan, ts}, nil, []string{lan, ts}},
		{"nothing of use told", lan, []string{lan, ts}, []string{"http://192.168.1.9:7743", "https://127.0.0.1:7743", "https://[::1]:7743", "https://localhost:7743", "https://0.0.0.0:7743", "https://u@192.168.1.9", "https://192.168.1.9/x", "x", "", "https://"}, []string{lan, ts}},
		{"IPv6", lan, nil, []string{"https://[fd7a:115c:a1e0::9]:7743", "https://[fd00::9]:7743"}, []string{"https://[fd7a:115c:a1e0::9]:7743", "https://[fd00::9]:7743", lan}},
	} {
		if got := FreshAddresses(c.inUse, c.known, c.told); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.what, got, c.want)
		}
	}
	var many []string
	for i := range 100 {
		many = append(many, "https://10.0.0."+string(rune('0'+i/10))+string(rune('0'+i%10))+".example:7743")
	}
	if got := FreshAddresses(lan, nil, many); len(got) != maxAddresses || got[maxAddresses-1] != lan {
		t.Errorf("of a hundred it keeps %v", got)
	}
}

// hubsAt serves one coordinator at two addresses, and another one at a third.
func hubsAt(t *testing.T, hub *Hub) (urls [3]string, lns [3]net.Listener, pin string) {
	t.Helper()
	cert, pin, err := LoadOrCreateCert(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := LoadOrCreateCert(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(ConnectPath, hub)
	for i, c := range []tls.Certificate{cert, cert, other} {
		ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{c}})
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: mux}
		go srv.Serve(ln)
		t.Cleanup(func() { srv.Close() })
		urls[i], lns[i] = "https://"+ln.Addr().String(), ln
	}
	return urls, lns, pin
}

// A worker that only ever knew one address of its coordinator finds it at
// the one it was told about once the first is gone. An address where someone
// else answers doesn't get its token: the key it pinned stays.
func TestAWorkerLearnsNewAddresses(t *testing.T) {
	const token = "t"
	hub := &Hub{Auth: func(got string, _ Hello) (string, error) { return "w", nil }}
	urls, lns, pin := hubsAt(t, hub)
	hub.Addresses = func() []string { return []string{urls[2], urls[1]} } // the stranger's first
	ups := make(chan string, 4)
	cfg := WorkerConfig{URL: urls[0], Token: token, Pin: pin, Name: "w",
		OnLink:      func(u, _ string) { ups <- u },
		OnAddresses: func(inUse string, told []string) []string { return append(slices.Clone(told), inUse) }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Serve(ctx, cfg, Hello{Machine: "w"}, http.NotFoundHandler(), t.Logf)
	next := func() string {
		select {
		case u := <-ups:
			return u
		case <-time.After(30 * time.Second):
			t.Fatal("the worker didn't come back")
			return ""
		}
	}
	if u := next(); u != urls[0] {
		t.Fatalf("linked at %s first", u)
	}
	waitLinked(t, hub, "w")
	lns[0].Close()
	hub.Drop("w")
	if u := next(); u != urls[1] {
		t.Fatalf("it came back at %s, want %s", u, urls[1])
	}
}

// A coordinator from before says nothing about its addresses, and the worker
// keeps those it has.
func TestAnOlderCoordinatorKeepsTheAddresses(t *testing.T) {
	hub := &Hub{Auth: func(string, Hello) (string, error) { return "w", nil }}
	url, pin := credHub(t, hub)
	up := make(chan struct{}, 1)
	cfg := WorkerConfig{URL: url, Token: "t", Pin: pin, Name: "w",
		OnAddresses: func(_ string, told []string) []string {
			t.Errorf("told %s", strings.Join(told, ", "))
			return nil
		}}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = Serve(ctx, cfg, Hello{Machine: "w"}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { up <- struct{}{} }), t.Logf)
	}()
	waitLinked(t, hub, "w")
	_ = hub.Call(ctx, "w", []string{"probe"}, nil, nil, nil) // answered only after the link came up
	cancel()
	<-ended
}
