//go:build !windows

package simfleet

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/testhome"
)

// patience is how long a test waits for something to happen on a computer
// that may be busy with other tests; each waits only until it has.
const patience = 90 * time.Second

// must stops the test at an error.
func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func count(t testing.TB, f *Fleet, name string) Counter {
	t.Helper()
	c, err := f.Counter(name)
	must(t, err)
	return c
}

// run is a counting job as someone at a machine runs it.
type run struct {
	*exec.Cmd
	out   bytes.Buffer
	ended chan error
}

// submit starts takt run on machine, with flags, for a container job that
// counts under name and beats that often.
func submit(t testing.TB, f *Fleet, machine, name string, beats int, flags ...string) *run {
	t.Helper()
	dir, err := f.Project(machine, name)
	must(t, err)
	args := append([]string{"run", "--name", name}, flags...)
	args = append(args, "--", "sh", "count.sh", f.CountFile(name), strconv.Itoa(beats))
	r := &run{Cmd: f.CLI(machine, args...), ended: make(chan error, 1)}
	r.Dir, r.Stdout, r.Stderr = dir, &r.out, &r.out
	must(t, r.Start())
	go func() { r.ended <- r.Wait() }()
	return r
}

// end waits for the command to end and returns its exit code.
func (r *run) end(t testing.TB) int {
	t.Helper()
	select {
	case <-r.ended:
	case <-time.After(patience):
		t.Fatalf("takt run still waits after %s", patience)
	}
	return r.ProcessState.ExitCode()
}

// ranOnce checks that the job ran exactly once, to its end, and that takt
// run said all it said.
func ranOnce(t testing.TB, f *Fleet, r *run, name string, beats int) {
	t.Helper()
	code := r.end(t)
	c := count(t, f, name)
	if code != 0 || c.Starts != 1 || c.Ends != 1 || c.Beats != beats {
		t.Fatalf("exit %d, %d starts, %d ends, %d of %d beats\n%s", code, c.Starts, c.Ends, c.Beats, beats, &r.out)
	}
	for i := 1; i <= beats; i++ {
		if n := strings.Count("\n"+r.out.String(), "\nbeat "+strconv.Itoa(i)+"\n"); n != 1 {
			t.Fatalf("takt run printed beat %d %d times\n%s", i, n, &r.out)
		}
	}
}

func beating(t testing.TB, f *Fleet, name string) {
	t.Helper()
	eventually(t, patience, "beat of "+name, func() bool { return count(t, f, name).Beats > 2 })
}

// What doesn't change the fleet for the next test runs on one.
func TestFleet(t *testing.T) {
	f := Start(t, WinPC(), Laptop())

	t.Run("ContainerJobRunsOnceOnThePC", func(t *testing.T) {
		r := submit(t, f, "laptop", "once", 3)
		ranOnce(t, f, r, "once", 3)
		if !strings.Contains(r.out.String(), "in Linux VM on win-pc") {
			t.Fatalf("it ran elsewhere:\n%s", &r.out)
		}
		// Its runner looks at the PC's disk, however full this computer's is.
		if got := refused(t, f.nodes["win-pc"].dir); strings.Contains(got, "--source oci") {
			t.Fatalf("a job tidied a PC with 60%% of its disk free:\n%s", got)
		}
	})
	t.Run("GPUContainerJobRunsOnThePC", func(t *testing.T) {
		r := submit(t, f, "laptop", "cuda", 2, "--feature", "cuda")
		ranOnce(t, f, r, "cuda", 2)
		if !strings.Contains(r.out.String(), "in Linux VM on win-pc") {
			t.Fatalf("it didn't run in the PC's Linux VM:\n%s", &r.out)
		}
	})

	t.Run("ProbeValuesReachStatus", func(t *testing.T) {
		must(t, f.Set("win-pc", func(m *Machine) {
			g := &m.Probe.GPUs[0]
			g.UtilPct, g.MemUsedMB, g.TempC = 95, 9000, 83
			m.Probe.FreeDiskGB = 20
		}))
		eventually(t, patience, "sign of the new figures in takt status", func() bool {
			m, err := f.Machine("win-pc")
			must(t, err)
			g := m.GPUs[0]
			return g.UtilPct == 95 && g.MemUsedMB == 9000 && g.TempC == 83 && m.FreeDiskGB == 20
		})
		pc := WinPC()
		must(t, f.Set("win-pc", func(m *Machine) { *m = pc }))
	})
	t.Run("Commands", func(t *testing.T) {
		for _, c := range []struct{ args, err string }{
			{"set win-pc temp=70", ""}, {"set win-pc temp=hot", "want a name and a number"},
			{"cut laptop", ""}, {"hole laptop", ""}, {"restore laptop", ""}, {"wakes", ""}, {"log win-pc", ""},
			{"wake win-pc", "win-pc is on"}, {"boot win-pc", "win-pc is on"}, {"cut nope", "no machine named"},
			{"cut win-pc laptop", "takes one machine"}, {"explode win-pc", "no command"}, {"sleep", "script/simfleet help"},
		} {
			if _, err := f.do(strings.Fields(c.args)); c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
				t.Errorf("%s: %v, want %q", c.args, err, c.err)
			}
		}
		if m, err := readMachine(f.nodes["win-pc"].dir); err != nil || m.Probe.GPUs[0].TempC != 70 {
			t.Errorf("set changed nothing: %v", err)
		}
		must(t, f.WaitOnline(context.Background(), "laptop"))
	})
	t.Run("WorkerCutKeepsOneRun", func(t *testing.T) {
		r := submit(t, f, "laptop", "workercut", 25)
		beating(t, f, "workercut")
		must(t, f.Net("win-pc", Cut))
		time.Sleep(3 * time.Second)
		if c := count(t, f, "workercut"); c.Ends != 0 {
			t.Fatal("the job ended before the cut did")
		}
		must(t, f.Net("win-pc", Up))
		ranOnce(t, f, r, "workercut", 25)
	})
	t.Run("SubmitterCutKeepsWaiting", func(t *testing.T) {
		r := submit(t, f, "laptop", "submittercut", 25)
		beating(t, f, "submittercut")
		must(t, f.Net("laptop", Cut))
		time.Sleep(3 * time.Second)
		must(t, f.Net("laptop", Up))
		ranOnce(t, f, r, "submittercut", 25)
	})
	t.Run("CoordinatorRestartKeepsOneRun", func(t *testing.T) {
		r := submit(t, f, "laptop", "restart", 25)
		beating(t, f, "restart")
		must(t, f.PowerOff(""))
		must(t, f.Boot(""))
		must(t, f.WaitOnline(context.Background(), "win-pc"))
		ranOnce(t, f, r, "restart", 25)
	})
	t.Run("CancelStopsTheHeartbeat", func(t *testing.T) {
		r := submit(t, f, "laptop", "cancel", 1000)
		beating(t, f, "cancel")
		c := count(t, f, "cancel")
		if _, err := f.takt("laptop", "cancel", c.Jobs[0]); err != nil {
			t.Fatal(err)
		}
		if r.end(t) == 0 {
			t.Fatalf("a cancelled run exited 0\n%s", &r.out)
		}
		eventually(t, patience, "end of the job's process", func() bool { return !alive(c.PIDs[0]) })
		was := count(t, f, "cancel").Beats
		time.Sleep(time.Second)
		if c := count(t, f, "cancel"); c.Beats != was || c.Starts != 1 || c.Ends != 0 {
			t.Fatalf("after the cancel: %+v, %d beats before", c, was)
		}
		// Stopping a job looks for its containers: not in this computer's Docker.
		if got := refused(t, f.nodes["win-pc"].dir); !strings.Contains(got, "docker ps -aq") {
			t.Fatalf("the cancel asked no stand-in for Docker:\n%s", got)
		}
	})
}

func TestSleepThenJobWakesThePC(t *testing.T) {
	f := Start(t, WinPC(), Laptop())
	must(t, f.Sleep("win-pc"))
	// Until the coordinator has lost the link a wake packet comes too soon.
	eventually(t, patience, "sign that the PC is gone", func() bool {
		m, err := f.Machine("win-pc")
		must(t, err)
		return m.Asleep() && !m.Online
	})
	must(t, f.Set("win-pc", func(m *Machine) { m.IgnoresWake = true }))
	f.woken(WinPC().Probe.Power.MAC)
	if !f.nodes["win-pc"].is(asleep) {
		t.Fatal("it woke, though it ignores wake packets")
	}
	must(t, f.Set("win-pc", func(m *Machine) { m.IgnoresWake = false }))
	if w := f.Wakes(); len(w) != 0 {
		t.Fatalf("something woke it already: %v", w)
	}
	r := submit(t, f, "laptop", "wakes", 3)
	ranOnce(t, f, r, "wakes", 3)
	if w := f.Wakes(); len(w) != 1 || w[0].MAC != WinPC().Probe.Power.MAC {
		t.Fatalf("woken %v, want once at %s", w, WinPC().Probe.Power.MAC)
	}
}

// A job whose machine lost its power runs again once the machine is back,
// when no other fits it. The power cut counts as no failure of the job's.
func TestPowerOffMidJob(t *testing.T) {
	f := Start(t, WinPC(), Laptop())
	r := submit(t, f, "laptop", "power", 30)
	beating(t, f, "power")
	c := count(t, f, "power")
	must(t, f.PowerOff("win-pc"))
	if alive(c.PIDs[0]) {
		t.Fatal("the job runs without power")
	}
	time.Sleep(2 * time.Second)
	if c = count(t, f, "power"); c.Starts != 1 || c.Ends != 0 {
		t.Fatalf("%d starts, %d ends without power, want one and none", c.Starts, c.Ends)
	}
	must(t, f.Boot("win-pc"))
	if code := r.end(t); code != 0 {
		t.Fatalf("takt run exited %d\n%s", code, &r.out)
	}
	if c = count(t, f, "power"); c.Starts != 2 || c.Ends != 1 || c.Jobs[0] != c.Jobs[1] {
		t.Fatalf("%d starts, %d ends of jobs %v, want two starts of one job and one end", c.Starts, c.Ends, c.Jobs)
	}
	if j, err := f.Job(c.Jobs[0]); err != nil || j.State != model.StateDone || j.Machine != "win-pc" || j.RunnerLost != 1 || j.Retries != 0 {
		t.Errorf("the job is %q on %q, its run lost %d times, retried %d: %v (%s)", j.State, j.Machine, j.RunnerLost, j.Retries, err, j.Reason)
	}
}

// Everything a fleet writes is in its folder, and nothing of it outlives it,
// nor the process that ran it.
func TestFleetTouchesNothingOutside(t *testing.T) {
	home, err := os.UserHomeDir() // these tests' own, empty but for what Go keeps there
	must(t, err)
	before, err := testhome.Left(home)
	must(t, err)
	f := Start(t, WinPC(), Laptop())
	r := submit(t, f, "laptop", "outside", 1)
	ranOnce(t, f, r, "outside", 1)
	left := leftBehind(t, f)
	ps, err := listProcesses()
	must(t, err)
	mine := 0
	for _, p := range ps {
		if strings.Contains(p.args, f.cfg.Dir) {
			mine++
		}
	}
	if mine < 4 { // the guard, the coordinator and two workers
		t.Errorf("only %d processes name the fleet's folder", mine)
	}
	must(t, f.guardPin.Close()) // as when this process is killed
	eventually(t, patience, "end of every process of the fleet", func() bool {
		ps, err := listProcesses()
		must(t, err)
		return !slices.ContainsFunc(ps, func(p process) bool { return strings.Contains(p.args, f.cfg.Dir) || slices.Contains(left, p.pid) })
	})
	must(t, f.Close())
	if now, err := testhome.Left(home); err != nil || !slices.Equal(now, before) {
		t.Errorf("the home of who started the fleet held %v, and now %v, %v", before, now, err)
	}
	if st, err := os.Stat(f.cfg.Dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("others can look into the fleet's folder: %v, %v", st.Mode(), err)
	}
	if st, err := os.Stat(linkConfig(computerDir(f.cfg.Dir, "laptop") + "/home")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("others can read a machine's token: %v", err)
	}
}

// leftBehind runs a job on the PC that ends and leaves processes behind: one
// in its session but in no folder of the fleet's, one the other way round.
// It returns their ids once their runner is gone.
func leftBehind(t testing.TB, f *Fleet) []int {
	t.Helper()
	dir, err := f.Project("laptop", "leaves")
	must(t, err)
	ids := f.CountFile("left")
	cmd := f.CLI("laptop", "run", "--name", "leaves", "--", "sh", "-c", `
		(cd / && exec sleep 600) >/dev/null 2>&1 & echo $! >>"$0"
		perl -MPOSIX -e 'exit if fork; setsid; open F, ">>", shift; print F "$$\n"; close F; exec "sleep", "600"' "$0" >/dev/null 2>&1
		until [ "$(wc -l <"$0")" -eq 2 ]; do sleep 0.1; done`, ids)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	eventually(t, patience, "end of the job's runner", func() bool {
		ps, err := listProcesses()
		must(t, err)
		return !slices.ContainsFunc(ps, func(p process) bool {
			return strings.HasPrefix(p.args, f.cfg.Dir) && strings.Contains(p.args, " run-detached ")
		})
	})
	raw, err := os.ReadFile(ids)
	must(t, err)
	var pids []int
	for id := range strings.FieldsSeq(string(raw)) {
		pid, err := strconv.Atoi(id)
		must(t, err)
		if !alive(pid) {
			t.Fatalf("process %d ended with its job: nothing is left to look for", pid)
		}
		pids = append(pids, pid)
	}
	return pids
}
