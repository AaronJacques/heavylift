package sched

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/power"
)

// A job starts only where its data folders are, on the side of the machine
// it runs on. Takt wakes such a machine and leaves an idle one without them.
func TestJobOnlyGoesWhereItsDataIs(t *testing.T) {
	now := time.Now()
	id, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	machine := func(name string, held ...model.DataHolding) model.Machine {
		return model.Machine{Name: name, OS: "linux", Arch: "amd64", Online: true, Cores: 8, MemTotalMB: 32768, MemAvailMB: 30000,
			Features: []string{"linux", "docker", "git", "on:" + name, model.DataFeature}, LastProbeAt: now, Data: held,
			Docker: &model.DockerEngine{Platform: "linux/amd64", CPUs: 8, MemMB: 32768}}
	}
	windows := func(held ...model.DataHolding) model.Machine {
		m := machine("win-pc", held...)
		m.OS, m.Features = "windows", append(m.Features, "windows", "linux-vm")
		return m
	}
	on := func(id, side string) model.DataHolding { return model.DataHolding{ID: id, Side: side} }
	job := model.Job{ID: "j1", Command: "x", State: model.StateQueued, RepoID: "r", SnapshotRef: "s", CreatedAt: now,
		Container: &model.Container{Image: "x"}, Data: []model.DataSet{{Path: "data/images", ID: id}, {Path: "data/labels", ID: other}}}
	old := machine("old", on(id, "host"), on(other, "host"))
	old.Features = []string{"linux", "docker", "git"}
	asleep := machine("server", on(id, "host"), on(other, "host"))
	asleep.Online, asleep.AutoSleep, asleep.AsleepSince = false, true, now.Add(-time.Hour)
	asleep.Power = &power.Info{Wakeable: true, CanSuspend: true}

	for name, c := range map[string]struct {
		m   model.Machine
		why string
	}{
		"both there":        {machine("server", on(id, "host"), on(other, "host")), ""},
		"one missing":       {machine("server", on(id, "host")), "doesn't have data/labels"},
		"none there":        {machine("server"), "doesn't have data/images, data/labels"},
		"on the other side": {windows(on(id, "host"), on(other, "host")), "doesn't have data/images, data/labels"},
		"in the distro":     {windows(on(id, "vm"), on(other, "vm")), ""},
		"an old worker":     {old, TooOldForData},
	} {
		if got := Refuse(c.m, Usage{}, job, EffectiveNeeds(job, nil), now); got.State != c.why || got.Busy {
			t.Errorf("%s: %+v, want %q", name, got, c.why)
		}
	}
	native := job
	native.Container, native.Needs.Features = nil, []string{"windows"}
	vms := machine("server", on(id, "host"), on(other, "host"))
	vms.Features = append(vms.Features, "windows", "windows-vm")
	if got := NoDataFor(vms, native); got != NoDataInWindowsVMs {
		t.Errorf("in a Windows VM: %q", got)
	}

	plan := func(ms ...model.Machine) Action {
		t.Helper()
		acts := Plan(Snapshot{Now: now, Machines: ms, Queued: []model.Job{job}})
		if len(acts) == 0 {
			return Action{}
		}
		return acts[0]
	}
	empty := machine("empty")
	empty.Cores, empty.MemAvailMB = 64, 32768
	if a := plan(empty, machine("server", on(id, "host"), on(other, "host"))); a.Kind != ActionStart || a.Machine != "server" {
		t.Errorf("with an idle machine without the data: %+v", a)
	}
	if a := plan(empty, asleep); a.Kind == ActionStart {
		t.Errorf("started without its data: %+v", a)
	}
	if a := plan(empty); a.Kind == ActionStart {
		t.Errorf("started without its data: %+v", a)
	}
}
