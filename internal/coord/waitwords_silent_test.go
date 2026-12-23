package coord

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// A machine that is connected but answers nothing holds up its jobs without
// an end. The reason says so, whether or not there is a fallback machine
// and whatever Takt meant to wake, and asks for a person after two minutes.
func TestAConnectedMachineThatNeverAnswersIsSaid(t *testing.T) {
	now := time.Now()
	machine := func(name string, edit func(m *model.Machine)) model.Machine {
		m := model.Machine{Name: name, OS: "linux", Arch: "amd64", Cores: 16, MemTotalMB: 32768, MemAvailMB: 30000, Features: []string{"linux", "amd64"}}
		edit(&m)
		return m
	}
	silent := func(since time.Duration) model.Machine {
		return machine("win-pc", func(m *model.Machine) {
			m.Linked, m.LinkedSince, m.AutoSleep, m.Power = true, now.Add(-since), true, ready()
		})
	}
	laptop := machine("laptop", func(m *model.Machine) { m.Online, m.Linked, m.Fallback = true, true, true })
	asleep := machine("mac-builder", func(m *model.Machine) { m.AsleepSince, m.AutoSleep, m.Power = now.Add(-time.Hour), true, ready() })
	job := model.Job{ID: "a", Needs: model.Needs{Cores: 2, MemMB: 2048}}
	wakes := "waking win-pc (no awake machine has room)"
	const soon, stuck = "which has just connected", "but doesn't answer"
	for name, tc := range map[string]struct {
		machines []model.Machine
		waking   string
		want     string
	}{
		"just connected":                 {[]model.Machine{silent(time.Second), laptop}, "", soon},
		"just connected, alone":          {[]model.Machine{silent(time.Second)}, wakes, soon},
		"for hours":                      {[]model.Machine{silent(6 * time.Hour), laptop}, "", stuck},
		"for hours, alone":               {[]model.Machine{silent(6 * time.Hour)}, "", stuck},
		"for hours, said to be woken":    {[]model.Machine{silent(6 * time.Hour), laptop}, wakes, stuck},
		"while another one is woken":     {[]model.Machine{silent(6 * time.Hour), asleep}, "waking mac-builder (no awake machine has room)", "waking mac-builder"},
		"while another one could run it": {[]model.Machine{silent(6 * time.Hour), machine("server", func(m *model.Machine) { m.Online, m.Linked = true, true })}, "", ""},
	} {
		w := waitWordsFor(job, statuses(tc.machines...), nil, tc.waking, nil, false, now)
		if !strings.Contains(w.why, tc.want) || tc.want == "" && strings.Contains(w.why, "win-pc") || w.person != (tc.want == stuck) {
			t.Errorf("%s: %q, needs a person: %v", name, w.why, w.person)
		}
	}
}
