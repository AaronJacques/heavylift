package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"takt.now/takt/internal/link"
)

// The worker's config takes the coordinator's new addresses and keeps the
// rest, the pinned key above all. One that links over loopback, as the
// coordinator's own and one behind a tunnel do, keeps its address too.
func TestLearnAddresses(t *testing.T) {
	const inUse, fresh, ts = "https://192.168.1.10:7743", "https://192.168.1.77:7743", "https://100.101.102.103:7743"
	path := filepath.Join(t.TempDir(), "worker.json")
	t.Cleanup(func() { learned.Store(nil) })
	saved := link.WorkerConfig{URL: inUse, URLs: []string{inUse, ts}, Token: "secret", Pin: "sha256//x", Name: "laptop", Coordinator: "coordinator"}
	started := saved

	for _, local := range []string{"https://127.0.0.1:7743", "https://localhost:7743", "https://[::1]:7743"} {
		if got := learnAddresses(path, &saved, local, []string{fresh}, t.Logf); got != nil {
			t.Errorf("linked at %s it learned %v", local, got)
		}
	}
	if got := learnAddresses(path, &saved, inUse, []string{inUse, ts}, t.Logf); got != nil {
		t.Errorf("nothing new, yet %v", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("nothing new was written: %v", err)
	}

	want := []string{fresh, inUse, ts}
	if got := learnAddresses(path, &saved, inUse, []string{fresh}, t.Logf); !slices.Equal(got, want) {
		t.Fatalf("it dials %v, want %v", got, want)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got link.WorkerConfig
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Addresses(), want) || !slices.Equal(got.URLs, started.URLs) || got.URL != inUse || got.Token != "secret" || got.Pin != "sha256//x" || got.Name != "laptop" || got.Coordinator != "coordinator" {
		t.Errorf("its config is %s", raw)
	}
	// What the worker posts goes there too, with the config it started with.
	if now := addressesNow(started); !slices.Equal(now, want) {
		t.Errorf("it posts to %v", now)
	}
}

// The addresses of the join stay for good, behind those learned since, which
// replace each other: the way back from outside may be a VPN's gateway or a
// tunnel, which the coordinator doesn't know of. A config from before says
// nothing of learned addresses, and the oldest list only one.
func TestTheAddressesOfTheJoinStay(t *testing.T) {
	const vpn, tunnel = "https://10.8.0.1:7743", "https://127.0.0.1:17743"
	const lan, newLAN, ts = "https://192.168.1.10:7743", "https://192.168.1.77:7743", "https://100.101.102.103:7743"
	t.Cleanup(func() { learned.Store(nil) })
	for _, c := range []struct{ what, config, firstAt string }{
		{"with a list", `{"url":"` + vpn + `","urls":["` + vpn + `","` + tunnel + `","` + lan + `"],"token":"t","pin":"p","name":"laptop"}`, lan},
		{"with one address", `{"url":"` + vpn + `","token":"t","pin":"p","name":"laptop"}`, vpn},
	} {
		var saved link.WorkerConfig
		if err := json.Unmarshal([]byte(c.config), &saved); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "worker.json")
		joined := saved.Addresses()
		learnAddresses(path, &saved, c.firstAt, []string{lan, ts}, t.Logf)
		learnAddresses(path, &saved, newLAN, []string{newLAN}, t.Logf)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var got link.WorkerConfig
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		want := []string{newLAN, ts}
		if now := got.Addresses(); !slices.Equal(now, append(want, joined...)) {
			t.Errorf("%s: it dials %v, want %v and then %v", c.what, now, want, joined)
		}
	}
}

// The worker's own link learns them: that is what its service dials with.
func TestTheWorkersLinkLearnsAddresses(t *testing.T) {
	const joined, fresh = "https://192.168.1.10:7743", "https://192.168.1.77:7743"
	t.Cleanup(func() { learned.Store(nil) })
	path := filepath.Join(t.TempDir(), "worker.json")
	cfg := link.WorkerConfig{URL: joined, URLs: []string{joined}, Token: "t", Pin: "p", Name: "laptop"}
	rememberLink(&cfg, path, t.Logf)
	if cfg.OnAddresses == nil {
		t.Fatal("it is told no addresses")
	}
	want := []string{fresh, joined}
	if now := cfg.OnAddresses(joined, []string{fresh}); !slices.Equal(now, want) {
		t.Errorf("it dials %v, want %v", now, want)
	}
	cfg.OnLink(fresh, "coordinator") // what it stores next keeps them
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got link.WorkerConfig
	if err := json.Unmarshal(raw, &got); err != nil || !slices.Equal(got.Addresses(), want) || got.URL != fresh {
		t.Errorf("its config is %s, %v", raw, err)
	}
}
