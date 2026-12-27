package coord

import (
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/power"
)

// A job for the PC that was switched off said "needs cuda (no online machine)",
// or named another machine's missing Docker: nobody could tell which computer
// to turn on. The reason names the machine that could run it, and since when it
// is away, without a fallback machine too.
func TestAWaitNamesTheMachineThatIsAway(t *testing.T) {
	now := time.Date(2026, 12, 23, 14, 3, 0, 0, time.Local)
	since := now.Add(-23 * time.Minute) // 13:40
	box := model.Job{ID: "j", SnapshotRef: "s", Container: &model.Container{Source: "Dockerfile"}, Needs: model.Needs{Cores: 2, MemMB: 2048}}
	cuda, both, rocm, sent, lostLink := box, box, box, box, box
	cuda.Needs.Features = []string{"cuda"}
	both.Needs.Features = []string{"cuda", "amd64"}
	rocm.Needs.Features = []string{"rocm"}
	sent.PinMachine, sent.Needs.Features = "win-pc", []string{"on:win-pc"}

	lostLink.LinkWait, lostLink.Reason = "win-pc", "waits for win-pc to reconnect (its link failed as the job was starting: gone)"

	secret := box
	secret.SealedFor = []string{"win-pc"}
	offline := func(m *model.Machine) { m.Online, m.OfflineSince = false, since }
	off := func(m *model.Machine) { m.Online, m.OfflineSince, m.ShutDownAt = false, since, since }
	asleep := func(m *model.Machine) { m.Online, m.AsleepSince = false, since }
	wakeable := func(m *model.Machine) { asleep(m); m.Power = &power.Info{Wakeable: true} }
	lid := func(m *model.Machine) { asleep(m); m.LidClosed = true }
	lost := func(m *model.Machine) { asleep(m); m.WakeFailures = model.MaxWakeTries }
	jobsOff := func(m *model.Machine) { m.PausedSince = since }
	drained := func(m *model.Machine) { offline(m); m.DrainingSince = since }
	noVM := func(m *model.Machine) {
		no := false
		m.OS, m.LinuxVM, m.Docker, m.Features = "darwin", &no, nil, []string{"darwin", "arm64", "git"}
	}
	const jobsOn = "waits for win-pc to run jobs again (its Run jobs here is off since 13:40; takt machine set win-pc --jobs on turns it on)"
	const wontWake = "waits for win-pc, asleep since 13:40: can't be woken by Wake-on-LAN (it didn't come back after 3 tries). Ask the owner to turn it on"

	for name, c := range map[string]struct {
		job        model.Job
		pc         func(*model.Machine)
		second     func(*model.Machine) // another machine like it
		why, short string
		person     bool
	}{
		"offline":               {cuda, offline, nil, "needs cuda: win-pc has it, offline since 13:40", "Waits for win-pc to come back online", true},
		"since nobody knows":    {cuda, func(m *model.Machine) { m.Online = false }, nil, "needs cuda: win-pc has it, offline", "Waits for win-pc to come back online", true},
		"shut down":             {cuda, off, nil, "needs cuda: win-pc has it, off since 13:40", "Waits for win-pc to be turned on", true},
		"asleep":                {cuda, asleep, nil, "needs cuda: win-pc has it, asleep since 13:40 and Takt can't wake it", "Waits for win-pc to wake", true},
		"asleep, Takt wakes it": {cuda, wakeable, nil, "needs cuda: win-pc has it, asleep since 13:40", "Waits for win-pc to wake", false},
		"its lid closed":        {cuda, lid, nil, "needs cuda: win-pc has it, asleep since 13:40 (lid closed)", "Waits for win-pc to wake", true},
		"it won't wake":         {cuda, lost, nil, "needs cuda; " + wontWake, "Waits for win-pc, which won't wake", true},
		"jobs off":              {cuda, jobsOff, nil, jobsOn, "Waits for win-pc to run jobs again", true},
		"jobs off, and gone":    {cuda, func(m *model.Machine) { jobsOff(m); offline(m) }, nil, jobsOn, "Waits for win-pc to run jobs again", true},
		"drained, and gone":     {cuda, drained, nil, "needs cuda: win-pc has it, draining since 13:40", "Waits for win-pc, which is draining", true},
		"it needs two things":   {both, offline, nil, "needs cuda, amd64: win-pc has them, offline since 13:40", "Waits for win-pc to come back online", true},
		"two machines":          {cuda, off, offline, "needs cuda: win-pc has it, off since 13:40; gpubox has it, offline since 13:40", "Waits for win-pc or gpubox", true},
		"sent there":            {sent, offline, nil, "waits for win-pc: offline since 13:40", "Waits for win-pc to come back online", true},
		// mini is there, and has no Docker: that isn't what it waits for.
		"nothing asked":           {box, offline, nil, "waits for win-pc, offline since 13:40", "Waits for win-pc to come back online", true},
		"nothing asked, jobs off": {box, jobsOff, nil, "mini: no Docker daemon · win-pc: jobs off since 13:40", "No machine can run it as things are", true},
		"nothing asked, two":      {box, off, asleep, "waits for win-pc, off since 13:40, or gpubox, asleep since 13:40 and Takt can't wake it", "Waits for win-pc or gpubox", true},
		"nothing asked, no wake":  {box, lost, nil, wontWake, "Waits for win-pc, which won't wake", true},
		// gpubox is there and needs one command: that comes first.
		"another needs a setting": {box, offline, func(m *model.Machine) { noVM(m); m.Arch = "arm64" },
			"its Linux VM for containers is off on gpubox (takt machine set gpubox --linux-vm on) · win-pc: offline since 13:40", "Waits for machine setup", true},
		"another needs a setting, jobs off": {box, jobsOff, noVM, "mini: no Docker daemon · gpubox: it runs container jobs in its Linux VM, which is off (takt machine set gpubox --linux-vm on) · win-pc: jobs off since 13:40",
			"No machine can run it as things are", true},
		"another joined after its secrets were sealed": {secret, offline, func(*model.Machine) {},
			"mini: its secrets were sealed before mini joined; resubmit to use it · gpubox: its secrets were sealed before gpubox joined; resubmit to use it", "No machine can run it as things are", true},
		"its link failed as the job started": {lostLink, offline, nil,
			"waits for win-pc to reconnect, offline since 13:40 (its link failed as the job was starting: gone)", "Waits for win-pc to reconnect", false},
		// Nothing changes where no machine has it, or one is there.
		"no machine has it": {rocm, offline, nil, "needs rocm: no machine has it", "Waits for a machine with rocm", false},
		"another is there":  {cuda, offline, func(*model.Machine) {}, "needs cuda; waits for gpubox: has room; starts in a moment", "Starts on gpubox in a moment", false},
	} {
		pc, _ := pcAndLaptop()
		pc.OS, pc.LinuxVM, pc.Features = "linux", nil, []string{"linux", "amd64", "git", "docker", "cuda", "on:win-pc"}
		second := pc
		second.Name, second.Features = "gpubox", []string{"linux", "amd64", "git", "docker", "cuda"}
		c.pc(&pc)
		fleet := []model.Machine{{Name: "mini", OS: "linux", Coordinator: true, Online: true, Cores: 4, MemTotalMB: 8192, MemAvailMB: 6000, Features: []string{"linux", "git"}}, pc}
		if c.second != nil {
			c.second(&second)
			fleet = append(fleet, second)
		}
		w := waitWordsFor(c.job, statuses(fleet...), nil, "", nil, false, now)
		if w.why != c.why || w.short != c.short || w.person != c.person {
			t.Errorf("%s:\n got %q, %q, person %v\nwant %q, %q, person %v", name, w.why, w.short, w.person, c.why, c.short, c.person)
		}
	}
}

// A machine that is on and lacks one step takes the job sooner than one that
// has been away for weeks: its command stood nowhere once the other was named.
func TestAMachineThatNeedsOneStepComesBeforeTheOnesAway(t *testing.T) {
	now := time.Date(2026, 12, 23, 14, 3, 0, 0, time.Local)
	job := model.Job{ID: "j", SnapshotRef: "s", Container: &model.Container{Source: "Dockerfile"}, Needs: model.Needs{Cores: 2, MemMB: 2048, Features: []string{"cuda"}}}
	pc, laptop := pcAndLaptop()
	pc.OS, pc.Arch, pc.LinuxVM, pc.Features = "linux", "amd64", nil, []string{"linux", "amd64", "git", "docker", "cuda"}
	away := func(name string, d time.Duration) model.Machine {
		m := pc
		m.Name, m.Online, m.OfflineSince = name, false, now.Add(-d)
		return m
	}
	old, newer, never := away("oldbox", 21*24*time.Hour), away("gpubox", time.Hour), away("attic", 0)
	never.OfflineSince = time.Time{}
	dozing := newer
	dozing.OfflineSince, dozing.AsleepSince, dozing.Power = time.Time{}, now.Add(-time.Hour), &power.Info{Wakeable: true}
	noDocker := pc
	noDocker.Docker, noDocker.Features = nil, []string{"linux", "amd64", "git", "cuda"}
	noDocker.Readiness = []model.ReadyItem{{What: "Docker", Detail: "isn't running", Fix: "sudo systemctl start docker", Blocking: true}}
	stopped := noDocker
	stopped.PausedSince = now.Add(-time.Hour)
	const step = "needs cuda: win-pc needs setup: Docker isn't usable yet (sudo systemctl start docker)"
	for name, c := range map[string]struct {
		fleet      []model.Machine
		why, short string
		person     bool
	}{
		"one away":            {[]model.Machine{old, noDocker}, step + " · oldbox: offline since 2 Dec 14:03", "Waits for machine setup", true},
		"the last seen first": {[]model.Machine{never, old, noDocker, newer}, step + " · gpubox: offline since 13:03 · oldbox: offline since 2 Dec 14:03 · attic: offline", "Waits for machine setup", true},
		"Takt wakes one":      {[]model.Machine{noDocker, dozing}, step + " · gpubox: asleep since 13:03", "Waits for gpubox to wake", false},
		"beside a fallback machine": {[]model.Machine{old, noDocker, newer, laptop},
			step + " · waits for gpubox, offline since 13:03, or oldbox, offline since 2 Dec 14:03; the fallback machine laptop runs no GPU jobs", "Waits for machine setup", true},
		"none lacks a step": {[]model.Machine{never, old, newer}, "needs cuda: gpubox has it, offline since 13:03; oldbox has it, offline since 2 Dec 14:03; attic has it, offline",
			"Waits for gpubox, oldbox or attic", true},
		// Its jobs are off too: more than one step.
		"its jobs are off": {[]model.Machine{old, stopped}, "needs cuda: oldbox has it, offline since 2 Dec 14:03", "Waits for oldbox to come back online", true},
	} {
		w := waitWordsFor(job, statuses(c.fleet...), nil, "", nil, false, now)
		if w.why != c.why || w.short != c.short || w.person != c.person {
			t.Errorf("%s:\n got %q, %q, person %v\nwant %q, %q, person %v", name, w.why, w.short, w.person, c.why, c.short, c.person)
		}
	}
}
