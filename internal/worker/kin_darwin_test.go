package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/darwinproc"
	"takt.now/takt/internal/paths"
)

// detach is a shell function that starts a daemon the way daemons do it: it
// opens a session of its own, and every process between it and the job has
// ended once it runs. Each of those lives for $2 seconds. The daemon ignores
// TERM and writes its id to $D/$1. On a busy computer the runner may not look
// for a second or more: a parent that it is to see lives for longer.
const detach = `detach() {
	perl -MPOSIX -e '$SIG{TERM} = "IGNORE"; for (1, 2) { if (fork) { select undef, undef, undef, $ARGV[1]; exit } setsid if $_ == 1 } select undef, undef, undef, 0.02 while getppid != 1; open F, ">", "$ENV{D}/$ARGV[0].new"; print F $$; close F; rename "$ENV{D}/$ARGV[0].new", "$ENV{D}/$ARGV[0]"; sleep 120' "$@" >/dev/null 2>&1 </dev/null
}
`

// apart checks that a daemon can't be told by its parent or session: with
// either, a test of what it takes to find it shows nothing.
func apart(t *testing.T, pid, runner int) {
	t.Helper()
	if p := listProcs()[pid]; p.ppid != 1 || inSession(pid, runner) {
		t.Fatalf("%+v isn't detached from %d", p, runner)
	}
}

// noted waits until the runner wrote down pid.
func noted(t *testing.T, run string, pid int) kinProc {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		note, _ := kinIn(run)
		for _, k := range note.Procs {
			if k.PID == pid {
				return k
			}
		}
	}
	t.Fatalf("the runner never wrote down %d", pid)
	return kinProc{}
}

// stopNames stops job and says which of pids that names as what may not be
// the job's. Others on a Mac in use may be named too, such as a browser's
// helpers, but none of that is a failure to stop the job.
func stopNames(t *testing.T, job string, pids ...int) map[int]bool {
	t.Helper()
	unsure, err := StopNaming(job)
	if err != nil {
		t.Errorf("the stop says %v", err)
	}
	named := map[int]bool{}
	for _, pid := range pids {
		named[pid] = slices.ContainsFunc(unsure, func(s string) bool { return strings.HasSuffix(s, fmt.Sprintf("(process %d)", pid)) })
	}
	return named
}

// unlooked makes the runner stand still, as if it hadn't looked since its job
// began.
func unlooked(t *testing.T, run string, runner int) {
	t.Helper()
	if err := syscall.Kill(runner, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	note, noted := kinIn(run)
	if !noted || note.Runner == 0 {
		t.Fatal("the runner never wrote anything down")
	}
	writeNote(t, run, kinNote{Runner: note.Runner})
}

func writeNote(t *testing.T, run string, note kinNote) {
	t.Helper()
	raw, _ := json.Marshal(note)
	if err := os.WriteFile(filepath.Join(run, kinFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// takt cancel ends a daemon of the job, and none that someone else started
// in the same way meanwhile.
func TestStopEndsADetachedGrandchild(t *testing.T) {
	dir, run, runner := startJob(t, ownJob("stop-detached"), detach+"detach server 3\necho $$ > $D/up; sleep 60", 0)
	jobPID(t, dir, "up")
	server := jobPID(t, dir, "server")
	apart(t, server, runner)
	if k := noted(t, run, server); k.Unsure {
		t.Fatalf("%+v: the runner saw its parent", k)
	}

	theirs := t.TempDir()
	other := exec.Command("sh", "-c", detach+"detach server 3")
	other.Env = append(os.Environ(), "D="+theirs)
	if err := other.Run(); err != nil {
		t.Fatal(err)
	}
	stranger := jobPID(t, theirs, "server")
	t.Cleanup(func() { _ = syscall.Kill(stranger, syscall.SIGKILL) })
	time.Sleep(3 * kinEvery) // the runner has seen it

	if named := stopNames(t, ownJob("stop-detached"), server, stranger); named[server] || named[stranger] {
		t.Errorf("the stop names %v, with the server %d and someone else's %d", named, server, stranger)
	}
	ended(t, runner)
	gone(t, dir, "server")
	if !processRunning(stranger) {
		t.Fatal("stopped someone else's daemon")
	}
}

// A daemon whose parent came and went between two looks is told by the
// environment it inherited.
func TestStopFindsADaemonByItsEnvironment(t *testing.T) {
	if os.Getenv("TAKT_TEST_DAEMON") != "" { // the daemon, once its parent has gone
		if os.Getenv("TAKT_TEST_DAEMON") == "parent" {
			cmd := exec.Command(os.Args[0], "-test.run=^TestStopFindsADaemonByItsEnvironment$")
			cmd.Env = append(os.Environ(), "TAKT_TEST_DAEMON=child")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			os.Exit(0)
		}
		name := filepath.Join(os.Getenv("D"), "server")
		_ = os.WriteFile(name+".new", []byte(strconv.Itoa(os.Getpid())), 0o600)
		_ = os.Rename(name+".new", name)
		time.Sleep(2 * time.Minute)
		os.Exit(0)
	}
	command := fmt.Sprintf("TAKT_HERE_SHELL_HELPER=1 TAKT_TEST_DAEMON=parent %s -test.run='^TestStopFindsADaemonByItsEnvironment$' >/dev/null 2>&1 </dev/null\necho $$ > $D/up; sleep 60", shellQuote(os.Args[0]))
	dir, run, runner := startJob(t, ownJob("stop-marked"), command, 0)
	jobPID(t, dir, "up")
	server := jobPID(t, dir, "server")
	apart(t, server, runner)
	noted(t, run, server) // so it isn't writing that down now
	unlooked(t, run, runner)
	if named := stopNames(t, ownJob("stop-marked"), server); named[server] {
		t.Error("the stop only names the server")
	}
	_ = syscall.Kill(runner, syscall.SIGCONT)
	ended(t, runner)
	gone(t, dir, "server")
	if got := markedKin(os.Getpid(), ownJob("stop-marked")+"-r0"); got != notKin {
		t.Errorf("this test counts as %v of the job", got)
	}
}

// What nobody can tell is left alone, and the stop names it to the
// coordinator. That is no failure of the stop.
func TestStopNamesWhatItCantTell(t *testing.T) {
	dir, run, runner := startJob(t, ownJob("stop-unsure"), "echo $$ > $D/up; sleep 60", 0)
	jobPID(t, dir, "up")
	theirs := t.TempDir()
	other := exec.Command("sh", "-c", detach+"detach server 0")
	other.Env = append(os.Environ(), "D="+theirs)
	if err := other.Run(); err != nil {
		t.Fatal(err)
	}
	pid := jobPID(t, theirs, "server")
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	_ = syscall.Kill(runner, syscall.SIGSTOP) // it writes nothing down from here on
	procs, err := births()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(procs, func(b darwinproc.Birth) bool { return b.PID == pid })
	writeNote(t, run, kinNote{Procs: []kinProc{{PID: pid, Start: procs[i].Start, ID: procs[i].ID, Unsure: true}}})
	var out bytes.Buffer
	_, err = Calls("laptop")["stop"](t.Context(), []string{ownJob("stop-unsure")}, nil, &out)
	_ = syscall.Kill(runner, syscall.SIGCONT)
	var unsure []string
	if json.Unmarshal(out.Bytes(), &unsure) != nil || err != nil || !slices.Contains(unsure, fmt.Sprintf("perl (process %d)", pid)) {
		t.Errorf("the stop answers %q (%v), want it to name %d", out.String(), err, pid)
	}
	if !processRunning(pid) {
		t.Fatal("stopped what may be someone else's")
	}
	ended(t, runner)

	// The same number from before a restart of the Mac is nobody's.
	writeNote(t, run, kinNote{Procs: []kinProc{{PID: pid, Start: procs[i].Start - 60, ID: procs[i].ID}}})
	if err := StopAttempt(ownJob("stop-unsure"), 0); err != nil || !processRunning(pid) {
		t.Fatalf("a record of another start: %v, running %v", err, processRunning(pid))
	}
}

// Time up ends the job's daemons too, and the reaper takes the one a dead
// runner left, but not a server that a job which ended by itself started.
func TestDaemonsEndWithTheirJob(t *testing.T) {
	noOtherReapers(t)
	t.Run("out of time", func(t *testing.T) {
		dir, _, runner := startJob(t, ownJob("time-detached"), detach+"detach server 2\nsleep 60", 8)
		jobPID(t, dir, "server")
		ended(t, runner)
		gone(t, dir, "server")
	})
	t.Run("no runner", func(t *testing.T) {
		job := ownJob("20991231-000000-0000dea3")
		dir, run, runner := startJob(t, job, detach+"detach server 2\necho $$ > $D/shell; exec sleep 60", 0)
		shell, server := jobPID(t, dir, "shell"), jobPID(t, dir, "server")
		noted(t, run, server)
		for _, pid := range []int{runner, shell} { // nothing is left in its session
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		ended(t, runner)
		ended(t, shell)
		if res := Reap(nil, 0, ""); !slices.Equal(res.Reaped, []string{AttemptKey(job, 0)}) {
			t.Errorf("reaped %v", res.Reaped)
		}
		gone(t, dir, "server")
	})
	t.Run("ended by itself", func(t *testing.T) {
		dir, run, runner := startJob(t, ownJob("20991231-000000-0000fee2"), detach+"detach server 2\nsleep 5", 0)
		server := jobPID(t, dir, "server")
		noted(t, run, server)
		ended(t, runner)
		if res := Reap(nil, 0, ""); len(res.Reaped) != 0 || !processRunning(server) {
			t.Errorf("reaped %v, its server runs: %v", res.Reaped, processRunning(server))
		}
	})
}

// kinWatch tells by numbers alone who is the job's.
func TestKinWatchSortsProcesses(t *testing.T) {
	self := os.Getpid()
	var procs []darwinproc.Birth
	old := births
	births = func() ([]darwinproc.Birth, error) { return slices.Clone(procs), nil }
	t.Cleanup(func() { births = old })
	const none = 1 << 30 // ids no process has: their environment says nothing
	procs = []darwinproc.Birth{
		{PID: 1, ID: 1}, {PID: self, ID: 100, Parent: 1},
		{PID: none + 1, ID: 101, Parent: 100}, // the job's first process
		{PID: none + 2, ID: 102, Parent: 100}, // the runner's ps
		{PID: none + 3, ID: 103, Parent: 101},
		{PID: none + 4, ID: 50, Parent: 49}, // an orphan from before
	}
	k := &kinWatch{root: none + 1, key: "j-r0"}
	k.look()
	// 103 has ended, its child lives on; 105's parent was never seen.
	procs = append(procs[:4], darwinproc.Birth{PID: none + 5, ID: 104, Parent: 103},
		darwinproc.Birth{PID: none + 6, ID: 106, Parent: 105}, darwinproc.Birth{PID: none + 7, ID: 107, Parent: 1},
		darwinproc.Birth{PID: none + 8, ID: 108, Parent: 102})
	k.look()
	procs = append(procs, darwinproc.Birth{PID: none + 9, ID: 109, Parent: 104})
	want := map[int]bool{none + 1: false, none + 5: false, none + 6: true, none + 9: false}
	got := map[int]bool{}
	for _, p := range k.now().Procs {
		got[p.PID] = p.Unsure
	}
	if len(got) != len(want) {
		t.Fatalf("found %v, want %v", got, want)
	}
	for pid, unsure := range want {
		if u, ok := got[pid]; !ok || u != unsure {
			t.Errorf("process %d: found %v, unsure %v, want %v", pid-none, ok, u, unsure)
		}
	}
}

// On a system install a --here job is a person's, whose processes only they
// may look into: the worker asks as them.
func TestMarksAreReadAsTheirOwner(t *testing.T) {
	me, err := exec.Command("id", "-un").Output()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	said := filepath.Join(dir, "said")
	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte("#!/bin/sh\necho \"$@\" > "+shellQuote(said)+"\necho \"9 1\"\necho \"8 0\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	marker := filepath.Join(dir, "system.json")
	raw, _ := json.Marshal(paths.System{State: dir, Cache: dir, Account: "takt", Users: []string{strings.TrimSpace(string(me))}})
	if err := os.WriteFile(marker, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TAKT_SYSTEM_MARKER", marker)
	paths.ReloadSystem()
	t.Cleanup(func() { _ = os.Setenv("TAKT_SYSTEM_MARKER", "none"); paths.ReloadSystem() })
	got := marksAsOwners([]kinProc{{PID: os.Getpid()}, {PID: 1}}, "j-r0")
	if len(got) != 2 || got[9] != ofJob || got[8] != notKin {
		t.Errorf("got %v", got)
	}
	args, _ := os.ReadFile(said)
	exe, _ := os.Executable()
	if want := fmt.Sprintf("-n -u %s -- %s worker run-marks j-r0 %d\n", strings.TrimSpace(string(me)), exe, os.Getpid()); string(args) != want {
		t.Errorf("asked %q, want %q", args, want)
	}
}

func TestLeftoversAreWords(t *testing.T) {
	if err := (leftovers{}).err(); err != nil {
		t.Fatal(err)
	}
	if err := (leftovers{unsure: []string{"c (process 3)"}}).err(); err != nil {
		t.Fatalf("a stop fails over what may be someone else's: %v", err)
	}
	err := leftovers{running: []string{"a (process 1)", "b (process 2)"}, unsure: []string{"c (process 3)"}}.err()
	if want := errors.New("still running: a (process 1), b (process 2)"); err.Error() != want.Error() {
		t.Fatalf("%v", err)
	}
	for _, c := range []struct {
		on     string
		unsure []string
		want   string
	}{
		{"", []string{"a (process 1)"}, "left running, as Takt can't tell whether this job started it: a (process 1)"},
		{"laptop", []string{"a (process 1)", "b (process 2)", "c (process 3)"}, "left running on laptop, as Takt can't tell whether this job started them: a (process 1), b (process 2), c (process 3)"},
		{"laptop", []string{"a (process 1)", "b (process 2)", "c (process 3)", "d (process 4)", "e (process 5)"}, "left running on laptop, as Takt can't tell whether this job started them: a (process 1), b (process 2), c (process 3) and 2 more"},
	} {
		if got := LeftRunning(c.on, c.unsure); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

// A process from a parent nobody saw may be the job's though it shows an
// environment without the job's mark: the job can start one with another
// (`env -i PATH=... server`). It is named, not stopped, unless it is another
// job's.
func TestAStrayWithAnotherEnvironmentIsNamed(t *testing.T) {
	const self = "^TestAStrayWithAnotherEnvironmentIsNamed$"
	if os.Getenv("TAKT_TEST_STRAY") != "" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	start := func(env ...string) int {
		cmd := exec.Command(os.Args[0], "-test.run="+self)
		cmd.Env = append(env, "TAKT_TEST_STRAY=1", "TAKT_HERE_SHELL_HELPER=1", "PATH=/usr/bin:/bin", "HOME="+os.Getenv("HOME"))
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd.Process.Pid
	}
	bare, others, ours := start(), start(runMarkEnv+"=k-r0"), start(runMarkEnv+"=j-r0")
	for _, pid := range []int{bare, others, ours} {
		for end := time.Now().Add(30 * time.Second); markedKin(pid, "j-r0") == maybeKin; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("process %d never showed its environment", pid)
			}
		}
	}
	procs := []darwinproc.Birth{{PID: 1, ID: 1}, {PID: os.Getpid(), ID: 100, Parent: 1}}
	old := births
	births = func() ([]darwinproc.Birth, error) { return slices.Clone(procs), nil }
	t.Cleanup(func() { births = old })
	k := &kinWatch{root: 1 << 30, key: "j-r0"}
	k.look()
	procs = append(procs, darwinproc.Birth{PID: bare, ID: 106, Parent: 105}, darwinproc.Birth{PID: others, ID: 108, Parent: 107}, darwinproc.Birth{PID: ours, ID: 110, Parent: 109})
	found := k.now().Procs
	if len(found) != 2 || found[0].PID != bare || !found[0].Unsure || found[1].PID != ours || found[1].Unsure {
		t.Errorf("found %+v, want %d unsure and %d", found, bare, ours)
	}
	stop, name := sortKin(kinNote{Procs: found}, "j-r0")
	if len(stop) != 1 || stop[0].PID != ours || len(name) != 1 || name[0].PID != bare {
		t.Errorf("stops %+v, names %+v", stop, name)
	}
}
