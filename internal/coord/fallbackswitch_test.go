package coord

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// The fallback setting is a person's: a probe, a stale write and a rename
// of the machine leave it as it is.
func TestFallbackSurvivesProbesAndRename(t *testing.T) {
	c := submitCoordinator(t)
	before := model.Machine{Name: "laptop", OS: "darwin", Online: true}
	if err := c.store.UpsertMachine(before); err != nil {
		t.Fatal(err)
	}
	if err := c.SetFallback("laptop", true, "a test"); err != nil {
		t.Fatal(err)
	}
	fallback := func(name string) bool {
		t.Helper()
		m, ok, err := c.store.GetMachine(name)
		if err != nil || !ok {
			t.Fatalf("%s: %v %v", name, ok, err)
		}
		return m.Fallback
	}
	if !fallback("laptop") {
		t.Fatal("it isn't set")
	}
	probed := model.Machine{Name: "laptop"}
	cur, _, _ := c.store.GetMachine("laptop")
	if keepCoordinatorFields(&probed, cur); !probed.Fallback {
		t.Error("a probe cleared it")
	}
	// A record read before the change, written back after it.
	if err := c.store.UpsertMachine(before); err != nil || !fallback("laptop") {
		t.Errorf("a stale write cleared it: %v", err)
	}
	if err := c.store.UpdateMachine(before); err != nil || !fallback("laptop") {
		t.Errorf("a stale update cleared it: %v", err)
	}
	if err := c.store.UpsertMachine(model.Machine{Name: "laptop-2", OS: "darwin", Online: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.store.RenameMachine("laptop", "laptop-2"); err != nil || !fallback("laptop-2") {
		t.Errorf("a rename cleared it: %v", err)
	}
	if err := c.SetFallback("laptop-2", false, "a test"); err != nil || fallback("laptop-2") {
		t.Errorf("it doesn't turn off: %v", err)
	}
	// Written back by a snapshot from while it was on: still off.
	cur.Name = "laptop-2"
	if err := c.store.UpsertMachine(cur); err != nil || fallback("laptop-2") {
		t.Errorf("a stale write turned it on again: %v", err)
	}
	if err := c.SetFallback("nobody", true, "a test"); err == nil {
		t.Error("it set a machine that doesn't exist")
	}
}

// An older coordinator ignores a setting it doesn't know: the client says
// so rather than report a machine set that isn't.
func TestFallbackNeedsACoordinatorThatKnowsIt(t *testing.T) {
	c := submitCoordinator(t)
	if err := c.store.UpsertMachine(model.Machine{Name: "laptop", OS: "darwin", Online: true}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	srv, _ := cutSubmits(t, c.routes(), 0)
	if err := clientOf(srv).SetFallback(ctx, "laptop", true); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := c.store.GetMachine("laptop"); !m.Fallback {
		t.Fatal("the setting didn't reach the machine")
	}
	if err := clientOf(srv).SetFallback(ctx, "laptop", false); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := c.store.GetMachine("laptop"); m.Fallback {
		t.Fatal("it stayed on")
	}

	older, _ := cutSubmits(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			_ = json.NewEncoder(w).Encode(map[string]string{"machine": "laptop"})
			return
		}
		_ = json.NewEncoder(w).Encode([]model.Machine{{Name: "laptop"}})
	}), 0)
	err := clientOf(older).SetFallback(ctx, "laptop", true)
	if err == nil || !strings.Contains(err.Error(), "the coordinator is older and doesn't know --fallback; update it first") {
		t.Fatalf("got %v", err)
	}
}

// Fallback waits until the others are away, overflow until they are full:
// a machine is one or the other.
func TestAMachineIsFallbackOrOverflow(t *testing.T) {
	c := submitCoordinator(t)
	for _, name := range []string{"laptop", "burst"} {
		if err := c.store.UpsertMachine(model.Machine{Name: name, OS: "linux", Online: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.setPowerCommands("burst", powerCommands{"true", "true"}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetFallback("burst", true, "a test"); err == nil || !strings.Contains(err.Error(), "overflow") {
		t.Errorf("an overflow machine became a fallback one: %v", err)
	}
	if err := c.SetFallback("laptop", true, "a test"); err != nil {
		t.Fatal(err)
	}
	if err := c.setPowerCommands("laptop", powerCommands{"true", "true"}); err == nil || !strings.Contains(err.Error(), "--fallback off") {
		t.Errorf("a fallback machine became an overflow one: %v", err)
	}
	if err := c.setPowerCommands("laptop", powerCommands{}); err != nil {
		t.Errorf("clearing the commands it never had: %v", err)
	}
}

// A Mac hears its role when it changes and each time it connects, so its
// worker holds idle sleep off only for jobs while it is a fallback machine.
func TestAMacHearsItsRole(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.probeFn = func(ctx context.Context, m model.Machine) (model.Machine, error) {
		m, err := idleProbe(ctx, m)
		m.OS = "darwin"
		return m, err
	}
	if err := c.store.UpsertMachine(model.Machine{Name: "laptop", OS: "darwin"}); err != nil {
		t.Fatal(err)
	}
	roles := make(chan string, 8)
	calls := testWorkerCalls("laptop")
	calls["role"] = func(_ context.Context, args []string, _ io.Reader, _ io.Writer) (any, error) {
		roles <- strings.Join(args, " ")
		return nil, nil
	}
	hears := func(want string) {
		t.Helper()
		select {
		case got := <-roles:
			if got != want {
				t.Fatalf("heard %q, want %q", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("never heard %q", want)
		}
	}
	drop := linkWorkerCalls(t, c, "laptop", false, calls)
	hears("regular")
	if err := c.SetFallback("laptop", true, "a test"); err != nil {
		t.Fatal(err)
	}
	hears("fallback")
	drop()
	waitFor(t, "the link to go", 20*time.Second, func() bool { return !c.hub.Connected("laptop") })
	linkWorkerCalls(t, c, "laptop", false, calls)
	hears("fallback")
}
