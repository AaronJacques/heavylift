package coord

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// Windows' clock shows the same time for up to 15 ms. What happens to a
// machine while a probe of it is on its way still counts as after the probe
// was asked, and a probe asked right after that as later.
func TestAProbeIsOrderedWhileTheClockStandsStill(t *testing.T) {
	c, _, _ := powerCoord(t)
	stopped := time.Now()
	setFor(t, &clock, func() time.Time { return stopped })
	set := model.DataHolding{ID: "new", Side: model.DataOnHost}
	if err := c.store.UpsertMachine(model.Machine{Name: "win-pc", Online: true, Cores: 8}); err != nil {
		t.Fatal(err)
	}
	// probe asks win-pc, whose worker finds its lid open and no data there;
	// meanwhile happens before the answer arrives.
	probe := func(meanwhile func()) model.Machine {
		t.Helper()
		m, _, _ := c.store.GetMachine("win-pc")
		c.probeFn = func(ctx context.Context, m model.Machine) (model.Machine, error) {
			m, err := idleProbe(ctx, m)
			m.LidClosed, m.Data = false, nil
			meanwhile()
			return m, err
		}
		if err := c.probeRemote(m, false); err != nil {
			t.Fatal(err)
		}
		m, _, _ = c.store.GetMachine("win-pc")
		return m
	}
	hasSet := func(m model.Machine) bool {
		return slices.ContainsFunc(m.Data, func(h model.DataHolding) bool { return sameData(h, set) })
	}

	if m := probe(func() { c.markOffline("win-pc") }); m.Online {
		t.Error("its link dropped, and the probe asked before shows it online")
	}
	if m := probe(func() {}); !m.Online {
		t.Error("a probe over the link that came back leaves it offline")
	}
	if m := probe(func() {
		if err := c.dataCommitted("win-pc", set); err != nil {
			t.Error(err)
		}
	}); !hasSet(m) {
		t.Error("the data set that got whole meanwhile is missing")
	}
	if m := probe(func() {}); hasSet(m) {
		t.Error("a probe asked after the data set was there can't say that it went")
	}
	if m := probe(func() { c.setLid("win-pc", true, tick()) }); !m.LidClosed {
		t.Error("the lid closed meanwhile, and the probe asked before opened it")
	}
	if m := probe(func() {}); m.LidClosed {
		t.Error("a probe asked after the lid report can't say that it is open")
	}
}

// ticksAhead has all ticks from now on lie an hour ahead: a time.Now() on a
// path that is ordered by tick then comes before all of them.
func ticksAhead(t *testing.T) {
	set := func(last time.Time) {
		ticked.Lock()
		defer ticked.Unlock()
		ticked.last = last
	}
	set(time.Now().Add(time.Hour))
	t.Cleanup(func() { set(time.Time{}) })
}

// What a worker says of its lid, the link it dials and the probe loop take
// their times from tick, as what they are compared with does.
func TestLidReportsLinksAndTheProbeLoopAreOrderedByTick(t *testing.T) {
	pc := model.Machine{Name: "win-pc", OS: "windows", Online: true, Cores: 8}
	t.Run("lid report", func(t *testing.T) {
		c, _, _ := powerCoord(t)
		if err := c.store.UpsertMachine(pc); err != nil {
			t.Fatal(err)
		}
		tok, err := c.tokens.mint()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.tokens.auth(tok, link.Hello{Machine: pc.Name}); err != nil {
			t.Fatal(err)
		}
		ticksAhead(t)
		// The probe finds the lid open, and it closes before the answer.
		c.probeFn = func(ctx context.Context, m model.Machine) (model.Machine, error) {
			m, err := idleProbe(ctx, m)
			m.LidClosed = false
			r := httptest.NewRequest(http.MethodPost, "/worker/lid", strings.NewReader(`{"closed":true}`))
			r.Header.Set("Authorization", "Bearer "+tok)
			w := httptest.NewRecorder()
			if c.workerLid(w, r); w.Code != http.StatusNoContent {
				t.Errorf("the lid report got %d: %s", w.Code, w.Body)
			}
			return m, err
		}
		if err := c.probeRemote(pc, false); err != nil {
			t.Fatal(err)
		}
		if m, _, _ := c.store.GetMachine(pc.Name); !m.LidClosed {
			t.Error("the lid closed after the probe was asked, and its answer opened it")
		}
	})
	t.Run("connect", func(t *testing.T) {
		c, _, _ := powerCoord(t)
		c.probeFn = idleProbe
		if err := c.store.UpsertMachine(pc); err != nil {
			t.Fatal(err)
		}
		ticksAhead(t)
		c.markOffline(pc.Name)
		c.linkConnected(pc.Name, link.Hello{Machine: pc.Name, OS: pc.OS, Arch: "amd64", Version: model.BuildVersion})
		waitFor(t, "the machine that connected again to show online", 10*time.Second, func() bool {
			m, _, _ := c.store.GetMachine(pc.Name)
			return m.Online
		})
	})
	t.Run("probe loop", func(t *testing.T) {
		c, _, _ := powerCoord(t)
		c.probeFn = idleProbe
		linkWorker(t, c, pc.Name, false)
		ticksAhead(t)
		c.markOffline(pc.Name)
		if m, _, _ := c.store.GetMachine(pc.Name); m.Online {
			t.Fatal("its link dropped, and it shows online")
		}
		c.probeAllMachines()
		if m, _, _ := c.store.GetMachine(pc.Name); !m.Online {
			t.Error("the loop's probe of a machine whose link is up leaves it offline")
		}
	})
}
