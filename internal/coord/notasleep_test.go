package coord

import (
	"context"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// winlaptop, 2026-12-01: Takt put it to sleep at 04:52 and it went
// on answering on its link (Modern Standby doesn't start from
// SetSuspendState), while the dashboard said "asleep since 04:52". A
// machine that still answers two minutes after Takt put it to sleep never
// slept: it takes jobs again, and the event log says why.
func TestAMachineThatStillAnswersDidntSleep(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	asleep := time.Now().Add(-30 * time.Second)
	m := model.Machine{Name: "winlaptop", OS: "windows", Online: true, Power: ready(), AutoSleep: true, AsleepSince: asleep}
	_ = c.store.UpsertMachine(m)
	answer := model.Machine{Name: m.Name, OS: "windows", Power: ready(),
		LastSleep: &model.SleepAttempt{At: asleep.Add(2 * time.Second), Err: "SetSuspendState: The request is not supported."}}
	c.probeFn = func(context.Context, model.Machine) (model.Machine, error) { return answer, nil }

	// Within two minutes it may still be on its way down.
	_ = c.probeRemote(m, false)
	if cur, _, _ := c.store.GetMachine(m.Name); !cur.Asleep() {
		t.Fatal("asleep for 30s, it was already called awake")
	}

	asleep = time.Now().Add(-NotAsleepAfter - time.Second)
	m.AsleepSince = asleep
	_ = c.store.UpsertMachine(m)
	answer.LastSleep.At = asleep.Add(2 * time.Second)
	_ = c.probeRemote(m, false)
	cur, _, _ := c.store.GetMachine(m.Name)
	if cur.Asleep() || !cur.Online {
		t.Fatalf("still asleep: %+v", cur)
	}
	events, _ := c.store.ListEvents(10)
	if len(events) != 1 || events[0].Kind != "sleep" ||
		events[0].Text != "winlaptop didn't go to sleep (the OS refused: SetSuspendState: The request is not supported.); it takes jobs again" {
		t.Fatalf("events %+v", events)
	}

	// With its jobs off, as takt sleep --requeue leaves them, it takes none.
	if _, err := c.StopUsing(m.Name, true); err != nil {
		t.Fatal(err)
	}
	if err := c.setAsleepSince(m.Name, asleep); err != nil {
		t.Fatal(err)
	}
	m, _, _ = c.store.GetMachine(m.Name)
	_ = c.probeRemote(m, false)
	if events, _ = c.store.ListEvents(10); len(events) != 2 || !strings.HasSuffix(events[0].Text, "is not supported.); it is awake, with Run jobs here off") {
		t.Fatalf("with its jobs off: %+v", events)
	}

	// A call that returned at once, and a worker that says nothing.
	for _, c := range []struct {
		a    *model.SleepAttempt
		want string
	}{
		{&model.SleepAttempt{At: asleep, BackAfterSec: 3}, "returned after 3s"},
		{nil, "reported no attempt"},
	} {
		if got := c.a.Describe(); !strings.Contains(got, c.want) {
			t.Errorf("%q lacks %q", got, c.want)
		}
	}
}

// A machine that sleeps and wakes within PingTimeout keeps its link, so
// nothing connects again to say it woke: it showed asleep for two minutes
// more, and the job it was woken for waited. An answer after a silence says
// so (an awake machine answers every second), or one after a wake packet
// once it must have been down.
func TestAMachineThatWokeOnItsOldLinkTakesJobsAtOnce(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.probeFn = func(_ context.Context, m model.Machine) (model.Machine, error) {
		return model.Machine{Name: m.Name, OS: "linux", Power: ready()}, nil
	}
	now := time.Now()
	for _, tc := range []struct {
		name                  string
		asleep, heard, packet time.Duration // how long ago
		lid, woke             bool
	}{
		{"silent since it went down", 20 * time.Second, 18 * time.Second, 0, false, true},
		{"it still answers", 20 * time.Second, time.Second, 0, false, false},
		{"put to sleep a moment ago", time.Second, 20 * time.Second, 0, false, false},
		{"woken at once, after a short silence", 20 * time.Second, time.Second, 18 * time.Second, false, true},
		{"woken while it may still be going down", 10 * time.Second, time.Second, 8 * time.Second, false, false},
		{"woken before this sleep", 20 * time.Second, time.Second, 40 * time.Second, false, false},
		{"its lid is closed", 20 * time.Second, 18 * time.Second, 15 * time.Second, true, false},
	} {
		m := model.Machine{Name: "win-pc", OS: "linux", Online: true, Power: ready(), AutoSleep: true, LidClosed: tc.lid,
			AsleepSince: now.Add(-tc.asleep), LastProbeAt: now.Add(-tc.heard)}
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
		c.mu.Lock()
		if c.wokeAt = nil; tc.packet > 0 {
			c.wokeAt = map[string]time.Time{m.Name: now.Add(-tc.packet)}
		}
		if tc.lid {
			c.lidReportAt = map[string]time.Time{m.Name: now.Add(time.Hour)} // its report wins over the probe
		}
		c.mu.Unlock()
		if err := c.probeRemote(m, false); err != nil {
			t.Fatal(err)
		}
		if cur, _, _ := c.store.GetMachine(m.Name); cur.Asleep() == tc.woke {
			t.Errorf("%s: asleep %v", tc.name, cur.Asleep())
		}
	}
	if events, _ := c.store.ListEvents(10); len(events) != 0 {
		t.Errorf("it did sleep, and the event log says otherwise: %+v", events)
	}
}

// A link that still looks up says nothing about a machine Takt put to
// sleep: a wake waits until the machine is awake, and sends its packet
// again meanwhile, since the first may come before it slept.
func TestAWakeWaitsPastALinkThatOnlyLooksUp(t *testing.T) {
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.probeFn = idleProbe
	linkWorkerCalls(t, c, "win-pc", false, testWorkerCalls("win-pc"))
	if err := c.setAsleepSince("win-pc", time.Now()); err != nil {
		t.Fatal(err)
	}
	m, _, _ := c.store.GetMachine("win-pc")
	woke := make(chan error, 1)
	go func() {
		_, err := c.waitForWorker(context.Background(), m, time.Now(), func() error { return nil })
		woke <- err
	}()
	select {
	case err := <-woke:
		t.Fatalf("it said the machine woke: %v", err)
	case <-time.After(1500 * time.Millisecond):
	}
	if err := c.setAsleepSince("win-pc", time.Time{}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-woke:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("it never noticed that the machine woke")
	}
}

// A Windows machine whose only sleep is Modern Standby sleeps by its own
// idle timer: Takt never asks it to sleep, and when its link drops while
// idle it is asleep, woken by a magic packet as any other.
func TestAMachineThatSleepsByItsOwnTimer(t *testing.T) {
	c, slept, _ := powerCoord(t)
	defer func(d time.Duration) { DozedAfter = d }(DozedAfter)
	DozedAfter = 10 * time.Millisecond
	p := ready()
	p.SleepsItself, p.IdleSleepMin = true, 30
	now := time.Now()
	m := model.Machine{Name: "winlaptop", OS: "windows", Online: true, Cores: 24, MemTotalMB: 31865, MemAvailMB: 23000,
		Features: []string{"windows"}, Power: p, AutoSleep: true}
	_ = c.store.UpsertMachine(m)
	c.mu.Lock()
	c.powerTickLocked([]model.Machine{m}, nil, nil, nil, now)
	c.lastBusy[m.Name] = now.Add(-AutoSleepAfter - time.Hour)
	c.powerTickLocked([]model.Machine{m}, nil, nil, nil, now)
	c.mu.Unlock()
	if n := got(slept); n != "" {
		t.Fatalf("Takt asked %s to sleep", n)
	}
	if err := c.Sleep(m.Name); err == nil || !strings.Contains(err.Error(), "own timer after 30 idle minutes") {
		t.Fatalf("sleep on demand: %v", err)
	}

	c.probeFn = func(context.Context, model.Machine) (model.Machine, error) {
		return model.Machine{}, context.DeadlineExceeded
	}
	c.linkDisconnected(m.Name)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cur, _, _ := c.store.GetMachine(m.Name); cur.Asleep() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("its link dropped while idle and it isn't asleep")
}
