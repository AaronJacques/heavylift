package coord

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// DataPlan says where the data folders of a job about to be submitted go.
type DataPlan struct {
	// Machine is the one they go to, or are on, and Side where on it
	// (model.DataOnHost, model.DataInVM). "" while no machine can take
	// them: Wait says why, and asking again later may answer another.
	Machine string `json:"machine,omitempty"`
	Side    string `json:"side,omitempty"`
	// Held: Machine has all of them already, so nothing is sent, and the
	// job is submitted even while Machine is away.
	Held bool `json:"held,omitempty"`
	// WindowsNames: the job runs on Windows itself, so the files need names
	// Windows takes, and room for a copy of the job's own besides.
	WindowsNames bool `json:"windows_names,omitempty"`
	// SelfSide is where the submitting machine keeps them when it could run
	// the job too, though another is asked first; never for a job that uses
	// a GPU.
	SelfSide string `json:"self_side,omitempty"`
	// Self is the submitting machine.
	Self string `json:"self,omitempty"`
	// Away is why the machines that would get them first don't, when they go
	// to the submitting one or a fallback one.
	Away string `json:"away,omitempty"`
	Wait string `json:"wait,omitempty"`
	// Waking: Machine sleeps, and Takt is waking it.
	Waking bool `json:"waking,omitempty"`
}

// errDataInWindowsVM is why a job with data folders runs in no Windows VM.
var errDataInWindowsVM = errors.New(sched.NoDataInWindowsVMs)

// dataPlace is a machine that can run a job once its data is there.
type dataPlace struct {
	m    model.Machine
	side string
	has  int  // of the job's data sets
	here bool // awake
}

// PlanData says where the data folders of j go, before it is submitted: j.Data
// holds them, or nothing yet, to learn whether j can run and to wake a
// machine for it before its files are read. It refuses a j that Submit would.
func (c *Coordinator) PlanData(j model.Job) (DataPlan, error) {
	if j.Here {
		return DataPlan{}, &statusError{http.StatusBadRequest, "a --here job has its data folders already"}
	}
	if err := checkData(&j); err != nil {
		return DataPlan{}, err
	}
	if j.Kind == "" {
		j.Kind = normalizeKind(j.Command)
	}
	j.Family = jobFamily(j)
	j.State = model.StateQueued
	if j.SnapshotRef == "" { // it gets one before it is submitted
		j.RepoID, j.SnapshotRef = "data", "refs/takt/data"
	}
	machines, _, err := c.placeSubmitted(&j)
	if err != nil {
		return DataPlan{}, err
	}
	self := j.Submitter
	if self == "" {
		self = c.selfName()
	}
	history, _ := c.store.LoadHistoryStats()
	now := time.Now()
	n := sched.EffectiveNeeds(j, history)
	places, old, vms := dataPlaces(machines, j, n, now)
	if len(places)+len(old) == 0 && vms {
		return DataPlan{}, errDataInWindowsVM
	}
	plan := DataPlan{Self: self}
	for _, p := range places {
		if p.m.Name == self && !sched.UsesGPU(j, n) {
			plan.SelfSide = p.side
		}
	}
	want := len(dataIDs(j))
	best := bestDataPlace(places, want, self)
	if best == nil {
		plan.Wait = dataWait(places, old, j)
		if plan.Wait == "" {
			plan.Wait = c.waitWithoutData(j, machines, history, now)
		}
		return plan, nil
	}
	plan.Machine, plan.Side = best.m.Name, best.side
	if best.m.Name == self || best.m.Fallback {
		plan.Away = dataWait(slices.DeleteFunc(slices.Clone(places), func(p dataPlace) bool { return p.here || p.m.Name == best.m.Name }), old, j)
	}
	plan.Held = want > 0 && best.has == want
	plan.WindowsNames = sched.NativeWindows(best.m) && best.side == model.DataOnHost
	if plan.Held {
		return plan, nil // the job wakes it
	}
	if want > 0 {
		c.data.expect(plan.Machine, now)
	}
	if !best.here {
		plan.Waking, plan.Wait = true, "waking "+plan.Machine
		c.wakeForData(plan.Machine, now)
	}
	return plan, nil
}

func dataIDs(j model.Job) map[string]bool {
	ids := map[string]bool{}
	for _, d := range j.Data {
		ids[d.ID] = true
	}
	return ids
}

// dataPlaces are the machines that can run j, sized n, once they are awake,
// idle and have its data, and by name those that could with a newer worker.
// vms says one could only in a Windows VM.
func dataPlaces(machines []model.Machine, j model.Job, n model.Needs, now time.Time) (places []dataPlace, old []string, vms bool) {
	ids := dataIDs(j)
	j.Data, j.TriedMachines = nil, nil
	least := n // what a job bigger than any machine runs with (sched.ClampNeeds)
	least.MemMB, least.Cores = min(n.MemMB, sched.MinLearnedMemMB), 1
	for _, n := range []model.Needs{n, least} {
		places, old, vms = nil, nil, false
		for _, m := range machines {
			awake := m
			awake.Online, awake.AsleepSince, awake.ShutDownAt = true, time.Time{}, time.Time{}
			awake.LidClosed, awake.WakeFailures = false, 0
			switch {
			case !sched.MachineFitsStatic(sched.OnceGPUChecked(awake, now), j, n, now) || m.Fallback && sched.UsesGPU(j, n):
			case sched.InWindowsVM(m, j):
				vms = true
			case !m.HasFeature(model.DataFeature):
				old = append(old, m.Name)
			default:
				side := sched.DataSide(m, j)
				places = append(places, dataPlace{m: m, side: side, has: hasData(m, side, ids), here: m.Online && !m.Asleep()})
			}
		}
		if len(old) > 0 || vms || slices.ContainsFunc(places, func(p dataPlace) bool { return !p.m.Fallback }) {
			break // a regular machine takes it with less before a fallback one does
		}
	}
	return places, old, vms
}

// bestDataPlace is where data goes: a machine that has all of it, awake or
// not; else the awake one that has the most of it; else one Takt can wake.
// The machine it comes from is only asked when there is no other, and a
// fallback one after that, even when it has it all: the work would never go
// back to the regular ones otherwise.
func bestDataPlace(places []dataPlace, want int, self string) *dataPlace {
	const none = 5
	rank := func(p dataPlace) int {
		held := want > 0 && p.has == want
		switch {
		case p.m.Fallback && (p.here || held && p.m.Name != self):
			return 4
		case p.m.Name == self && p.here:
			return 3
		case p.m.Name == self || p.m.Fallback:
			return none
		case held:
			return 0
		case p.here:
			return 1
		case sched.WakesForWork(p.m):
			return 2
		}
		return none
	}
	places = slices.Clone(places)
	slices.SortStableFunc(places, func(a, b dataPlace) int {
		cost := func(p dataPlace) int {
			switch {
			case p.here:
				return 0
			case !p.m.CommandPower:
				return 1
			}
			return 2 // its wake command may cost money
		}
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(cost(a), cost(b)), cmp.Compare(b.has, a.has))
	})
	if len(places) == 0 || rank(places[0]) == none {
		return nil
	}
	return &places[0]
}

// wakeForData wakes the machine for data about to be sent there, unless Takt
// just did.
func (c *Coordinator) wakeForData(name string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.wokeAt[name]; ok && now.Sub(t) < rewakeAfter {
		return
	}
	if c.wokeAt == nil {
		c.wokeAt = map[string]time.Time{}
	}
	c.wokeAt[name] = now
	wake := c.Wake
	if c.wakeFn != nil {
		wake = c.wakeFn
	}
	fmt.Fprintf(os.Stderr, "takt: waking %s for a job's data\n", name)
	go func() {
		if _, err := wake(context.Background(), name); err != nil {
			fmt.Fprintf(os.Stderr, "takt: %v\n", err)
		}
	}()
}

// dataWait is why the data of j can't go anywhere now, when machines could
// run j but are away or have an old worker.
func dataWait(places []dataPlace, old []string, j model.Job) string {
	folders := dataNames(j)
	var why []string
	for _, p := range places {
		state := "is offline"
		switch {
		case p.m.LidClosed:
			state = "is asleep (its lid is closed)"
		case p.m.WontWake():
			state = p.m.WontWakeWhy()
		case p.m.Asleep():
			state = "is asleep and Takt can't wake it"
		}
		why = append(why, p.m.Name+" "+state+" and doesn't have "+folders)
	}
	for _, name := range old {
		why = append(why, name+" "+sched.TooOldForData)
	}
	return strings.Join(why, "; ")
}

// waitWithoutData is why j would wait if it needed no data.
func (c *Coordinator) waitWithoutData(j model.Job, machines []model.Machine, history map[string]model.HistoryStats, now time.Time) string {
	j.Data = nil
	running, _ := c.store.ListJobsByStates(model.StateRunning)
	var ms []model.MachineStatus
	for _, m := range machines {
		if m.EphemeralJob == "" {
			ms = append(ms, model.MachineStatus{Machine: m})
		}
	}
	return waitWordsFor(j, ms, sched.UsageOf(machines, running, history, now), "", history, false, now).why
}

// dataNames names the data folders of j for people.
func dataNames(j model.Job) string {
	names := slices.Clone(j.DataDirs)
	if len(j.Data) > 0 {
		names = nil
		for _, d := range j.Data {
			names = append(names, d.Path)
		}
	}
	if len(names) == 0 {
		return "its data folders"
	}
	return joinAnd(names)
}

// noDataFor is how long a queued job waits while no machine has its data. A
// probe may leave a set out for a moment, and a machine may be on its way
// back into the fleet.
const noDataFor = 5 * time.Minute

// failWithoutDataLocked is queued without the jobs whose data no machine that
// can run them has any more: only their submitters can send it again. It ends
// those.
func (c *Coordinator) failWithoutDataLocked(machines []model.Machine, queued []model.Job, now time.Time) []model.Job {
	since := map[string]time.Time{}
	kept := queued[:0]
	for _, j := range queued {
		if lost := lostData(machines, j, now); len(lost.folders) > 0 {
			t, ok := c.noDataSince[j.ID]
			if !ok {
				t = now
			}
			if now.Sub(t) >= noDataFor {
				c.failUnplaceableLocked(j, lost.why()+": "+lost.fix())
				continue
			}
			since[j.ID] = t
		}
		kept = append(kept, j)
	}
	c.noDataSince = since
	return kept
}

// lostFolders are the data folders of a job that none of the machines that
// can run it has any more.
type lostFolders struct {
	folders []string
	// useless are the machines that have some of them and can never run the
	// job, and whyNot why.
	useless, whyNot []string
}

// lostData are the data folders of j that keep it from every machine for
// good: when none of those that can run it has them all, the ones none of
// them has, or all when each is somewhere. A machine that is away, or that
// someone has to set up or turn on, still has them.
func lostData(machines []model.Machine, j model.Job, now time.Time) (lost lostFolders) {
	if len(j.Data) == 0 {
		return lost
	}
	var able []model.Machine
	never := map[string]string{}
	for _, m := range machines {
		if why := neverTakes(m, j, now); why != "" {
			never[m.Name] = why
		} else if able = append(able, m); holdsDataOf(m, j) {
			return lost
		}
	}
	one := func(d model.DataSet) model.Job {
		j := j
		j.Data = []model.DataSet{d}
		return j
	}
	gone := slices.DeleteFunc(slices.Clone(j.Data), func(d model.DataSet) bool {
		return slices.ContainsFunc(able, func(m model.Machine) bool { return holdsDataOf(m, one(d)) })
	})
	if len(gone) == 0 {
		gone = j.Data
	}
	for _, d := range gone {
		lost.folders = append(lost.folders, d.Path)
	}
	for _, m := range machines {
		if why := never[m.Name]; why != "" && slices.ContainsFunc(gone, func(d model.DataSet) bool { return holdsDataOf(m, one(d)) }) {
			lost.useless, lost.whyNot = append(lost.useless, machineLabelFor(m)), append(lost.whyNot, why)
		}
	}
	return lost
}

func holdsDataOf(m model.Machine, j model.Job) bool {
	return m.EphemeralJob == "" && sched.NoDataFor(m, j) == ""
}

// neverTakes says why m can never run j, its data aside, whatever runs there
// and whatever someone sets up or turns on: "" when it may.
func neverTakes(m model.Machine, j model.Job, now time.Time) string {
	j.Data = nil
	m = m.LastWithDocker() // it may be back
	switch gpu := m.TotalGPUMemMB(j.Needs.Features...); {
	case len(m.Features) == 0:
		return "" // not probed yet: it may run anything
	case j.SealedFor != nil && !slices.Contains(j.SealedFor, m.Name):
		return sched.UnsealedFor(m.Name)
	case j.PinMachine != "" && !m.HasFeature("on:"+j.PinMachine):
		return "it was sent to " + j.PinMachine
	case m.Fallback && sched.UsesGPU(j, j.Needs):
		return "a fallback machine runs no GPU jobs"
	case gpu > 0 && gpu < j.Needs.GPUMemMB:
		return fmt.Sprintf("has %s GPU memory in all, needs %s", sched.GB(gpu), sched.GB(j.Needs.GPUMemMB))
	case j.Container != nil && len(j.Container.Compose) > 0 && m.Docker != nil && !m.Docker.Compose:
		return sched.RefuseIdle(m, j, now).String()
	}
	if available, route := machineRoute(m, j); available != nil || route != nil {
		return ""
	}
	return sched.RefuseIdle(m, j, now).String()
}

// why says that the folders are lost, and where they are for nothing.
func (l lostFolders) why() string {
	folders := joinAnd(l.folders)
	switch len(l.useless) {
	case 0:
		return "no machine has " + folders + " any more"
	case 1:
		return "only " + l.useless[0] + " has " + folders + ", and it can't run this job (" + l.whyNot[0] + ")"
	}
	var each []string
	for i, name := range l.useless {
		each = append(each, name+": "+l.whyNot[i])
	}
	return "only " + joinAnd(l.useless) + " have " + folders + ", and they can't run this job (" + strings.Join(each, " · ") + ")"
}

// fix is what brings the folders back.
func (l lostFolders) fix() string {
	if len(l.useless) > 0 {
		return "run it again, and Takt sends " + joinAnd(l.folders) + " to a machine that can"
	}
	return "run it again, and Takt sends it again"
}

// sentLine is what j's log says of a data folder before the job runs. The
// files it counts after "checked" are all of those.
func sentLine(d model.DataSet) string {
	line := fmt.Sprintf("%s: %d files (%s) checked, %d sent (%s), %d already there",
		d.Path, d.Files, model.DataSize(d.Bytes), d.SentFiles, model.DataSize(d.SentBytes), max(d.Files-d.SentFiles-d.Repeated, 0))
	if d.Repeated > 0 {
		line += fmt.Sprintf(", %d empty or the same as another", d.Repeated)
	}
	return line
}
