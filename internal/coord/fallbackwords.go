package coord

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// What people are told about fallback machines: why a job waits although
// one is idle, why one can't take a job its regular machines are away for,
// and why a job only one could ever run is refused.

// refuseFallback says why j can't be queued because of a fallback machine,
// or "": it was sent to one and uses a GPU, or no other machine could ever
// run it, now or after a change, and nobody sent it there.
func refuseFallback(machines []model.Machine, j model.Job) string {
	if j.Here {
		return ""
	}
	gpu := sched.UsesGPU(j, j.Needs)
	var only []string
	for _, m := range machines {
		switch {
		case m.EphemeralJob != "":
		case j.PinMachine != "":
			if m.Fallback && gpu && m.HasFeature("on:"+j.PinMachine) {
				return machineLabelFor(m) + " is a fallback machine, which runs no GPU jobs: leave --machine out"
			}
		default:
			runs := len(m.Features) == 0 // not probed yet: it may run anything
			if !runs {
				available, route := machineRoute(m.LastWithDocker(), j) // its Docker may be back
				runs = available != nil || route != nil
			}
			if runs && !m.Fallback {
				return ""
			}
			if runs {
				only = append(only, machineLabelFor(m))
			}
		}
	}
	if len(only) == 0 {
		return ""
	}
	name, are, use := only[0], "it is a fallback machine", "use --machine "+only[0]+", or --here for this checkout"
	if len(only) > 1 {
		name, are = joinAnd(only), "they are fallback machines"
	}
	if gpu {
		are, use = are+", which runs no GPU jobs", "use --here for this checkout"
		if len(only) > 1 {
			are = "they are fallback machines, which run no GPU jobs"
		}
	}
	return fmt.Sprintf("only %s can run this, and %s: %s", name, are, use)
}

// fallbackWords says why j waits, sized n, when that has to do with a
// fallback machine: every regular machine that could run it is away, or
// about to count as away. ok is what sched.FallbackFor said. said is false
// when the other reasons say it better.
func fallbackWords(j model.Job, n model.Needs, machines []model.Machine, ok bool, why sched.FallbackWhy, now time.Time) (w waitWords, said bool) {
	if j.Here || j.PinMachine != "" || len(why.Able) == 0 {
		if refused := refuseFallback(machines, j); refused != "" {
			return waitWords{why: refused, short: "Only a fallback machine can run it", person: true}, true
		}
		return waitWords{}, false
	}
	if len(why.Waiting) > 0 && why.Until.IsZero() {
		return waitWords{}, false // one is there, or being woken: it waits for that one
	}
	why.Able, why.Waiting = lastSeenFirst(why.Able), lastSeenFirst(why.Waiting)
	var away, labels []string
	for _, m := range why.Able {
		label := machineLabelFor(m)
		labels = append(labels, label)
		away = append(away, label+" "+sched.AwayWords(m, now))
		if m.WontWake() && !m.Online {
			w.wontWake = append(w.wontWake, m.Name)
		}
	}
	if why.GPU {
		var names []string
		for _, m := range machines {
			if m.Fallback {
				names = append(names, machineLabelFor(m))
			}
		}
		w.why = "waits for " + awayList(why.Able, now) + "; the fallback machine " + names[0] + " runs no GPU jobs"
		if len(names) > 1 {
			w.why = "waits for " + awayList(why.Able, now) + "; the fallback machines " + joinAnd(names) + " run no GPU jobs"
		}
		w.short, w.person = "Waits for "+joinOr(labels), true
		if len(why.Able) == 1 {
			w.short = awaySentence(labels[0], sched.Refuse(why.Able[0], sched.Usage{}, j, n, now))
		}
		if step, ok := settingThere(sched.WithoutFallback(machines), j, n); ok {
			w.why, w.short = step+" · "+w.why, settingShort
		} else if asked := askedFeatures(n.Features); len(asked) > 0 {
			w.why = "needs " + strings.Join(asked, ", ") + ": " + w.why
		}
		return w, true
	}

	// The first that takes it, or would once it has room, else why not.
	refused := ""
	for _, m := range machines {
		if !m.Fallback {
			continue
		}
		label := machineLabelFor(m)
		r := sched.Refuse(m, sched.Usage{}, j, n, now)
		if r.Busy || r == (sched.Refusal{}) {
			if ok {
				return waitWords{}, false
			}
			at := sched.SinceClock(why.Until, now)
			w.why = fmt.Sprintf("waits for %s; %s, the fallback machine, takes it at %s unless %s is back", awayList(why.Waiting, now), label, at, joinOr(labelsOf(why.Waiting)))
			w.short = fmt.Sprintf("Waits for %s; %s takes it at %s", joinOr(labelsOf(why.Waiting)), label, at)
			return w, true
		}
		if refused == "" {
			refused = label + " can't take it: " + sched.Refusal{State: r.State, Need: r.Need}.String()
			w.short = "Waits for " + joinOr(labels) + "; " + label + " can't take it"
		}
	}
	w.why, w.person = joinAnd(away)+", and "+refused, true
	return w, true
}

// awayList is machines with how each is away: "win-pc, offline since 14:02".
func awayList(machines []model.Machine, now time.Time) string {
	parts := make([]string, len(machines))
	for i, m := range machines {
		how, is := strings.CutPrefix(sched.AwayWords(m, now), "is ")
		if !is {
			how = "which " + how
		}
		parts[i] = machineLabelFor(m) + ", " + how
	}
	return strings.Join(parts, ", or ")
}

// standIns are the fallback machines that take jobs now, for regular machine
// m: asleep with its jobs off or draining, m counts as away, as Takt doesn't
// wake it for work, and they may take its jobs that use no GPU
// (sched.FallbackFor).
func standIns(machines []model.Machine, m model.Machine) (names []string) {
	if m.Coordinator || m.Fallback {
		return nil // it never sleeps, or nothing stands in for it
	}
	for _, f := range machines {
		if f.Fallback && f.Online && !f.Asleep() && !f.Paused() && !f.Draining() {
			names = append(names, machineLabelFor(f))
		}
	}
	return names
}

func namesOf(machines []model.Machine) (out []string) {
	for _, m := range machines {
		out = append(out, m.Name)
	}
	return out
}

func labelsOf(machines []model.Machine) []string {
	out := make([]string, len(machines))
	for i, m := range machines {
		out[i] = machineLabelFor(m)
	}
	return out
}

// hasFallback says whether any of machines is a fallback machine.
func hasFallback(machines []model.Machine) bool {
	return slices.ContainsFunc(machines, func(m model.Machine) bool { return m.Fallback })
}
