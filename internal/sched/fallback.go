package sched

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/model"
)

// A fallback machine (model.Machine.Fallback) stands in for the regular
// ones: it takes a job only while every regular machine that could run it
// is away. One that is full, stopped, draining or being woken isn't away,
// and the job waits for it as it would without a fallback machine.

// FallbackAfter is how long a regular machine must be offline without a
// word before a fallback machine takes its work: a worker that restarts to
// update, or a network blip, is back sooner. Only a simulated fleet's is
// shorter.
var FallbackAfter = 2 * time.Minute

// FallbackWhy is what FallbackFor went by, for the wait reason and the note
// on a job's start.
type FallbackWhy struct {
	// GPU: the job uses a GPU, which no fallback machine ever takes.
	GPU bool
	// Able are the regular machines that could run the job, were they awake
	// and idle. None: the job never moves to a fallback machine by itself.
	Able []model.Machine
	// NoData are the regular machines that could run the job if they had its
	// data folders, when that is all they lack: a fallback machine that has
	// them may run it then.
	NoData []model.Machine
	// Waiting are those of Able that aren't away.
	Waiting []model.Machine
	// Until is when the last of Waiting counts as away, when all that keeps
	// the job from a fallback machine is how short they have been offline.
	Until time.Time
}

// FallbackFor says whether a fallback machine may take job j, sized n, now:
// never one that uses a GPU, always one a person sent there (--machine,
// --here), else only while every regular machine that could run it is away,
// or lacks its data.
// gaveUp names the machines whose wake took too long (Snapshot.WakeGaveUp).
func FallbackFor(machines []model.Machine, gaveUp map[string]bool, j model.Job, n model.Needs, now time.Time) (bool, FallbackWhy) {
	if j.Here {
		return true, FallbackWhy{}
	}
	why := FallbackWhy{GPU: UsesGPU(j, n)}
	if j.PinMachine != "" {
		return !why.GPU, why
	}
	why.Able = Able(machines, j, n, now)
	if len(why.Able) == 0 && len(j.Data) > 0 {
		j.Data = nil
		why.NoData = Able(machines, j, n, now)
		return !why.GPU && len(why.NoData) > 0, why
	}
	soon := true
	for _, m := range why.Able {
		away, at := awayAt(m, gaveUp[m.Name], now)
		if away {
			continue
		}
		why.Waiting = append(why.Waiting, m)
		soon = soon && !at.IsZero()
		if at.After(why.Until) {
			why.Until = at
		}
	}
	if !soon {
		why.Until = time.Time{}
	}
	return !why.GPU && len(why.Able) > 0 && len(why.Waiting) == 0, why
}

// RunsElsewhere says whether a regular machine other than the one named gone
// can take j, sized n: it is there or can be woken, and has the size.
func RunsElsewhere(machines []model.Machine, gone string, j model.Job, n model.Needs, now time.Time) bool {
	return slices.ContainsFunc(machines, func(m model.Machine) bool {
		if m.Name == gone || m.Fallback || m.Paused() || m.Draining() || !couldRun(m, j, n, now) {
			return false
		}
		away, at := awayAt(m, false, now)
		return !away && at.IsZero()
	})
}

// UsesGPU says whether j asks for a GPU in any way: a capability, GPU
// memory, or a devcontainer that requires one.
func UsesGPU(j model.Job, n model.Needs) bool {
	return n.GPUMemMB > 0 || asksGPUCap(n.Features) || j.Container != nil && j.Container.GPU
}

// Able are the regular machines that could run j, sized n, once awake, idle
// and used again. When none is big enough, they are those it would run on
// with less (ClampNeeds).
func Able(machines []model.Machine, j model.Job, n model.Needs, now time.Time) []model.Machine {
	for _, n := range []model.Needs{n, leastOf(n)} {
		var able []model.Machine
		for _, m := range machines {
			if !m.Fallback && couldRun(m, j, n, now) {
				able = append(able, m)
			}
		}
		if len(able) > 0 {
			return able
		}
	}
	return nil
}

// Silent is the machine j, sized n, waits for although its link is up: it
// could run j and hasn't answered since it connected, while no machine that
// answers could.
func Silent(machines []model.Machine, j model.Job, n model.Needs, now time.Time) (model.Machine, bool) {
	sent := j.Here || j.PinMachine != "" // only then to a fallback machine
	for _, n := range []model.Needs{n, leastOf(n)} {
		var silent *model.Machine
		for i, m := range machines {
			switch {
			case m.Fallback && !sent || StoppedFor(m, j) || m.Draining() || m.Asleep() || !couldRun(m, j, n, now):
			case m.Online:
				return model.Machine{}, false
			case m.Linked && silent == nil:
				silent = &machines[i]
			}
		}
		if silent != nil {
			return *silent, true
		}
	}
	return model.Machine{}, false
}

// leastOf is n at the smallest size a clamped job runs with (ClampNeeds).
func leastOf(n model.Needs) model.Needs {
	n.MemMB, n.Cores = min(n.MemMB, MinLearnedMemMB), 1
	return n
}

// FitsOnceAwake says whether Takt wakes m, shown as it will be awake, for j,
// sized n: m is big enough. When no machine is, j runs with less on one that
// is awake, and only without such a one is a machine woken for it, the
// biggest: nothing else would ever start a job that had learned to be bigger
// than the only machine there is.
func FitsOnceAwake(machines []model.Machine, m model.Machine, j model.Job, n model.Needs, now time.Time) bool {
	if MachineFitsStatic(m, j, n, now) {
		return true
	}
	least := leastOf(n)
	return MachineFitsStatic(m, j, least, now) && !slices.ContainsFunc(machines, func(o model.Machine) bool {
		switch {
		case o.Fallback || o.Name == m.Name:
			return false
		case couldRun(o, j, n, now) || MachineFitsStatic(o, j, least, now):
			return true
		}
		return !o.CommandPower && WakesForWork(o) && couldRun(o, j, least, now) && givesMore(o, m, j)
	})
}

// givesMore says whether a gives clamped job j more memory than b, or as
// much and more cores; of two alike it is the first by name.
func givesMore(a, b model.Machine, j model.Job) bool {
	am, _ := MemMaxMB(a, j)
	bm, _ := MemMaxMB(b, j)
	return cmp.Or(cmp.Compare(am, bm), cmp.Compare(bookableCores(a), bookableCores(b)), cmp.Compare(b.Name, a.Name)) > 0
}

// couldRun says whether m runs j once it is awake and idle, whatever keeps
// it from any job now: asleep, away, stopped, draining, or a failure of j's
// there a moment ago. One that hasn't found out yet whether containers reach
// its GPU counts as able: the job waits for the answer.
func couldRun(m model.Machine, j model.Job, n model.Needs, now time.Time) bool {
	m = OnceGPUChecked(awakeAs(m), now)
	m.PausedSince, m.DrainingSince, m.ShutDownAt = time.Time{}, time.Time{}, time.Time{}
	m.LidClosed, m.WakeFailures = false, 0
	j.TriedMachines = nil
	return MachineFitsStatic(m, j, n, now)
}

// awayAt says whether regular machine m is away: it can't take work, and
// Takt can't bring it back. One whose link is up is there, though until it
// answers its first probe its record says offline since before it slept.
// When it only hasn't been offline for long enough, at is when it counts
// as away.
func awayAt(m model.Machine, gaveUp bool, now time.Time) (away bool, at time.Time) {
	switch {
	case (m.Online || m.Linked) && !m.Asleep():
		return false, time.Time{}
	case CanWakeForWork(m):
		return gaveUp || m.WakeFailures > 0, time.Time{}
	case m.Asleep(), m.WontWake(), m.LidClosed, m.WaitingForLogin(), m.Off():
		return true, time.Time{}
	}
	at = m.OfflineSince.Add(FallbackAfter)
	return !now.Before(at), at
}

// AwayWords says how machine m is away, after its name: "is offline since
// 14:02".
func AwayWords(m model.Machine, now time.Time) string {
	switch {
	case m.LidClosed:
		return "is asleep since " + SinceClock(m.AsleepSince, now) + " (lid closed)"
	case m.WontWake():
		return m.WontWakeWhy()
	case m.Off(), m.WaitingForLogin():
		return "is " + OffState(m, now)
	case CanWakeForWork(m):
		return "didn't wake"
	case m.Asleep():
		return "is " + CantWakeState(m, now)
	}
	return "is " + OfflineState(m, now)
}

// CantWakeState words an asleep machine that Takt can't wake, with the reason
// when the machine itself could be woken.
func CantWakeState(m model.Machine, now time.Time) string {
	s := "asleep since " + SinceClock(m.AsleepSince, now) + " and Takt can't wake it"
	if m.NoWake != "" {
		s += ": " + m.NoWake
	}
	return s
}

// OfflineState is "offline since 14:02", or "offline" for a machine that
// hasn't been there since Takt keeps the time.
func OfflineState(m model.Machine, now time.Time) string {
	if m.OfflineSince.IsZero() {
		return "offline"
	}
	return "offline since " + SinceClock(m.OfflineSince, now)
}

// fallbackNote says why a job runs on fallback machine m, "" when a person
// sent it there.
func fallbackNote(m model.Machine, why FallbackWhy, now time.Time) string {
	var away []string
	for _, a := range why.NoData {
		away = append(away, a.Name+" doesn't have its data")
	}
	for _, a := range why.Able {
		away = append(away, a.Name+" "+AwayWords(a, now))
	}
	if len(away) == 0 {
		return ""
	}
	return "on the fallback machine " + m.Name + ": " + strings.Join(away, ", ")
}

// PlaceableOn is machines less the fallback ones when none of them may take
// j, sized n, now.
func PlaceableOn(machines []model.Machine, j model.Job, n model.Needs, now time.Time) []model.Machine {
	if !slices.ContainsFunc(machines, func(m model.Machine) bool { return m.Fallback }) {
		return machines
	}
	if ok, _ := FallbackFor(machines, nil, j, n, now); ok {
		return machines
	}
	return WithoutFallback(machines)
}

// WithoutFallback is machines less the fallback ones, for a job none of
// them may take.
func WithoutFallback(machines []model.Machine) []model.Machine {
	return slices.DeleteFunc(slices.Clone(machines), func(m model.Machine) bool { return m.Fallback })
}

// CanWakeForWork is WakesForWork with somebody there to send the packet: a
// wait for m ends without a person.
func CanWakeForWork(m model.Machine) bool { return WakesForWork(m) && m.NoWake == "" }

// WakesForWork says whether Takt sends m a wake packet, or runs its wake
// command, for a queued job that fits it: it is asleep, or an auto-sleep
// machine that dropped off on its own (a Mac that went back to sleep after
// a network wake) or was shut down, which Wake-on-LAN may turn on if its
// firmware allows. Never a fallback machine: it helps when it is there.
func WakesForWork(m model.Machine) bool {
	dozed := !m.Online && m.AutoSleep && !m.WaitingForLogin()
	canWake := m.Power != nil && m.Power.Wakeable
	if m.CommandPower {
		canWake = m.AutoSleep
	}
	return (m.Asleep() || dozed) && canWake && !m.Fallback && !m.Paused() && !m.Draining() && !m.WontWake() && !m.LidClosed
}
