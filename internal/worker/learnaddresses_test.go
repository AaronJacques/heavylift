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
	if !slices.Equal(got.URLs, want) || got.URL != inUse || got.Token != "secret" || got.Pin != "sha256//x" || got.Name != "laptop" || got.Coordinator != "coordinator" {
		t.Errorf("its config is %s", raw)
	}
	// What the worker posts goes there too, with the config it started with.
	if now := addressesNow(started); !slices.Equal(now, want) {
		t.Errorf("it posts to %v", now)
	}
}
