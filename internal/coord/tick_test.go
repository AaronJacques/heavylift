package coord

import (
	"context"
	"slices"
	"testing"
	"time"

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
