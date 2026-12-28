//go:build !windows

package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// fakeLinuxVM is a Linux VM that is this machine, with a home and a docker
// of its own: tart exec runs its command here, with takt this test's own
// program (actAsTakt). With $D/no-start a job never gets there, with $D/no-stop
// no stop does. Its docker runs script for build and start, with $D
// the folder fakeLinuxVM returns, and keeps a container in $D/container
// until rm. An empty $D/down is a VM that doesn't run.
func fakeLinuxVM(t *testing.T, script string) (dir string) {
	t.Helper()
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("TAKT_CACHE_DIR", filepath.Join(home, "cache"))
	shortStopGrace(t)
	vm := filepath.Join(home, "vm")
	for _, d := range []string{filepath.Join(home, ".local", "bin"), filepath.Join(vm, "bin")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	program := func(name, body string) {
		if err := os.WriteFile(name, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	program(filepath.Join(home, ".local", "bin", "tart"), `[ "$1" = exec ] || exit 0
shift; [ "$1" = -i ] && shift
[ "$1" = takt-linux ] || exit 1
shift
export HOME=`+shellQuote(vm)+` XDG_CACHE_HOME=`+shellQuote(filepath.Join(vm, "cache"))+` TAKT_CACHE_DIR=`+shellQuote(filepath.Join(vm, "cache"))+`
export D=`+shellQuote(dir)+` PATH=`+shellQuote(filepath.Join(vm, "bin"))+`:/usr/bin:/bin
[ "$1" = /usr/bin/env ] && { export "$2"; shift 2; }
echo "$*" >> "$D/vm-calls"
case "$*" in # a call that breaks off before the VM ran anything, or that nobody answers
*vm-container*) [ -e "$D/no-start" ] && { echo "the connection broke off" >&2; exit 1; } ;;
*vm-stop*) [ -e "$D/no-stop" ] && { echo "nobody answers" >&2; exit 1; } ;;
esac
[ "$1" = /vm/takt ] || { echo "no $1 here" >&2; exit 127; }
shift
out=$(mktemp "$HOME/out.XXXXXX") # as in a VM, ending tart ends nothing in there
`+shellQuote(os.Args[0])+` "$@" >"$out" 2>"$out.err"
code=$?; cat "$out"; cat "$out.err" >&2; exit $code
`)
	program(filepath.Join(vm, "bin", "docker"), daemon+`echo "$*" >> "$D/docker-calls"
case "$1" in
info) case "$*" in *NCPU*) echo 4;; *) echo linux/arm64;; esac ;;
image) [ -e "$D/image" ] || exit 1; echo linux/arm64 ;;
create) echo c1 > "$D/container"; echo c1 ;;
ps) case "$*" in *compose.project*) ;; *) cat "$D/container" 2>/dev/null;; esac; exit 0 ;;
rm) rm -f "$D/container" ;;
stop) touch "$D/stopped"; sleep 0.3 ;;
build|start)
`+script+`
;;
esac
`)
	oldUp := linuxVMUp
	linuxVMUp = func() bool { return !fileExists(filepath.Join(dir, "down")) }
	t.Cleanup(func() {
		linuxVMUp = oldUp
		names, _ := filepath.Glob(filepath.Join(dir, "*.pid"))
		for _, name := range names {
			if pid := jobPID(t, dir, filepath.Base(name)); processRunning(pid) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	return dir
}

// inFakeVM runs a container job in the VM as its host's runner does.
func inFakeVM(t *testing.T, ctx context.Context, job string, attempt int) (run string, res <-chan ExecResult) {
	t.Helper()
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := ExecRequest{JobID: job, Attempt: attempt, RepoID: "webapp-" + job, WorkDir: repo, Command: "true", Container: &model.Container{Dockerfile: "Dockerfile", Context: "."}}
	run = JobRuntimeDir(job, attempt)
	if err := os.MkdirAll(run, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(req)
	if err := os.WriteFile(filepath.Join(run, "req.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(vmJobRequest{Request: req, RepoRoot: repo})
	done := make(chan ExecResult, 1)
	go func() {
		done <- handToVM(req, "/vm/takt", func() (ExecResult, bool) {
			return runTartJob(ctx, req, "/vm/takt", payload, io.Discard)
		})
	}()
	return run, done
}

// takt cancel ends a build in the Mac's Linux VM, whose own process ignores
// TERM, and nothing else there: not another job's build. A later attempt of
// the job runs.
func TestStopEndsABuildInTheLinuxVM(t *testing.T) {
	dir := fakeLinuxVM(t, `[ -e "$D/second" ] && exit 0
if [ -e "$D/first" ]; then daemon other.pid; else daemon build.pid; touch "$D/first"; fi
sleep 60`)
	job := ownJob("20991231-000000-0000b111")
	run, first := inFakeVM(t, context.Background(), job, 0)
	jobPID(t, dir, "build.pid")
	otherRun, _ := inFakeVM(t, context.Background(), ownJob("20991231-000000-0000b222"), 0)
	other := jobPID(t, dir, "other.pid")
	if !fileExists(filepath.Join(run, vmMark)) {
		t.Fatal("nothing says that the job is in the VM")
	}
	// Not StopAttempt, which sees this VM's processes: they are this machine's.
	if err := stopMarked(run); err != nil {
		t.Errorf("the stop says %v", err)
	}
	gone(t, dir, "build.pid")
	if !processRunning(other) {
		t.Error("another job's build was stopped")
	}
	if fileExists(filepath.Join(run, vmMark)) {
		t.Error("the VM answered, and the mark is still there")
	}
	<-first

	if err := os.WriteFile(filepath.Join(dir, "second"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, second := inFakeVM(t, context.Background(), job, 1)
	if res := <-second; res.InfraError != "" && strings.Contains(res.InfraError, "stopped before it began") {
		t.Errorf("attempt 1: %+v", res)
	}
	if calls := readString(filepath.Join(dir, "docker-calls")); !strings.Contains(calls, "create --name takt-"+job+"-r1") {
		t.Errorf("attempt 1 never got its container:\n%s", calls)
	}
	if err := stopMarked(otherRun); err != nil {
		t.Errorf("stopping the other job: %v", err)
	}
	gone(t, dir, "other.pid")
}

func readString(file string) string {
	b, _ := os.ReadFile(file)
	return string(b)
}

// A stop ends the job's container with its grace, and removes it, though
// nothing is left of the job on the Mac.
func TestReapEndsAContainerInTheLinuxVM(t *testing.T) {
	noOtherReapers(t)
	dir := fakeLinuxVM(t, `daemon job.pid; sleep 60`)
	if err := os.WriteFile(filepath.Join(dir, "image"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	job := ownJob("20991231-000000-0000b333")
	run, done := inFakeVM(t, context.Background(), job, 0)
	pid := jobPID(t, dir, "job.pid")
	key := AttemptKey(job, 0)
	if res := Reap(map[string]bool{key: true}, 0, ""); len(res.Reaped) != 0 || !processRunning(pid) {
		t.Fatalf("reaped %v of a job to keep", res.Reaped)
	}
	if res := Reap(nil, time.Hour, ""); len(res.Reaped) != 0 || !processRunning(pid) {
		t.Fatalf("reaped %v, which just began", res.Reaped)
	}
	// A VM that is down is left so, and asked again once it runs.
	down := filepath.Join(dir, "down")
	_ = os.WriteFile(down, nil, 0o600)
	if res := Reap(nil, 0, ""); len(res.Reaped) != 0 || !fileExists(filepath.Join(run, vmMark)) {
		t.Fatalf("reaped %v in a VM that is down", res.Reaped)
	}
	_ = os.Remove(down)
	if res := Reap(nil, 0, ""); !slices.Equal(res.Reaped, []string{key}) {
		t.Errorf("reaped %v, want %s (%v)", res.Reaped, key, stopMarked(run))
	}
	<-done
	gone(t, dir, "job.pid")
	if fileExists(filepath.Join(dir, "container")) || !fileExists(filepath.Join(dir, "stopped")) {
		t.Errorf("docker was asked\n%s", readString(filepath.Join(dir, "docker-calls")))
	}
}

// A stop can arrive in the VM before the job does, which then never begins.
func TestAVMStopOvertakesItsJob(t *testing.T) {
	dir := fakeLinuxVM(t, "")
	key := ownJob("j-late") + "-r0"
	stop := func() {
		t.Helper()
		if never, err := stopInVM("/vm/takt", key); err != nil || !never {
			t.Fatalf("the VM says never %v, %v", never, err)
		}
	}
	stop()
	_, done := inFakeVM(t, context.Background(), ownJob("j-late"), 0)
	if res := <-done; !strings.Contains(res.InfraError, "stopped before it began") || !res.NoRun {
		t.Errorf("%+v", res)
	}
	stop() // asked once more, it says the same
	notes := filepath.Join(os.Getenv("HOME"), "vm")
	for name, want := range map[string]bool{"vm-stopped": true, "vm-begun": false} {
		found := false
		_ = filepath.WalkDir(notes, func(path string, _ os.DirEntry, _ error) error {
			found = found || strings.HasSuffix(path, filepath.Join(name, key))
			return nil
		})
		if found != want {
			t.Errorf("the note in %s is there: %v, want %v", name, found, want)
		}
	}
	if calls := readString(filepath.Join(dir, "docker-calls")); strings.Contains(calls, "create") || strings.Contains(calls, "build") {
		t.Errorf("it began:\n%s", calls)
	}
}

// The call that hands a job over can break off before the VM ran anything.
// Then the VM says that the job never began, and nobody hands it over again.
func TestAJobTheLinuxVMNeverBeganSaysSo(t *testing.T) {
	dir := fakeLinuxVM(t, "")
	_ = os.WriteFile(filepath.Join(dir, "no-start"), nil, 0o600)
	run, done := inFakeVM(t, context.Background(), ownJob("j-nostart"), 0)
	if res := <-done; !res.NoRun || !res.VMGone || res.MayRun || !strings.Contains(res.InfraError, "the connection broke off") {
		t.Errorf("%+v", res)
	}
	if fileExists(filepath.Join(run, vmMark)) {
		t.Error("the VM answered, and the mark is still there")
	}
	if calls := readString(filepath.Join(dir, "vm-calls")); strings.Count(calls, "vm-container") != 1 {
		t.Errorf("handed over more than once:\n%s", calls)
	}
}

// A job that began and lost its takt there is not one that never began, nor
// is one that only its container tells of: a takt from before the note ran it.
func TestAJobEndedInTheLinuxVMIsNotOneThatNeverBegan(t *testing.T) {
	fakeLinuxVM(t, "kill -9 $PPID; exit 1") // the takt there
	_, done := inFakeVM(t, context.Background(), ownJob("j-began"), 0)
	if res := <-done; res.NoRun || !res.VMGone || res.MayRun {
		t.Errorf("%+v", res)
	}
	dir := fakeLinuxVM(t, "")
	_ = os.WriteFile(filepath.Join(dir, "container"), []byte("c1"), 0o600)
	if never, err := stopInVM("/vm/takt", ownJob("j-oldtakt")+"-r0"); never || err != nil {
		t.Errorf("never %v, %v", never, err)
	}
}

// Containers that couldn't be listed may be the attempt's, so the VM doesn't
// say that it never began, though they are gone by the time it has stopped them.
func TestAVMThatCantListContainersDoesntSayNever(t *testing.T) {
	for name, fails := range map[string]bool{"listed": false, "not listed": true} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CACHE_HOME", "")
			script := "exit 0\n"
			if fails { // the first time it is asked, for the job's own
				script = `case "$1" in ps) [ -e "$log.asked" ] || { touch "$log.asked"; echo "no daemon" >&2; exit 1; } ;; esac
exit 0
`
			}
			calls := fakeDockerCLI(t, script)
			never, err := stopVMJob(ownJob("j-unlisted"), 0)
			if err != nil || never == fails {
				t.Errorf("never %v, %v; docker was asked\n%s", never, err, calls())
			}
		})
	}
}

// When the VM doesn't answer the stop either, the job may still run there.
// The mark stays, and Takt asks again later.
func TestAnUnansweredStopSaysTheJobMayStillRun(t *testing.T) {
	noOtherReapers(t)
	dir := fakeLinuxVM(t, `touch "$D/no-stop"; kill -9 $PPID; exit 1`)
	job := ownJob("20991231-000000-0000b444")
	run, done := inFakeVM(t, context.Background(), job, 0)
	res := <-done
	if !res.MayRun || !res.VMGone || res.NoRun || !strings.Contains(res.InfraError, "couldn't confirm that it ended in the Linux VM (nobody answers)") {
		t.Errorf("%+v", res)
	}
	if res.MayRun = false; !res.MayStillRun() { // as a worker from before MayRun says it
		t.Errorf("not understood without MayRun: %+v", res)
	}
	if !fileExists(filepath.Join(run, vmMark)) {
		t.Fatal("the mark is gone, so nobody asks again")
	}
	_ = os.Remove(filepath.Join(dir, "no-stop"))
	if res := Reap(nil, 0, ""); !slices.Equal(res.Reaped, []string{AttemptKey(job, 0)}) || fileExists(filepath.Join(run, vmMark)) {
		t.Errorf("asked again, it reaped %v", res.Reaped)
	}
}

// A runner that dies on the host leaves its job running in the VM. Whoever
// hears that it is gone has it stopped there first, and learns that the job may
// still run when the VM doesn't say that it ended: nobody may start it again.
func TestALostRunnersJobIsStoppedInTheLinuxVM(t *testing.T) {
	noOtherReapers(t)
	dir := fakeLinuxVM(t, "daemon build.pid; sleep 60")
	job := ownJob("20991231-000000-0000b555")
	run, done := inFakeVM(t, context.Background(), job, 0) // nothing here is its runner: no pid
	pid := jobPID(t, dir, "build.pid")
	attach := func() ExecResult {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		res, ok := Attach(ctx, job, 0, 0, io.Discard)
		if !ok {
			t.Fatal("nobody says that the runner is gone")
		}
		return res
	}
	silent := filepath.Join(dir, "no-stop")
	_ = os.WriteFile(silent, nil, 0o600)
	want := RunnerGone + "; couldn't confirm that it ended in the Linux VM (nobody answers)"
	if res := attach(); !res.MayRun || !res.VMGone || res.NoRun || res.InfraError != want || !processRunning(pid) || !fileExists(filepath.Join(run, vmMark)) {
		t.Errorf("the VM doesn't answer: %+v", res)
	}
	_ = os.Remove(silent)
	if res := attach(); res != (ExecResult{ExitCode: 1, InfraError: RunnerGone}) {
		t.Errorf("the VM ended it: %+v", res)
	}
	if gone(t, dir, "build.pid"); fileExists(filepath.Join(run, vmMark)) {
		t.Error("the VM answered, and the mark is still there")
	}
	<-done
	// A VM that is down runs nothing.
	_ = os.WriteFile(filepath.Join(run, vmMark), []byte("/vm/takt"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "down"), nil, 0o600)
	if res := attach(); res != (ExecResult{ExitCode: 1, InfraError: RunnerGone}) {
		t.Errorf("the VM is down: %+v", res)
	}
}

// Whichever way a job and its stop overtake each other in the VM, a job runs
// only if no stop says that it never began: else it would run twice.
func TestNoJobRunsThatAStopSaysNeverBegan(t *testing.T) {
	for name, tc := range map[string]struct {
		runs, never bool
		play        func(begin, stop func(), between func(func()))
	}{
		"the stop first":          {false, true, func(begin, stop func(), _ func(func())) { stop(); begin() }},
		"the job first":           {true, false, func(begin, stop func(), _ func(func())) { begin(); stop() }},
		"the stop amid the job's": {false, false, func(begin, stop func(), between func(func())) { between(stop); begin() }},
		"the job amid the stop's": {false, true, func(begin, stop func(), between func(func())) { between(begin); stop() }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CACHE_HOME", "")
			fakeDockerCLI(t, "exit 0\n")
			job := ownJob("j-overtake")
			var runs, never bool
			begin := func() { runs = beginVMJob(AttemptKey(job, 0)) == nil }
			stop := func() {
				var err error
				if never, err = stopVMJob(job, 0); err != nil {
					t.Error(err)
				}
			}
			t.Cleanup(func() { betweenVMNotes = func() {} })
			tc.play(begin, stop, func(do func()) {
				betweenVMNotes = func() { betweenVMNotes = func() {}; do() }
			})
			if runs && never {
				t.Error("it runs, and the stop says that it never began")
			}
			if runs != tc.runs || never != tc.never {
				t.Errorf("runs %v, never %v; want %v, %v", runs, never, tc.runs, tc.never)
			}
		})
	}
}

// Without an answer from the VM Takt can't know, and says so.
func TestAStopSaysWhatTheLinuxVMDoesnt(t *testing.T) {
	dir := fakeLinuxVM(t, "")
	run := JobRuntimeDir(ownJob("j-old"), 0)
	if err := os.MkdirAll(run, 0o755); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(run, vmMark)
	for _, tc := range []struct{ bin, container, want string }{
		{"/vm/gone", "", "couldn't confirm that it ended in the Linux VM (no /vm/gone here)"},
		{"/vm/takt", "c9", "in the Linux VM: still there: container c9"},
	} {
		if err := os.WriteFile(mark, []byte(tc.bin), 0o600); err != nil {
			t.Fatal(err)
		}
		if tc.container != "" { // one docker can't remove
			_ = os.WriteFile(filepath.Join(dir, "container"), []byte(tc.container), 0o600)
			_ = os.Chmod(dir, 0o500)
		}
		err := StopAttempt(ownJob("j-old"), 0)
		_ = os.Chmod(dir, 0o700)
		if err == nil || err.Error() != tc.want {
			t.Errorf("%s: %v, want %q", tc.bin, err, tc.want)
		}
		if !fileExists(mark) {
			t.Errorf("%s: the mark is gone, so nobody asks again", tc.bin)
		}
	}
}

// A run whose time is up on the host is ended in the VM too.
func TestAJobOutOfTimeEndsInTheLinuxVM(t *testing.T) {
	dir := fakeLinuxVM(t, "daemon build.pid; sleep 60")
	ctx, cancel := context.WithCancel(context.Background())
	run, done := inFakeVM(t, ctx, ownJob("j-time"), 0)
	jobPID(t, dir, "build.pid")
	cancel()
	res := <-done
	if res.ExitCode != 124 || res.InfraError != "timeout" {
		t.Errorf("%+v", res)
	}
	gone(t, dir, "build.pid")
	if fileExists(filepath.Join(run, vmMark)) {
		t.Error("the VM answered, and the mark is still there")
	}
}

// The VM can end under a job, as when its machine shuts down. The runner,
// still there for a moment, says so. Of a job it stopped itself it doesn't.
func TestAnEndedLinuxVMIsNoResultOfItsJob(t *testing.T) {
	fakeLinuxVM(t, "kill -9 $PPID; exit 1") // the takt there
	_, done := inFakeVM(t, context.Background(), ownJob("j-vmgone"), 0)
	if res := <-done; !res.VMGone || !strings.HasPrefix(res.InfraError, "Linux VM: ") {
		t.Errorf("%+v", res)
	}
	dir := fakeLinuxVM(t, "daemon build.pid; sleep 60")
	ctx, cancel := context.WithCancel(context.Background())
	_, done = inFakeVM(t, ctx, ownJob("j-vmstop"), 0)
	jobPID(t, dir, "build.pid")
	cancel()
	if res := <-done; res.VMGone {
		t.Errorf("stopped: %+v", res)
	}
}

// A distro whose ps has no start times lists its processes from /proc.
func TestProcfsProcs(t *testing.T) {
	root := t.TempDir()
	for pid, stat := range map[string]string{
		"7":    "7 (a) b (c) S 1 7 7 0 -1 4194560 1 2 3 4 5 6 7 8 20 0 1 0 4242 1000 3 18446744073709551615",
		"8":    "8 (sh) S 7 7 7 0 -1 4194560 1 2 3 4 5 6 7 8 20 0 1 0 4300 1000 0 18446744073709551615",
		"self": "9 (x) S",
	} {
		if err := os.MkdirAll(filepath.Join(root, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, pid, "stat"), []byte(stat), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	procs := procfsProcs(root)
	want := procInfo{pid: 7, ppid: 1, pgid: 7, rssKB: 3 * int64(os.Getpagesize()) / 1024, start: "tick 4242"}
	if len(procs) != 2 || procs[7] != want || procs[8].ppid != 7 {
		t.Errorf("%+v", procs)
	}
	if !sameStart(procs[7].start, "tick 4242") || sameStart(procs[7].start, procs[8].start) {
		t.Error("starts aren't told apart")
	}
	if procfsProcs(t.TempDir()) != nil {
		t.Error("no /proc is no processes")
	}
	// On Linux it says what ps does.
	if self, ok := procfsProcs("/proc")[os.Getpid()]; ok && self.ppid != os.Getppid() {
		t.Errorf("%+v", self)
	}
}

// Stopping an attempt takes its own sidecars, not those of the attempt whose
// number begins with the same digits, nor of a job whose name does.
func TestStopTakesOnlyItsOwnSidecars(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("D", dir)
	t.Setenv("HOME", dir)
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
case "$*" in
"compose ls -a -q") printf '%s\n' takt-j-1-r1 takt-j-1-r10 takt-j-1-r2 takt-j-1-r1-x-r1 takt-j-10-r1 other-j-1-r1 ;;
compose*down*) echo "$3" >> "$D/downed" ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	if dockerBin() != "docker" && dockerBin() != bin {
		t.Skipf("docker here is %s", dockerBin())
	}
	for attempt, want := range map[int]string{
		1:  "takt-j-1-r1\n",
		10: "takt-j-1-r10\n",
		-1: "takt-j-1-r1\ntakt-j-1-r10\ntakt-j-1-r2\n",
	} {
		_ = os.Remove(filepath.Join(dir, "downed"))
		StopContainers("J-1", attempt)
		if got := readString(filepath.Join(dir, "downed")); got != want {
			t.Errorf("attempt %d ended %q, want %q", attempt, got, want)
		}
	}
}

// The host can go, and with it whoever reads what the takt in the VM writes.
// A stop then still ends that job in order: its checkout there goes.
func TestAStoppedVMJobTidiesUpWithNobodyReading(t *testing.T) {
	const self = "^TestAStoppedVMJobTidiesUpWithNobodyReading$"
	if os.Getenv("TAKT_TEST_VM_JOB") != "" { // the takt in the VM
		runInContainerFn = func(ctx context.Context, _ ExecRequest, repoRoot string, out io.Writer) ExecResult {
			at := filepath.Join(os.Getenv("D"), "checkout")
			_ = os.WriteFile(at+".new", []byte(repoRoot), 0o600)
			_ = os.Rename(at+".new", at)
			<-ctx.Done()
			fmt.Fprintln(out, "takt: stopping")
			return ExecResult{ExitCode: 1}
		}
		os.Exit(runVMContainer())
	}
	mirror, dir := vmMirror(t), t.TempDir()
	payload, _ := json.Marshal(vmJobRequest{Mirror: mirror, Request: ExecRequest{JobID: ownJob("j-pipe"), RepoID: "r-pipe", SnapshotRef: "refs/takt/snap-1", Container: &model.Container{}}})
	cmd := exec.Command(os.Args[0], "-test.run="+self)
	cmd.Env = append(os.Environ(), "TAKT_TEST_VM_JOB=1", "TAKT_HERE_SHELL_HELPER=1", "D="+dir)
	cmd.Stdin = strings.NewReader(string(payload))
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = write, write
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = write.Close()
	var checkout string
	for end := time.Now().Add(30 * time.Second); checkout == ""; time.Sleep(10 * time.Millisecond) {
		if checkout = readString(filepath.Join(dir, "checkout")); checkout == "" && time.Now().After(end) {
			_ = cmd.Process.Kill()
			t.Fatal("the job never began")
		}
	}
	if !fileExists(checkout) {
		t.Fatalf("no checkout at %s: this shows nothing", checkout)
	}
	_ = read.Close()
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		t.Errorf("it ended with %v", err)
	}
	if fileExists(checkout) {
		t.Error("its checkout is still there")
	}
}
