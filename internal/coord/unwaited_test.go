package coord

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// A job that only a person can start, and that nobody waits for any more,
// held its machine awake for a day, or woke it every hour. The machine now
// sleeps between ever fewer tries, unless someone waits for the job or it was
// submitted to wait without end.
func TestAJobNobodyWaitsForLetsItsMachineSleep(t *testing.T) {
	handedBack := model.Job{HandedBack: true}
	for name, tc := range map[string]struct {
		job    model.Job
		waited bool
		wakes  int
		awake  time.Duration // at most, or at least when nothing lets it sleep
	}{
		"handed back":                 {handedBack, false, 3, 5 * time.Hour},
		"from a laptop that is away":  {model.Job{Submitter: "laptop"}, false, 3, 5 * time.Hour},
		"handed back and waited for":  {handedBack, true, 0, 24 * time.Hour},
		"submitted with --detach":     {model.Job{Detached: true}, false, 0, 24 * time.Hour},
		"handed back, bound to it":    {model.Job{HandedBack: true, Needs: model.Needs{Features: []string{"on:win-pc"}}}, false, 3, 5 * time.Hour},
		"waiting for a machine awake": {handedBack, false, 0, 24 * time.Hour}, // the planner's own target
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := powerCoord(t)
			c.sleepFn = func(string) error { return nil }
			start := time.Now()
			c.startedAt = start
			pc := model.Machine{Name: "win-pc", OS: "linux", Online: true, Cores: 8, MemTotalMB: 16384, MemAvailMB: 16000,
				Features: []string{"linux"}, Power: ready(), AutoSleep: true}
			j := tc.job
			j.ID, j.State, j.CreatedAt, j.Needs.Cores, j.Needs.MemMB = "stuck", model.StateQueued, start, 1, 512
			c.mu.Lock()
			defer c.mu.Unlock()
			if tc.waited {
				c.waiters[j.ID] = []chan model.Job{make(chan model.Job, 1)}
			}
			targets := map[string]string{}
			if strings.HasPrefix(name, "waiting") {
				targets[j.ID] = "win-pc"
			}
			wakes, awake := 0, time.Duration(0)
			for now := start; now.Before(start.Add(24 * time.Hour)); now = now.Add(time.Minute) {
				c.powerTickForLocked([]model.Machine{pc}, nil, []model.Job{j}, nil, now, targets)
				switch {
				case pc.Asleep() && c.wokeAt["win-pc"].Equal(now):
					wakes++
					pc.Online, pc.AsleepSince = true, time.Time{}
				case !pc.Asleep() && now.After(start) && c.lastBusy["win-pc"].Equal(now):
					pc.Online, pc.AsleepSince = false, now
				}
				if !pc.Asleep() {
					awake += time.Minute
				}
			}
			if wakes != tc.wakes || tc.wakes > 0 && awake > tc.awake || tc.wakes == 0 && awake < tc.awake {
				t.Fatalf("woken %d times, awake for %s of the day; want %d and %s", wakes, awake, tc.wakes, tc.awake)
			}
		})
	}
}

// Its wait reason names the time that Takt really wakes the machine then.
func TestAJobNobodyWaitsForSaysWhenItsMachineWakes(t *testing.T) {
	c, _ := goingDown(t, "windows", false)
	waiting := submitContainer(t, c)
	goneOn(t, c)
	change(t, c, "win-pc", func(m *model.Machine) {
		m.Online, m.AsleepSince, m.AutoSleep, m.Power = false, time.Now(), true, ready()
	})
	left := time.Now().Add(-30 * time.Minute)
	c.mu.Lock()
	j, _, _ := c.store.GetJob(waiting.ID)
	j.HandedBack, j.Detached, j.SubmitterPID = true, false, 0
	err := c.store.SaveJob(j)
	c.startedAt, c.waiterLeft[j.ID] = left, left
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	// Its submit is later than that: nobody ever waited.
	want := ". Takt wakes win-pc at " + sched.SinceClock(j.CreatedAt.Add(2*wokenForHold), time.Now()) + " to look again"
	if why := statusWait(t, c, j.ID); !strings.HasSuffix(why, want) {
		t.Fatalf("the job says %q, want it to end %q", why, want)
	}
}
