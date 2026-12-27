package coord

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// waitWords is why a queued job waits: in full (why); the room the
// machines it could use lack, when only room holds it and it asked for
// nothing of its own (room: "workstation: 0 of 24 cores free · gpubox:
// ...", which the dashboard says once for every job waiting on it); and in
// one sentence about the job for the dashboard's queue (short: "Waits for
// 6 free cores", "Waits for 4 GB of memory on a machine with cuda", "Next
// on gpubox", "Waits for mac-builder to wake"; see waitsentence.go).
type waitWords struct {
	why, room, short string
	// away is why without what the job asked for, when it waits for machines
	// that are away: "win-pc: offline since 13:40".
	away string
	// wontWake names the machines it waits for that Takt gave up waking.
	wontWake []string
	// n is what the job reserves once placed: its learned size, clamped.
	n model.Needs
	// person says nothing ends the wait by itself: no machine that could
	// run it is only short of room, asleep or starting. Someone has to turn
	// a setting on, set a machine up or bring one back.
	person bool
}

// waitWordsFor says why queued job j waits. waking is the scheduler's own
// reason when it holds j (for a machine it wakes, or keeps for it).
func waitWordsFor(j model.Job, machines []model.MachineStatus, used map[string]sched.Usage, waking string, history map[string]model.HistoryStats, draining bool, now time.Time) waitWords {
	plain := make([]model.Machine, len(machines))
	for i, m := range machines {
		plain[i] = m.Machine
	}
	// What it will reserve once placed, whatever keeps it waiting: its
	// card shows this beside the reason.
	n := sched.EffectiveNeeds(j, history)
	takes, fallback, why := plain, hasFallback(plain), sched.FallbackWhy{}
	fallbackOK := true
	if fallback {
		if fallbackOK, why = sched.FallbackFor(plain, nil, j, n, now); !fallbackOK {
			takes = sched.WithoutFallback(plain)
		}
	}
	n, clampNote := sched.ClampNeeds(takes, used, j, n, now)
	if draining {
		return waitWords{why: "coordinator draining for restart", short: "Waits for the coordinator to restart", n: n}
	}
	if m, ok := sched.Silent(plain, j, n, now); ok && (waking == "" || strings.HasPrefix(waking, "waking "+m.Name+" (")) {
		w := silentWords(m, now)
		w.n = n
		return w
	}
	if waking != "" {
		return waitWords{why: waking, short: heldSentence(waking), n: n}
	}
	if j.LinkWait != "" && !slices.ContainsFunc(machines, func(m model.MachineStatus) bool { return m.Name == j.LinkWait && m.Online }) {
		short := "waits for " + j.LinkWait + " to reconnect"
		why := j.Reason
		if !strings.HasPrefix(why, short) {
			why = short
		}
		for _, m := range plain {
			if m.Name != j.LinkWait {
				continue
			}
			if state := awayState(m, now); state != "offline" { // since nobody knows when: it says no more
				why = short + ", " + state + strings.TrimPrefix(why, short)
			}
		}
		return waitWords{why: why, short: capFirst(short), n: n}
	}
	w, said := lostDataWords(j, plain, now)
	if !said && fallback {
		w, said = fallbackWords(j, n, plain, fallbackOK, why, now)
	}
	if !said {
		if !fallbackOK {
			machines = slices.DeleteFunc(slices.Clone(machines), func(m model.MachineStatus) bool { return m.Fallback })
		}
		docker := machines
		if len(j.Data) > 0 { // another's Docker is no help without its data
			docker = slices.DeleteFunc(slices.Clone(machines), func(m model.MachineStatus) bool { return !holdsDataOf(m.Machine, j) })
		}
		if w, said = dockerWords(j, n, docker, plain, now); !said {
			w = refusalWords(j, n, machines, used, now)
		}
	}
	w.n = n
	if clampNote != "" {
		w.why, w.room = clampNote+"; "+w.why, ""
	}
	return w
}

// lostDataWords says that no machine that can run j has its data: nothing
// else matters then.
func lostDataWords(j model.Job, machines []model.Machine, now time.Time) (waitWords, bool) {
	lost := lostData(machines, j, now)
	if len(lost.folders) == 0 {
		return waitWords{}, false
	}
	why := lost.why()
	if len(lost.useless) > 0 {
		why += ": " + lost.fix()
	}
	return waitWords{why: why + "; Takt ends the job if that stays so for " + fmt.Sprint(int(noDataFor.Minutes())) + " minutes",
		short: "Waits for its data", person: true}, true
}

// dockerWords says that j waits for the Docker of a machine that had one,
// when no machine that is there, or that jobs are off on, could run it as
// it is: what to do there, and when Takt looks again by itself. A fallback
// machine is named only once that Docker counts as gone, not as starting.
func dockerWords(j model.Job, n model.Needs, takes []model.MachineStatus, all []model.Machine, now time.Time) (waitWords, bool) {
	var without *model.Machine
	for _, m := range takes {
		switch {
		case (m.Online || sched.StoppedFor(m.Machine, j)) && sched.RunsKind(m.Machine, j, n):
			return waitWords{}, false
		case without == nil && m.Docker == nil && m.WithDocker != nil && !m.Paused() && !m.Draining() && sched.RunsKind(m.LastWithDocker(), j, n):
			without = &m.Machine
		}
	}
	if without == nil {
		return waitWords{}, false
	}
	m, label := *without, machineLabelFor(*without)
	gone, until := m.DockerGone(now)
	up := m.Online && !m.Asleep()
	w := waitWords{short: "Waits for Docker on " + label, person: m.WithDocker.OnlineFor >= model.DockerGoneAfter}
	needs := ""
	if asked := askedFeatures(n.Features); len(asked) > 0 {
		needs = "needs " + strings.Join(asked, ", ") + "; "
	}
	w.why = needs + "waits for Docker on " + label + ", which is up without it"
	if !up {
		w.why = needs + "waits for " + label + ", which had no Docker when it was last up (" + sched.SinceClock(m.LastProbeAt, now) + ")"
	}
	if !w.person {
		return w, true
	}
	w.why += ": start Docker there"
	if fix := setupFix(m, "Docker"); fix != "" {
		w.why += " (" + fix + ")"
	}
	standIn := ""
	for _, f := range all {
		if f.Fallback && !sched.UsesGPU(j, n) && sched.RunsKind(f, j, n) {
			standIn = machineLabelFor(f)
			w.why += ", or run the job again with --machine " + standIn
			break
		}
	}
	switch at := sched.SinceClock(until, now); {
	case up || !gone:
	case sched.WakesForWork(m):
		if later := restsUntil(j.UnwaitedSince, until); !later.IsZero() {
			at = sched.SinceClock(later, now)
		}
		w.why += ". Takt wakes " + label + " at " + at + " to look again"
	case standIn != "":
		w.why += ". " + standIn + ", the fallback machine, takes it at " + at + " unless " + label + " is back"
	}
	return w, true
}

// silentAfter is how long a machine that connected may take to answer before
// a wait for it says that someone has to look: its first probe takes seconds.
const silentAfter = 2 * time.Minute

// silentWords says that a job waits for m, which is connected but hasn't
// answered since.
func silentWords(m model.Machine, now time.Time) waitWords {
	label := machineLabelFor(m)
	if m.LinkedSince.IsZero() || now.Sub(m.LinkedSince) < silentAfter {
		return waitWords{why: "waits for " + label + ", which has just connected", short: "Waits for " + label}
	}
	return waitWords{
		why:    fmt.Sprintf("waits for %s, which is connected since %s but doesn't answer: restart Takt or the machine there", label, sched.SinceClock(m.LinkedSince, now)),
		short:  label + " is connected but doesn't answer",
		person: true,
	}
}

// refusalWords words what keeps j from the machines that could run it:
// those online (or stopped) with the features it needs.
func refusalWords(j model.Job, n model.Needs, machines []model.MachineStatus, used map[string]sched.Usage, now time.Time) waitWords {
	asked := askedFeatures(n.Features)
	needs := ""
	if len(asked) > 0 {
		needs = "needs " + strings.Join(asked, ", ")
	}
	// withNeeds puts what the job asked for before s, when it asked.
	withNeeds := func(s, sep string) string {
		if needs == "" {
			return s
		}
		return needs + sep + s
	}

	all := make([]model.Machine, len(machines))
	for i, m := range machines {
		all[i] = m.Machine
	}
	// A machine building its Windows image says so first; then a machine
	// that runs it once one of its settings is on names the command.
	if why, ok := sched.WindowsVMWait(all, n.Features); ok && why != sched.WindowsVMsOff {
		short := "Waits for a Windows image"
		if strings.Contains(why, "can't run Windows VMs yet") {
			short = "Waits for a machine set up for Windows VMs"
		}
		return waitWords{why: why, short: short}
	}
	// A machine that is there and lacks one step comes first, with the command
	// for it, then the ones that are only away. With data folders, more is to
	// say (below).
	if w, ok := awayWords(j, n, all, needs, now); ok && len(j.Data) == 0 {
		if why, ok := settingThere(all, j, n); ok {
			w = afterSetting(why, w)
		}
		return w
	}
	if why, ok := settingWait(all, j, n); ok {
		return waitWords{why: why, short: settingShort, person: true}
	}

	// there says whether m counts as one that could run it: online or
	// stopped, with the features it needs.
	there := func(m model.MachineStatus) bool {
		return (m.Online || sched.StoppedFor(m.Machine, j)) && sched.FeaturesFit(m.Machine, j, n) &&
			(!n.NativeWindows() || sched.NativeWindows(m.Machine)) // windows-native is a placement rule, not a feature
	}
	// Only a machine with its data can take it: what the others are like
	// doesn't matter.
	if len(j.Data) > 0 {
		machines = slices.DeleteFunc(slices.Clone(machines), func(m model.MachineStatus) bool {
			return !holdsDataOf(m.Machine, j) || neverTakes(m.Machine, j, now) != ""
		})
		if !slices.ContainsFunc(machines, there) {
			var names, parts []string
			w := waitWords{person: true}
			for _, m := range machines {
				label, r := machineLabelFor(m.Machine), sched.Refuse(m.Machine, used[m.Name], j, n, now)
				names, parts = append(names, label), append(parts, label+": "+r.String())
				w.person = w.person && !r.Busy
				if m.WontWake() {
					w.wontWake = append(w.wontWake, m.Name)
				}
			}
			w.why = withNeeds("only "+joinAnd(names)+" "+map[bool]string{true: "has", false: "have"}[len(names) == 1]+" its data; "+strings.Join(parts, " · "), "; ")
			w.short = "Waits for " + joinOr(names) + ", which has its data"
			return w
		}
	}

	var could, stopped []model.MachineStatus
	for _, m := range machines {
		isStopped := sched.StoppedFor(m.Machine, j)
		if !there(m) {
			continue
		}
		if isStopped {
			stopped = append(stopped, m)
		} else {
			could = append(could, m)
		}
	}
	// Stopped machines come last: what keeps the others busy says more.
	if len(could) == 0 && len(stopped) > 0 {
		names := make([]string, len(stopped))
		var since []string
		for i, m := range stopped {
			names[i] = machineLabelFor(m.Machine)
			if at := sched.SinceClock(m.PausedSince, now); !slices.Contains(since, at) {
				since = append(since, at)
			}
		}
		// Run jobs here off holds a --here job too (a machine joined
		// --not-used, or one its person stopped): say what turns
		// it on, so a person who sent one there isn't left guessing.
		target, its := "<machine>", "their"
		if len(names) == 1 {
			target, its = names[0], "its"
		}
		return waitWords{
			why:    "waits for " + joinOr(names) + " to run jobs again (" + its + " Run jobs here is off since " + joinAnd(since) + "; takt machine set " + target + " --jobs on turns it on)",
			short:  "Waits for " + joinOr(names) + " to run jobs again",
			person: true,
		}
	}
	could = append(could, stopped...)

	if len(could) == 0 {
		// Pinned (--here, the operator) to a machine that is away: say what
		// it is doing.
		for _, f := range n.Features {
			if !strings.HasPrefix(f, "on:") {
				continue
			}
			for _, m := range machines {
				if m.HasFeature(f) {
					label := machineLabelFor(m.Machine)
					r := sched.Refuse(m.Machine, used[m.Name], j, n, now)
					w := waitWords{
						why:    withNeeds("waits for "+label+": "+r.String(), "; "),
						short:  oneMachineSentence(label, r, n),
						person: !r.Busy,
					}
					if m.WontWake() && !m.Online {
						w.wontWake = []string{m.Name}
					}
					return w
				}
			}
		}
		// Only a machine Takt gave up waking could run it: say that, not
		// "waking" it or "no online machine".
		var wontWake []model.Machine
		for _, m := range machines {
			if m.WontWake() && !m.Online && sched.FeaturesFit(m.Machine, j, n) {
				wontWake = append(wontWake, m.Machine)
			}
		}
		if len(wontWake) > 0 {
			return wontWakeWords(wontWake, needs, now)
		}
		short := "Waits for a machine to come online"
		if needs != "" {
			short = "Waits for a machine with " + joinAnd(asked)
		}
		// A Windows machine that is away, and whose containers' GPU is open or
		// failed its check: name it, and what the check said.
		if on, why, open := sched.AwayGPUWait(all, j, n, now); on != "" {
			short := "Waits for " + on
			if open {
				short += " to wake"
			}
			return waitWords{why: withNeeds("waits for "+on+": "+why, "; "), short: short, person: !open}
		}
		if why, ok := sched.GPUCapWait(all, n.Features); ok {
			return waitWords{why: why, short: short}
		}
		if why, ok := sched.WindowsWait(all, j, n.Features); ok {
			return waitWords{why: why, short: short}
		}
		if len(n.Features) > 0 {
			return waitWords{why: describeNeeds(n.Features, j.Here) + " (no online machine)", short: short, person: true}
		}
		return waitWords{why: "no online machine", short: short, person: true}
	}

	refusals := make([]sched.Refusal, len(could))
	for i, m := range could {
		refusals[i] = sched.Refuse(m.Machine, used[m.Name], j, n, now)
		if refusals[i] == (sched.Refusal{}) {
			refusals[i] = sched.Refusal{State: "has room; starts in a moment", Busy: true}
		}
	}

	// One machine can run it (--here, the operator's pin, or the only one
	// with a feature): name it once.
	if len(could) == 1 {
		r := refusals[0]
		if strings.HasPrefix(r.State, "Linux VM ") || strings.HasPrefix(r.State, "Docker ") {
			r.State = "its " + r.State
		}
		label := machineLabelFor(could[0].Machine)
		return waitWords{
			why:    withNeeds("waits for "+label+": "+sched.Refusal{State: r.State, Need: r.Need}.String(), "; "),
			short:  oneMachineSentence(label, r, n),
			person: !r.Busy,
		}
	}

	// Several could: each one's state, the ones only short of room first
	// (they take it soonest), and what the job needs the first time it
	// differs. The ones that can't take it as things are come last, in
	// short ("laptop: jobs off since 18:01", without what to do about it).
	var parts, roomParts []string
	saidNeed := map[string]bool{}
	for _, busy := range []bool{true, false} {
		for i, m := range could {
			r := refusals[i]
			if r.Busy != busy {
				continue
			}
			label := machineLabelFor(m.Machine)
			state, _, _ := strings.Cut(r.State, "; ")
			if sched.IsUnsealed(r.State) {
				state = r.State // resubmitting is the only way it ever runs there
			}
			part := label + ": " + state
			if r.Need != "" && !saidNeed[r.Need] {
				part += " (needs " + r.Need + ")"
				saidNeed[r.Need] = true
			}
			parts = append(parts, part)
			if r.Busy {
				roomParts = append(roomParts, label+": "+state)
			}
		}
	}
	w := waitWords{why: strings.Join(parts, " · "), person: !slices.ContainsFunc(refusals, func(r sched.Refusal) bool { return r.Busy })}
	if needs == "" && len(roomParts) > 0 {
		w.room = strings.Join(roomParts, " · ")
	}
	w.short = severalSentence(could, refusals, n, asked)
	return w
}

// settingShort is the short sentence for a job that waits for settingWait.
const settingShort = "Waits for machine setup"

// settingThere is settingWait for the machines that are there and take jobs:
// one step, and the job starts.
func settingThere(machines []model.Machine, j model.Job, n model.Needs) (string, bool) {
	return settingWait(slices.DeleteFunc(slices.Clone(machines), func(m model.Machine) bool {
		return !m.Online || m.Asleep() || m.Paused() || m.Draining()
	}), j, n)
}

// afterSetting is w, a wait for machines that are away, behind why, the step
// that another one lacks (settingThere). What Takt wakes needs no person.
func afterSetting(why string, w waitWords) waitWords {
	w.why = why + " · " + w.away
	if w.person {
		w.short = settingShort
	}
	return w
}

// awayWords says which machines could run j, sized n, and since when each is
// away: "needs cuda: win-pc has it, offline since 13:40". needs is what j asked
// for ("needs cuda"), or "". said is false when none ever could, for a job sent
// to one, and when the other reasons say it better: a machine that could run it
// is there, if only with its jobs off, or would be with its secrets sealed anew.
func awayWords(j model.Job, n model.Needs, machines []model.Machine, needs string, now time.Time) (w waitWords, said bool) {
	asked := askedFeatures(n.Features)
	if len(asked) != len(n.Features) {
		return w, false
	}
	machines = slices.Clone(machines)
	for i := range machines {
		machines[i].Fallback = false // those that may not take j are left out already
	}
	able := lastSeenFirst(sched.Able(machines, j, n, now))
	var wontWake []model.Machine
	for _, m := range able {
		if m.Online || sched.StoppedFor(m, j) {
			return w, false
		}
		if m.WontWake() {
			wontWake = append(wontWake, m)
		}
	}
	open := j // sealed to every machine
	open.SealedFor = nil
	for _, m := range sched.Able(machines, open, n, now) {
		if m.Online && sched.IsUnsealed(sched.Refuse(m, sched.Usage{}, j, n, now).State) {
			return w, false
		}
	}
	if on, _, _ := sched.AwayGPUWait(machines, j, n, now); on != "" || len(able) == 0 {
		return w, false // what its containers' GPU lacks says more
	}
	if len(wontWake) == len(able) {
		return wontWakeWords(wontWake, needs, now), true
	}
	it := "it"
	if len(asked) > 1 {
		it = "them"
	}
	has, waits, away := make([]string, len(able)), make([]string, len(able)), make([]string, len(able))
	w.person = true
	for i, m := range able {
		label, state := machineLabelFor(m), awayState(m, now)
		if m.WontWake() {
			state += " and " + m.WontWakeWhy()
		}
		has[i], waits[i], away[i] = label+" has "+it+", "+state, label+", "+state, label+": "+state
		w.person = w.person && !sched.CanWakeForWork(m)
	}
	if w.person {
		w.wontWake = namesOf(wontWake)
	}
	w.why, w.short, w.away = "waits for "+strings.Join(waits, ", or "), "Waits for "+joinOr(labelsOf(able)), strings.Join(away, " · ")
	if needs != "" {
		w.why = needs + ": " + strings.Join(has, "; ")
	}
	if len(able) == 1 {
		w.short = awaySentence(machineLabelFor(able[0]), sched.Refuse(able[0], sched.Usage{}, j, n, now))
	}
	return w, true
}

// lastSeenFirst is machines, all away, with the one that was there last first:
// it is the likeliest to come back. Those that nobody knows of come last.
func lastSeenFirst(machines []model.Machine) []model.Machine {
	seen := func(m model.Machine) (at time.Time) {
		for _, t := range []time.Time{m.AsleepSince, m.ShutDownAt, m.OfflineSince, m.LastProbeAt} {
			if t.After(at) {
				at = t
			}
		}
		return at
	}
	machines = slices.Clone(machines)
	slices.SortStableFunc(machines, func(a, b model.Machine) int { return seen(b).Compare(seen(a)) })
	return machines
}

// awayState is how machine m is away and since when.
func awayState(m model.Machine, now time.Time) string {
	if m.Draining() { // it takes no job once it is back either
		draining := "draining since " + sched.SinceClock(m.DrainingSince, now)
		if m.Linked && !m.Asleep() {
			return draining // it is back, and shows as offline until it answers
		}
		m.DrainingSince = time.Time{}
		return awayState(m, now) + " and " + draining
	}
	switch {
	case m.Asleep() && (m.WontWake() || sched.CanWakeForWork(m)):
		return "asleep since " + sched.SinceClock(m.AsleepSince, now)
	case m.Off():
		return sched.OffState(m, now)
	case !m.Asleep() && !m.WaitingForLogin():
		return sched.OfflineState(m, now)
	}
	return strings.TrimPrefix(sched.AwayWords(m, now), "is ")
}

// wontWakeWords says that a job waits for machines that Takt gave up waking.
func wontWakeWords(machines []model.Machine, needs string, now time.Time) waitWords {
	w := waitWords{short: "Waits for " + joinOr(labelsOf(machines)) + ", which won't wake", person: true}
	w.wontWake = namesOf(machines)
	var away []string
	for _, m := range machines {
		away = append(away, machineLabelFor(m)+", "+awayState(m, now))
	}
	why := "can't be woken by Wake-on-LAN (it didn't come back after " + fmt.Sprint(model.MaxWakeTries) + " tries). Ask the owner to turn it on"
	if len(machines) > 1 {
		why = "can't be woken by Wake-on-LAN (none came back after " + fmt.Sprint(model.MaxWakeTries) + " tries). Ask the owner to turn one on"
	}
	w.away = strings.Join(away, ", or ") + ": " + why
	w.why = "waits for " + w.away
	if needs != "" {
		w.why = needs + "; " + w.why
	}
	return w
}

// shortState is a machine's refusal in a word or two: "full", "asleep",
// "off", "jobs off", "draining".
func shortState(r sched.Refusal) string {
	s := r.State
	switch {
	case strings.HasPrefix(s, "asleep"):
		return "asleep"
	case strings.HasPrefix(s, "can't be woken"):
		return "won't wake"
	case strings.HasPrefix(s, "jobs off"):
		return "jobs off"
	case strings.HasPrefix(s, "draining"):
		return "draining"
	case strings.HasPrefix(s, "offline"):
		return "offline"
	case strings.HasPrefix(s, "off since"):
		return "off"
	case strings.HasPrefix(s, "has room"):
		return "starting"
	case strings.HasPrefix(s, "already tried"):
		return "failed there once"
	case sched.IsUnsealed(s):
		return "joined after its secrets were sealed"
	case sched.IsNoData(s):
		return "doesn't have its data"
	case strings.HasPrefix(s, "runs ") && strings.Contains(s, "Windows VMs already"):
		return fmt.Sprintf("at its %d Windows VMs", sched.MaxWindowsVMs)
	case r.Busy && strings.HasSuffix(s, sched.DiskFullState):
		return "disk full"
	case r.Busy && strings.HasSuffix(s, sched.VMDiskGrowingState):
		return "Linux VM growing its disk"
	case r.Busy && (strings.HasPrefix(s, "Linux VM ") || strings.HasPrefix(s, "its Linux VM ")):
		return "Linux VM full"
	case r.Busy && strings.HasSuffix(s, "memory free right now"):
		// Its reservations may be low: what's short is memory in use
		// outside Takt's jobs, so "full" would read as a contradiction.
		return "low on memory"
	case r.Busy:
		return "full"
	case r.Need != "":
		return "too small"
	}
	return "can't run it"
}

// askedFeatures are the features a job asked for itself, without --here and
// the operator's pin, which the wait reason says by naming the machine.
func askedFeatures(features []string) []string {
	var out []string
	for _, f := range features {
		if !strings.HasPrefix(f, "on:") {
			out = append(out, f)
		}
	}
	return out
}

// joinOr lists names for people: "a", "a or b", "a, b or c".
func joinOr(names []string) string {
	if len(names) <= 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}
