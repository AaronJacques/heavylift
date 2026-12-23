package coord

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// dockerLess is m as a probe finds it once its Docker is down: with the
// Docker went what jobs reached through it.
func dockerLess(m model.Machine, setupNote bool) model.Machine {
	m.Docker = nil
	m.Features = slices.DeleteFunc(slices.Clone(m.Features), func(f string) bool {
		return f == "docker" || f == "postgres" || f == "linux-vm" || m.OS == "windows" && f == "linux" || m.OS == "linux" && f == "cuda"
	})
	if setupNote {
		m.Readiness = []model.ReadyItem{{What: "Docker", Detail: "the daemon isn't running", Fix: "sudo systemctl start docker", Blocking: true}}
	}
	return m
}

// goingDown is a coordinator whose win-pc, idle beside an idle fallback
// laptop, lost its Docker a moment ago: the last probe found it without.
func goingDown(t *testing.T, os string, setupNote bool) (c *Coordinator, woke chan string) {
	t.Helper()
	c, _, woke = powerCoord(t)
	on := true
	winPC := model.Machine{Name: "win-pc", OS: os, Arch: "amd64", Online: true, Cores: 16, MemTotalMB: 32768, MemAvailMB: 30000, LinuxVM: &on,
		Features: []string{os, "amd64", "git", "cuda", "docker", "postgres"}, GPUs: []model.GPU{{Vendor: "nvidia", MemMB: 11264, Caps: []string{"cuda"}}},
		Docker: &model.DockerEngine{Platform: "linux/amd64", CPUs: 12, MemMB: 16384, Compose: true, GPU: os == "linux"}}
	if os == "windows" {
		winPC.Features = append(winPC.Features, "linux", "linux-vm")
	}
	laptop := model.Machine{Name: "laptop", OS: "linux", Arch: "amd64", Online: true, Cores: 10, MemTotalMB: 24576, MemAvailMB: 20000,
		Features: []string{"linux", "amd64", "git", "docker", "postgres"}, Docker: &model.DockerEngine{Platform: "linux/amd64", CPUs: 10, MemMB: 24576, Compose: true}}
	for _, m := range []model.Machine{winPC, laptop} {
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.SetFallback("laptop", true, "a test"); err != nil {
		t.Fatal(err)
	}
	c.probeFn = func(context.Context, model.Machine) (model.Machine, error) { return dockerLess(winPC, setupNote), nil }
	for range 2 { // what it could do outlasts more than one probe without Docker
		if err := c.probeRemote(winPC, false); err != nil {
			t.Fatal(err)
		}
	}
	return c, woke
}

// change stores name's record as edit leaves it.
func change(t *testing.T, c *Coordinator, name string, edit func(m *model.Machine)) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	m, _, _ := c.store.GetMachine(name)
	edit(&m)
	if err := c.store.SetSettings(m); err != nil {
		t.Fatal(err)
	}
	if err := c.store.UpsertMachine(m); err != nil {
		t.Fatal(err)
	}
}

func submitContainer(t *testing.T, c *Coordinator, features ...string) model.Job {
	t.Helper()
	j, err := c.Submit(model.Job{Command: "true", Detached: true, SnapshotRef: "refs/takt/snap-1", WorkDir: "/w",
		Container: &model.Container{Image: "debian"}, Needs: model.Needs{Cores: 2, MemMB: 2048, Features: features}})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func statusWait(t *testing.T, c *Coordinator, id string) string {
	t.Helper()
	st, err := c.Status()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range st.Queued {
		if q.ID == id {
			return q.WaitReason
		}
	}
	t.Fatalf("job %s isn't queued", id)
	return ""
}

// A PC that shuts down loses Docker, or WSL 2, a moment before its link. Its
// last probe then said that it runs no containers, so the fallback laptop
// never stood in for it: container jobs were refused, or waited for good.
func TestAMachineThatLostDockerBeforeItsLinkIsStoodInFor(t *testing.T) {
	for name, v := range map[string]struct {
		os   string
		note bool
	}{"linux": {"linux", false}, "linux that says so": {"linux", true}, "windows with WSL 2": {"windows", false}} {
		t.Run(name, func(t *testing.T) {
			c, _ := goingDown(t, v.os, v.note)
			change(t, c, "win-pc", func(m *model.Machine) { m.Online, m.OfflineSince = false, time.Now().Add(-time.Hour) })
			job := submitContainer(t, c, "postgres") // which a worker has through its Docker, too
			c.scheduleTick()
			// No worker is linked here, so its start fails and it waits for the laptop.
			waitFor(t, "the start on the laptop", 10*time.Second, func() bool {
				j, _, _ := c.store.GetJob(job.ID)
				return j.LinkWait == "laptop"
			})
			if v.os == "linux" {
				gpu := submitContainer(t, c, "cuda")
				if why := statusWait(t, c, gpu.ID); !strings.HasPrefix(why, "needs cuda: waits for win-pc, offline since ") {
					t.Errorf("the GPU job says %q", why)
				}
			}
		})
	}
}

// While the machine still answers, it isn't away: the job is taken, waits
// for its Docker, and says so.
func TestAMachineWhoseDockerIsDownIsWaitedFor(t *testing.T) {
	for _, setupNote := range []bool{true, false} {
		c, _ := goingDown(t, "linux", setupNote)
		j := submitContainer(t, c)
		c.scheduleTick()
		if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateQueued {
			t.Fatalf("%s on %s", got.State, got.Machine)
		}
		if why := statusWait(t, c, j.ID); !strings.Contains(why, "Docker") || strings.Contains(why, "laptop") {
			t.Fatalf("it says %q", why)
		}
	}
}

// Asleep, it is woken for the job, as if its Docker had been up to the end.
func TestAMachineThatLostDockerBeforeItsSleepIsWoken(t *testing.T) {
	c, woke := goingDown(t, "windows", false)
	change(t, c, "win-pc", func(m *model.Machine) {
		m.Online, m.AsleepSince, m.AutoSleep, m.Power = false, time.Now().Add(-time.Hour), true, ready()
	})
	submitContainer(t, c)
	c.scheduleTick()
	if n := got(woke); n != "win-pc" {
		t.Fatalf("woke %q", n)
	}
}

// Docker that stays away while the machine is up is gone: someone removed it,
// or it doesn't start any more. Remembered for good, it had Takt wake the
// machine for a container job, find no Docker, let it sleep and wake it
// again, without an end and without saying why. The time counts across
// sleeps, since a machine may be set to sleep before it is up.
func TestAMachineWhoseDockerStaysAwayIsNotWokenAgain(t *testing.T) {
	c, woke := goingDown(t, "windows", false)
	sleep := func(m *model.Machine) {
		m.Online, m.AsleepSince, m.AutoSleep, m.Power = false, time.Now().Add(-time.Hour), true, ready()
	}
	remembered := func() bool {
		m, _, _ := c.store.GetMachine("win-pc")
		return m.WithDocker != nil
	}
	upFor := func(ago time.Duration) { // a probe that long after the last one
		change(t, c, "win-pc", func(m *model.Machine) {
			m.Online, m.AsleepSince, m.LastProbeAt = true, time.Time{}, time.Now().Add(-ago)
		})
		m, _, _ := c.store.GetMachine("win-pc")
		if err := c.probeRemote(m, false); err != nil {
			t.Fatal(err)
		}
	}
	upFor(24 * time.Hour) // nobody asked it meanwhile: that says little
	for range 7 {         // half a minute each: 4.5 minutes in all
		upFor(30 * time.Second)
		change(t, c, "win-pc", sleep)
	}
	if !remembered() {
		t.Fatal("forgotten though its Docker may only be starting")
	}
	waiting := submitContainer(t, c)
	upFor(time.Minute)
	if remembered() {
		t.Fatal("still counted on after minutes online without Docker")
	}
	change(t, c, "win-pc", sleep)
	c.scheduleTick()
	if n := got(woke); n != "" {
		t.Fatalf("woke %q, which has no Docker", n)
	}
	if why := statusWait(t, c, waiting.ID); strings.Contains(why, "waking") || !strings.Contains(why, "laptop") {
		t.Fatalf("the job says %q", why)
	}
}

// Docker back forgets what it was like without, and a Linux VM that someone
// turned off is no Docker that went down.
func TestOnlyADockerThatWentDownIsRemembered(t *testing.T) {
	c, _ := goingDown(t, "windows", false)
	m, _, _ := c.store.GetMachine("win-pc")
	if back := m.LastWithDocker(); back.Docker == nil || back.Docker.MemMB != 16384 || !back.HasFeature("docker") || !back.HasFeature("linux") {
		t.Fatalf("remembered %+v", m.WithDocker)
	}
	if err := c.SetCapabilityFrom("win-pc", "linux_vm", false, "a test"); err != nil {
		t.Fatal(err)
	}
	m, _, _ = c.store.GetMachine("win-pc")
	if off := m.LastWithDocker(); off.Docker != nil || off.HasFeature("docker") {
		t.Fatalf("its Linux VM is off: %+v", off)
	}
	m.Docker = &model.DockerEngine{Platform: "linux/amd64"}
	if m.KeepWithDocker(m, time.Now()); m.WithDocker != nil {
		t.Fatalf("Docker is back: %+v", m.WithDocker)
	}
}
