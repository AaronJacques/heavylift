package sched

import (
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// A job that waited long for something else, such as a GPU, isn't clamped at
// the first moment short of memory: only once that has lasted ClampAfter.
func TestMemoryShortForAMomentClampsNothing(t *testing.T) {
	now := time.Now()
	machines := miniAndFlow()[1:]
	machines[0].MemAvailMB = 9000
	job := model.Job{ID: "j", Kind: "k", Priority: model.PriorityCheck, State: model.StateQueued,
		Needs: model.Needs{Cores: 2, MemMB: 20480, Features: []string{"linux"}}, CreatedAt: now.Add(-time.Hour), MemShortSince: now.Add(-time.Second)}
	snap := Snapshot{Now: now, Machines: machines, Queued: []model.Job{job}}
	if !MemShort(snap)["j"] {
		t.Fatal("9000 MB free is enough for 20 GB")
	}
	if actions := Plan(snap); len(actions) != 0 {
		t.Errorf("short for a second, it starts: %+v", actions)
	}
	snap.Queued[0].MemShortSince = now.Add(-ClampAfter)
	if actions := Plan(snap); len(actions) != 1 || actions[0].ClampMemMB == 0 {
		t.Errorf("short for ClampAfter, it isn't clamped: %+v", actions)
	}
	machines[0].MemAvailMB = 27260
	if short := MemShort(snap); len(short) != 0 {
		t.Errorf("short with 27 GB free: %v", short)
	}

	// What never fits, and Takt's own guess, don't wait for more memory.
	machines[0].MemAvailMB = 3500
	for name, mem := range map[string]int{"more than the machine has": 40960, "Takt's guess": 0} {
		job.Needs.MemMB, job.CreatedAt, job.MemShortSince = mem, now, now
		n, _ := ClampNeeds(machines, nil, job, EffectiveNeeds(job, nil), now)
		if n.MemMB >= 2048 || n.MemMB == 0 {
			t.Errorf("%s: %d MB at once", name, n.MemMB)
		}
	}
}
