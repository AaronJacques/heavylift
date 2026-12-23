//go:build !windows

package simfleet

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/coord"
	"takt.now/takt/internal/model"
)

// pastTheWaits is longer than a simulated coordinator waits for a machine
// that went away without a word: sched.FallbackAfter, coord.LinkReattachWait.
const pastTheWaits = 7 * time.Second

// fallbackFleet is a PC and a laptop that is its fallback machine and runs
// container jobs, too. Nobody is at the laptop: it would throttle its jobs.
func fallbackFleet(t *testing.T) *Fleet {
	t.Helper()
	l := Laptop()
	l.LinuxVM = true
	l.Probe.Features = append(l.Probe.Features, "linux-vm", "linux", "docker")
	l.Probe.Docker = &model.DockerEngine{Platform: "linux/arm64", CPUs: 8, MemMB: 18 << 10, Compose: true}
	f := Start(t, WinPC(), l)
	set(t, f, "laptop", "--fallback", "on")
	set(t, f, "laptop", "--interactive", "off")
	return f
}

func set(t *testing.T, f *Fleet, machine string, flags ...string) string {
	t.Helper()
	out, err := f.takt("", append([]string{"machine", "set", machine}, flags...)...)
	if err != nil {
		t.Fatal(err, out)
	}
	return out
}

func online(t *testing.T, f *Fleet, machine string, want bool) {
	t.Helper()
	eventually(t, patience, "news of "+machine+"'s link", func() bool {
		m, err := f.Machine(machine)
		must(t, err)
		return m.Online == want
	})
}

// jobOf is the job that runs the counting job name.
func jobOf(t *testing.T, f *Fleet, name string) model.Job {
	t.Helper()
	c := count(t, f, name)
	if len(c.Jobs) != 1 {
		t.Fatalf("%s started %d times", name, len(c.Jobs))
	}
	j, err := f.Job(c.Jobs[0])
	must(t, err)
	return j
}

func held(t *testing.T, f *Fleet, machine string) {
	t.Helper()
	eventually(t, patience, "word that "+machine+"'s job is held", func() bool {
		st, err := f.status()
		must(t, err)
		return len(st.Running) == 1 && strings.HasPrefix(st.Running[0].WaitReason, machine+" is offline since ") &&
			strings.Contains(st.Running[0].WaitReason, "Takt doesn't start it twice")
	})
}

// jobsOffOnADeadLink turns machine's jobs off just after its network went,
// while its link still looks up, and waits until its job is held there.
func jobsOffOnADeadLink(t *testing.T, f *Fleet, machine string) {
	t.Helper()
	must(t, f.Net(machine, Hole))
	if out := set(t, f, machine, "--jobs", "off"); !strings.Contains(out, "went back to the queue") {
		t.Fatalf("the link was gone already, so this shows nothing: %s", out)
	}
	held(t, f, machine)
}

// A PC with auto-sleep drops off right as its jobs go off. With nothing to
// do it would show asleep half a minute later, and the laptop would start
// the job that still runs there.
func TestAPCThatSleepsByItselfKeepsAJobTaktCouldNotStop(t *testing.T) {
	t.Parallel()
	f := fallbackFleet(t)
	set(t, f, "win-pc", "--auto-sleep", "on")
	r := submit(t, f, "", "dozing", 100)
	beating(t, f, "dozing")
	if j := jobOf(t, f, "dozing"); j.Machine != "win-pc" {
		t.Fatalf("it runs on %s: %s", j.Machine, j.PlaceNote)
	}
	jobsOffOnADeadLink(t, f, "win-pc")
	time.Sleep(coord.DozedAfter + 5*time.Second)
	m, err := f.Machine("win-pc")
	must(t, err)
	if c := count(t, f, "dozing"); c.Starts != 1 || m.Asleep() {
		t.Fatalf("%d starts, and the PC is asleep: %v", c.Starts, m.Asleep())
	}
	held(t, f, "win-pc")
	must(t, f.Net("win-pc", Up))
	ranOnce(t, f, r, "dozing", 100)
	if j := jobOf(t, f, "dozing"); j.Machine != "win-pc" || j.Requeues != 0 {
		t.Fatalf("it ended on %s after %d requeues", j.Machine, j.Requeues)
	}
}

// The PC is away: the laptop takes its jobs, never those that use a GPU, and
// not the one it runs. A PC that is there keeps its own, full or silent.
func TestFallbackMachineStandsInForThePC(t *testing.T) {
	t.Parallel()
	f := fallbackFleet(t)

	t.Run("AFullPCKeepsItsJobs", func(t *testing.T) {
		big := submit(t, f, "laptop", "big", 60, "--mem", "14g")
		beating(t, f, "big")
		r := submit(t, f, "laptop", "full", 2, "--mem", "14g")
		time.Sleep(pastTheWaits)
		if a, b := count(t, f, "full"), count(t, f, "big"); a.Starts != 0 || b.Ends != 0 {
			t.Fatalf("%d starts beside a job that ended %d times\n%s", a.Starts, b.Ends, &r.out)
		}
		ranOnce(t, f, big, "big", 60)
		ranOnce(t, f, r, "full", 2)
		if j := jobOf(t, f, "full"); j.Machine != "win-pc" {
			t.Fatalf("it ran on %s: %s", j.Machine, j.PlaceNote)
		}
	})
	t.Run("AJobOfALostPCRunsOnce", func(t *testing.T) {
		r := submit(t, f, "laptop", "held", 60)
		beating(t, f, "held")
		must(t, f.Net("win-pc", Cut))
		held(t, f, "win-pc")
		time.Sleep(pastTheWaits)
		if c := count(t, f, "held"); c.Starts != 1 {
			t.Fatalf("%d starts", c.Starts)
		}
		must(t, f.Net("win-pc", Up))
		ranOnce(t, f, r, "held", 60)
	})
	t.Run("TheLaptopTakesOverAndAGPUJobWaits", func(t *testing.T) {
		online(t, f, "win-pc", true)
		must(t, f.Net("win-pc", Cut))
		online(t, f, "win-pc", false)
		gpu := submit(t, f, "laptop", "gpu", 2, "--feature", "cuda")
		r := submit(t, f, "laptop", "overtaken", 3)
		ranOnce(t, f, r, "overtaken", 3)
		if j := jobOf(t, f, "overtaken"); j.Machine != "laptop" || !strings.HasPrefix(j.PlaceNote, "on the fallback machine laptop: win-pc is offline since ") {
			t.Fatalf("it ran on %s: %q", j.Machine, j.PlaceNote)
		}
		st, err := f.status()
		must(t, err)
		if len(st.Queued) != 1 || !strings.Contains(st.Queued[0].WaitReason, "the fallback machine laptop runs no GPU jobs") {
			t.Fatalf("the GPU job doesn't wait: %+v", st.Queued)
		}
		must(t, f.Net("win-pc", Up))
		ranOnce(t, f, gpu, "gpu", 2)
		if j := jobOf(t, f, "gpu"); j.Machine != "win-pc" {
			t.Fatalf("the GPU job ran on %s", j.Machine)
		}
	})
	// Away by the clock, the PC wakes for a job and takes seconds for its
	// first answer: connected, it is there.
	t.Run("ASlowFirstAnswerKeepsTheJobOnThePC", func(t *testing.T) {
		set(t, f, "win-pc", "--auto-sleep", "off")
		must(t, f.Sleep("win-pc"))
		online(t, f, "win-pc", false)
		time.Sleep(pastTheWaits)
		must(t, f.Set("win-pc", func(m *Machine) { m.AnswersAfter = 4 * time.Second }))
		before := len(f.Wakes())
		r := submit(t, f, "laptop", "slow", 3)
		ranOnce(t, f, r, "slow", 3)
		if j := jobOf(t, f, "slow"); j.Machine != "win-pc" {
			t.Fatalf("it ran on %s: %s", j.Machine, j.PlaceNote)
		}
		if len(f.Wakes()) == before {
			t.Fatal("nothing woke the PC: this shows nothing")
		}
		must(t, f.Set("win-pc", func(m *Machine) { m.AnswersAfter = 0 }))
	})
	// Asleep for so short that its link never went: a wake packet that came
	// too soon isn't taken for one that failed.
	t.Run("AQuickSleepKeepsTheJobOnThePC", func(t *testing.T) {
		must(t, f.Sleep("win-pc"))
		r := submit(t, f, "laptop", "quick", 1)
		time.Sleep(5 * time.Second) // within link.PingTimeout, 8s here
		if f.nodes["win-pc"].is(asleep) {
			must(t, f.Wake("win-pc"))
		}
		ranOnce(t, f, r, "quick", 1)
		if j := jobOf(t, f, "quick"); j.Machine != "win-pc" {
			t.Fatalf("it ran on %s: %s", j.Machine, j.PlaceNote)
		}
	})
}

// A job on the laptop stays there once the PC is back, whatever the laptop's
// network does and whoever turns the laptop's jobs off: it runs once.
func TestJobOnTheFallbackMachineRunsOnce(t *testing.T) {
	t.Parallel()
	f := fallbackFleet(t)
	// standIn has the laptop run the counting job name, taken while the PC
	// was away, with the PC back since. It is submitted on the coordinator,
	// so that its takt run outlasts the laptop's network.
	standIn := func(t *testing.T, name string, beats int) *run {
		t.Helper()
		online(t, f, "laptop", true)
		must(t, f.Net("win-pc", Cut))
		online(t, f, "win-pc", false)
		r := submit(t, f, "", name, beats)
		beating(t, f, name)
		if j := jobOf(t, f, name); j.Machine != "laptop" {
			t.Fatalf("it runs on %s: %s", j.Machine, j.PlaceNote)
		}
		must(t, f.Net("win-pc", Up))
		online(t, f, "win-pc", true)
		return r
	}

	t.Run("ThroughALostNetwork", func(t *testing.T) {
		r := standIn(t, "standin", 60)
		must(t, f.Net("laptop", Cut))
		held(t, f, "laptop")
		time.Sleep(pastTheWaits)
		if j := jobOf(t, f, "standin"); j.State != model.StateRunning || j.Machine != "laptop" || j.Requeues != 0 {
			t.Fatalf("%s on %q, %d requeues", j.State, j.Machine, j.Requeues)
		}
		must(t, f.Net("laptop", Up))
		ranOnce(t, f, r, "standin", 60)
	})
	// Takt can't stop the job, so it stays, and people are told.
	t.Run("WithJobsTurnedOffMeanwhile", func(t *testing.T) {
		r := standIn(t, "jobsoff", 60)
		must(t, f.Net("laptop", Cut))
		held(t, f, "laptop")
		id := jobOf(t, f, "jobsoff").ID
		if out := set(t, f, "laptop", "--jobs", "off"); !strings.Contains(out, "1 job may still run there, so Takt doesn't start it twice (takt cancel "+id+" gives it up)") {
			t.Fatalf("takt machine set says %s", out)
		}
		time.Sleep(pastTheWaits)
		held(t, f, "laptop")
		must(t, f.Net("laptop", Up))
		ranOnce(t, f, r, "jobsoff", 60)
		if j := jobOf(t, f, "jobsoff"); j.Machine != "laptop" || j.Requeues != 0 {
			t.Fatalf("it ended on %s after %d requeues", j.Machine, j.Requeues)
		}
		set(t, f, "laptop", "--jobs", "on")
	})
	// The link still looks up as jobs go off, and the stop never arrives:
	// the job is the laptop's again, and ends there.
	t.Run("WithJobsTurnedOffOnADeadLink", func(t *testing.T) {
		r := standIn(t, "deadlink", 60)
		jobsOffOnADeadLink(t, f, "laptop")
		time.Sleep(pastTheWaits)
		held(t, f, "laptop")
		must(t, f.Net("laptop", Up))
		ranOnce(t, f, r, "deadlink", 60)
		if j := jobOf(t, f, "deadlink"); j.Machine != "laptop" || j.Requeues != 0 {
			t.Fatalf("it ended on %s after %d requeues", j.Machine, j.Requeues)
		}
		set(t, f, "laptop", "--jobs", "on")
	})
	// Cancelled while it is held, the job is over at once, and its process
	// ends as soon as the laptop is back.
	t.Run("AndStopsOnReturnOnceCancelled", func(t *testing.T) {
		r := standIn(t, "givenup", 2000)
		must(t, f.Net("laptop", Cut))
		held(t, f, "laptop")
		c := count(t, f, "givenup")
		if out, err := f.takt("", "cancel", c.Jobs[0]); err != nil {
			t.Fatal(err, out)
		}
		if code := r.end(t); code == 0 {
			t.Fatalf("a cancelled job exited 0\n%s", &r.out)
		}
		if !alive(c.PIDs[0]) {
			t.Fatal("its process ended before the laptop was back: this shows nothing")
		}
		must(t, f.Net("laptop", Up))
		eventually(t, 30*time.Second, "end of the job's process", func() bool { return !alive(c.PIDs[0]) })
		if c := count(t, f, "givenup"); c.Starts != 1 {
			t.Fatalf("%d starts", c.Starts)
		}
	})
}
