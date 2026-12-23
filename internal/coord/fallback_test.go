package coord

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// fallbackMachines stores win-pc, asleep and wakeable, and laptop, an idle
// fallback machine.
func fallbackMachines(t *testing.T, c *Coordinator) (winPC, laptop model.Machine) {
	t.Helper()
	winPC = model.Machine{Name: "win-pc", OS: "linux", Cores: 16, MemTotalMB: 32768, Features: []string{"linux", "cuda"},
		Power: ready(), AutoSleep: true, AsleepSince: time.Now().Add(-time.Hour)}
	laptop = model.Machine{Name: "laptop", OS: "linux", Online: true, Laptop: true, Cores: 10, MemTotalMB: 24576, MemAvailMB: 16000,
		Features: []string{"linux"}, Power: ready(), AutoSleep: true}
	for _, m := range []model.Machine{winPC, laptop} {
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.SetFallback("laptop", true, "a test"); err != nil {
		t.Fatal(err)
	}
	laptop.Fallback = true
	return winPC, laptop
}

func queueJob(t *testing.T, c *Coordinator, j model.Job) model.Job {
	t.Helper()
	j.State, j.Detached, j.CreatedAt, j.Command, j.LogPath = model.StateQueued, true, time.Now(), "true", t.TempDir()+"/job.log"
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	return j
}

// No wake packet goes to a fallback machine, whatever waits for it.
func TestTaktNeverWakesAFallbackMachine(t *testing.T) {
	c, _, woke := powerCoord(t)
	winPC, laptop := fallbackMachines(t, c)
	winPC.WakeFailures = model.MaxWakeTries
	laptop.Online, laptop.AsleepSince = false, time.Now().Add(-time.Minute)
	for _, m := range []model.Machine{winPC, laptop} {
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	queueJob(t, c, model.Job{ID: "j", Needs: model.Needs{Cores: 2, MemMB: 2048}})
	queueJob(t, c, model.Job{ID: "pinned", PinMachine: "laptop", Needs: model.Needs{Cores: 2, MemMB: 2048, Features: []string{"on:laptop"}}})
	c.scheduleTick()
	if n := got(woke); n != "" {
		t.Fatalf("Takt woke %s", n)
	}
}

// The regular machine is woken first; the fallback one takes the job when
// it doesn't come. Each such job tries the wake again, so one lost packet
// doesn't leave the work on the fallback machine for good.
func TestAMissedWakeMovesTheJobAndTriesAgain(t *testing.T) {
	c, _, woke := powerCoord(t)
	fallbackMachines(t, c)
	queueJob(t, c, model.Job{ID: "j", Needs: model.Needs{Cores: 2, MemMB: 2048}})
	c.scheduleTick()
	if n := got(woke); n != "win-pc" {
		t.Fatalf("woke %q", n)
	}
	if j, _, _ := c.store.GetJob("j"); j.State != model.StateQueued {
		t.Fatalf("it didn't wait for win-pc to wake: %s on %s", j.State, j.Machine)
	}
	// One wake missed, long ago: nothing is under way any more.
	winPC, _, _ := c.store.GetMachine("win-pc")
	winPC.WakeFailures = 1
	if err := c.store.UpsertMachine(winPC); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.wakeSince, c.wokeAt = nil, nil
	c.mu.Unlock()
	c.scheduleTick()
	if n := got(woke); n != "win-pc" {
		t.Errorf("woke %q besides starting the job on the laptop", n)
	}
	// No worker is linked here, so its start fails and it waits for the laptop.
	waitFor(t, "the start on the laptop", 10*time.Second, func() bool {
		j, _, _ := c.store.GetJob("j")
		return j.LinkWait == "laptop"
	})
}

// A regular machine that has just connected and not answered its first
// probe yet is there: its record still says offline, since before Takt woke
// it, and by that the fallback machine took the job it was woken for.
func TestAConnectedMachineIsNotAway(t *testing.T) {
	winPC, laptop := newFakeWorker(), newFakeWorker()
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	silent := make(chan struct{})
	answers := sync.OnceFunc(func() { close(silent) })
	t.Cleanup(answers)
	c.probeFn = func(ctx context.Context, m model.Machine) (model.Machine, error) {
		if m.Name == "win-pc" {
			select {
			case <-silent:
			case <-ctx.Done():
				return m, ctx.Err()
			}
		}
		return linuxProbe(ctx, m)
	}
	linkWorkerCalls(t, c, "laptop", false, laptop.calls("laptop"))
	if err := c.SetFallback("laptop", true, "a test"); err != nil {
		t.Fatal(err)
	}
	err = c.store.UpsertMachine(model.Machine{Name: "win-pc", OS: "linux", Arch: "amd64", Cores: 16, MemTotalMB: 32768,
		Features: []string{"linux", "amd64"}, OfflineSince: time.Now().Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	c.StartLoops()
	dialLink(t, c, "win-pc", false, winPC.calls("win-pc"))
	waitFor(t, "win-pc's link", 20*time.Second, func() bool { return c.hub.Connected("win-pc") })
	j, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second) // a tick or more
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateQueued {
		t.Fatalf("it didn't wait for win-pc's first answer: %s on %q (%s)", got.State, got.Machine, got.PlaceNote)
	}
	st, err := c.Status()
	if err != nil || len(st.Queued) != 1 || st.Queued[0].WaitReason != "waits for win-pc, which has just connected" {
		t.Fatalf("status: %v, %+v", err, st.Queued)
	}
	if st.Queued[0].WaitNeedsPerson {
		t.Fatal("someone is asked to look at a machine that has just connected")
	}
	// Still silent after minutes, someone has to look.
	c.mu.Lock()
	c.connectedAt["win-pc"] = time.Now().Add(-silentAfter)
	c.mu.Unlock()
	st, err = c.Status()
	if err != nil || len(st.Queued) != 1 || !strings.HasPrefix(st.Queued[0].WaitReason, "waits for win-pc, which is connected since ") ||
		!strings.Contains(st.Queued[0].WaitReason, "doesn't answer") || !st.Queued[0].WaitNeedsPerson {
		t.Fatalf("status: %v, %+v", err, st.Queued)
	}
	answers()
	startedTimes(t, winPC, 1)
	if s := laptop.starts(); len(s) != 0 {
		t.Fatalf("laptop started %v", s)
	}
}

// A job that learned to be bigger than its machine gives runs there with
// less, so that machine is woken for it, and not one that is too small for
// a job others fit.
func TestAJobBiggerThanItsMachineStillWakesIt(t *testing.T) {
	c, _, woke := powerCoord(t)
	winPC, _ := fallbackMachines(t, c)
	queueJob(t, c, model.Job{ID: "j", Needs: model.Needs{Cores: 2, MemMB: winPC.MemTotalMB + 1024}})
	c.scheduleTick()
	if n := got(woke); n != "win-pc" {
		t.Fatalf("woke %q", n)
	}
	big := model.Machine{Name: "big", OS: "linux", Online: true, Cores: 16, MemTotalMB: 65536, MemAvailMB: 1000, Features: []string{"linux"}}
	if err := c.store.UpsertMachine(big); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.wokeAt = nil
	c.mu.Unlock()
	c.scheduleTick()
	if n := got(woke); n != "" {
		t.Fatalf("woke %s for a job big has the size for", n)
	}
}

// A job that learned to be bigger than every machine runs with less on the
// one that is awake, with no fallback machine in the fleet either: waking
// a smaller one for it did nothing but wake it, for each such job again.
func TestNoSleeperIsWokenForAJobAnAwakeMachineClamps(t *testing.T) {
	c, _, woke := powerCoord(t)
	for _, m := range []model.Machine{
		{Name: "big", OS: "linux", Online: true, Cores: 16, MemTotalMB: 65536, MemAvailMB: 60000, Features: []string{"linux"}},
		{Name: "nas", OS: "linux", Cores: 4, MemTotalMB: 4096, Features: []string{"linux"}, Power: ready(), AutoSleep: true, AsleepSince: time.Now().Add(-time.Hour)},
	} {
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	full := queueJob(t, c, model.Job{ID: "full", Needs: model.Needs{Cores: 16, MemMB: 40000}})
	full.State, full.Machine, full.StartedAt = model.StateRunning, "big", time.Now()
	if err := c.store.SaveJob(full); err != nil {
		t.Fatal(err)
	}
	queueJob(t, c, model.Job{ID: "j", Needs: model.Needs{Cores: 2, MemMB: 80 << 10}})
	c.scheduleTick()
	if n := got(woke); n != "" {
		t.Fatalf("woke %s for a job big takes", n)
	}
}
