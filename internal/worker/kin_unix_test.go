//go:build !windows

package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// KDE's xdg-open has the user's systemd start the browser, in a unit of its
// own and with the job's environment. That one isn't the job's. What carries
// the same mark in the job's own scope, or in no unit of its own, is.
func TestAnAppInAUnitOfItsOwnIsNotTheJobs(t *testing.T) {
	const self = "^TestAnAppInAUnitOfItsOwnIsNotTheJobs$"
	if os.Getenv(runMarkEnv) != "" && os.Getenv("TAKT_HERE_SHELL_HELPER") == "1" { // the process with the mark
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	key, user := ownJob("stop-unit")+"-r0", "0::/user.slice/user-1000.slice/user@1000.service/"
	// Its parent goes: a stop never takes its own process's children.
	sh := exec.Command("sh", "-c", shellQuote(os.Args[0])+" -test.run="+shellQuote(self)+" >/dev/null 2>&1 & echo $!")
	sh.Env = append(os.Environ(), "TAKT_HERE_SHELL_HELPER=1", runMarkEnv+"="+key)
	out, err := sh.Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	for end := time.Now().Add(30 * time.Second); markedKin(pid, key) != ofJob; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it never carried the mark")
		}
	}

	procRoot = t.TempDir()
	t.Cleanup(func() { procRoot = "/proc" })
	in := func(pid, cgroup string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(procRoot, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(procRoot, pid, "cgroup"), []byte(cgroup+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	in("self", user+"app.slice/takt-worker.service")
	procs := listProcs()
	for _, c := range []struct {
		cgroup string
		ours   bool
	}{
		{user + "app.slice/app-browser@0123.service", false},
		{user + "app.slice/app-editor-12.scope/terminal", false},
		{user + "takt.slice/takt-jobs.slice/takt-" + key + ".scope", true},
		{user + "takt.slice/takt-jobs.slice/takt-" + key + ".scope/inner", true},
		{user + "takt.slice/takt-runner-" + key + ".service", true},
		{user + "app.slice/takt-worker.service", true},           // a job without a scope
		{"0::/system.slice/takt-worker.service", true},           // the same on a system install
		{"0::/user.slice/user-1000.slice/session-3.scope", true}, // a login's, not one an app gets
		{"0::/", true}, // no systemd
	} {
		in(strconv.Itoa(pid), c.cgroup)
		job := treeTargets(nil, 0, 0)
		job.mark = key
		if ours := slices.ContainsFunc(job.marked(procs), func(p procInfo) bool { return p.pid == pid }); ours != c.ours {
			t.Errorf("in %s: the job's %v, want %v", c.cgroup, ours, c.ours)
		}
	}
}
