package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"takt.now/takt/internal/darwinproc"
)

// An app that a job has macOS open, as `npm start` does with a browser, is
// the person's: it stays open when the job is stopped, and so does what it
// started, a server in an editor's terminal, say. The job's own daemon ends,
// though it carries the same mark and its parent has gone too.
func TestStopLeavesAnAppTheJobOpened(t *testing.T) {
	const self = "^TestStopLeavesAnAppTheJobOpened$"
	if role := os.Getenv("TAKT_TEST_OPENED"); role != "" {
		// app starts parent, which starts child and ends.
		next := map[string]string{"app": "parent", "parent": "child", "job": "server"}[role]
		if next != "" {
			cmd := exec.Command(os.Args[0], "-test.run="+self)
			cmd.Env = append(os.Environ(), "TAKT_TEST_OPENED="+next)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
		}
		switch role {
		case "job":
			os.Exit(0)
		case "parent":
			time.Sleep(4 * time.Second) // the runner is to see it (detach)
			os.Exit(0)
		}
		name := filepath.Join(os.Getenv("D"), role)
		_ = os.WriteFile(name+".new", []byte(strconv.Itoa(os.Getpid())), 0o600)
		_ = os.Rename(name+".new", name)
		time.Sleep(2 * time.Minute)
		os.Exit(0)
	}

	bundle := filepath.Join(t.TempDir(), "Opened.app")
	bin := filepath.Join(bundle, "Contents", "MacOS", "opened")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("cp", "-c", os.Args[0], bin).Run(); err != nil { // a clone, where the disk can
		if out, err := exec.Command("cp", os.Args[0], bin).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(bundle, "Contents", "Info.plist"), []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>opened</string>
<key>CFBundleIdentifier</key><string>now.takt.test.opened</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>LSBackgroundOnly</key><true/>
</dict></plist>
`), 0o644); err != nil {
		t.Fatal(err)
	}
	command := "export TAKT_HERE_SHELL_HELPER=1\n" +
		"TAKT_TEST_OPENED=app open -g -n " + shellQuote(bundle) + " --args -test.run=" + shellQuote(self) + " || echo 1 > $D/unable\n" +
		"TAKT_TEST_OPENED=job " + shellQuote(os.Args[0]) + " -test.run=" + shellQuote(self) + " >/dev/null 2>&1 </dev/null\n" +
		"echo $$ > $D/up; sleep 60"
	dir, run, runner := startJob(t, ownJob("stop-opened"), command, 0)
	jobPID(t, dir, "up")
	if fileExists(filepath.Join(dir, "unable")) {
		t.Skip("no session here that macOS opens apps in")
	}
	app, child, server := jobPID(t, dir, "app"), jobPID(t, dir, "child"), jobPID(t, dir, "server")
	apart(t, server, runner)
	if k := noted(t, run, child); !k.Theirs {
		t.Fatalf("%+v: the runner saw the app start it", k)
	}
	for _, pid := range []int{app, child, server} {
		if markedKin(pid, ownJob("stop-opened")+"-r0") != ofJob {
			t.Fatalf("%d doesn't carry the job's mark: this shows nothing", pid)
		}
	}
	if err := StopAttempt(ownJob("stop-opened"), 0); err != nil {
		t.Errorf("the stop says %v", err)
	}
	ended(t, runner)
	gone(t, dir, "server")
	if !processRunning(app) {
		t.Error("stopped an app that the job had opened")
	}
	if !processRunning(child) {
		t.Error("stopped what that app had started")
	}
}

// A daemon that runs its program once its parent has gone counts for the
// kernel as launchd's, as an app that launchd opened does. It ends with the
// job all the same.
func TestStopFindsADaemonThatRanItsProgramLate(t *testing.T) {
	const self = "^TestStopFindsADaemonThatRanItsProgramLate$"
	if os.Getenv("TAKT_TEST_LATE") != "" {
		name := filepath.Join(os.Getenv("D"), "server")
		_ = os.WriteFile(name+".new", []byte(strconv.Itoa(os.Getpid())), 0o600)
		_ = os.Rename(name+".new", name)
		time.Sleep(2 * time.Minute)
		os.Exit(0)
	}
	command := `TAKT_TEST_LATE=1 TAKT_HERE_SHELL_HELPER=1 perl -MPOSIX -e 'exit if fork; setsid; select undef, undef, undef, 0.02 while getppid != 1; exec @ARGV' ` +
		shellQuote(os.Args[0]) + " -test.run=" + shellQuote(self) + " >/dev/null 2>&1 </dev/null\necho $$ > $D/up; sleep 60"
	dir, run, runner := startJob(t, ownJob("stop-late"), command, 0)
	jobPID(t, dir, "up")
	server := jobPID(t, dir, "server")
	procs, err := births()
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(procs, func(b darwinproc.Birth) bool { return b.PID == server }); i < 0 || procs[i].Parent != launchdID {
		t.Fatal("the kernel doesn't count it as launchd's: this shows nothing")
	}
	if k := noted(t, run, server); k.Unsure || k.Theirs {
		t.Errorf("the runner wrote down %+v", k)
	}
	// As if the runner had never looked.
	if err := syscall.Kill(runner, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(run, kinFile))
	if err := StopAttempt(ownJob("stop-late"), 0); err != nil {
		t.Errorf("the stop says %v", err)
	}
	_ = syscall.Kill(runner, syscall.SIGCONT)
	ended(t, runner)
	gone(t, dir, "server")
}
