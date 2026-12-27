package worker

import (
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
)

// An app that a job has macOS open, as `npm start` does with a browser, is
// the person's: it stays open when the job is stopped, and so does what it
// started, a server in an editor's terminal, say, however fast that slipped
// away. The job's own daemons end, though they carry the same mark and their
// parents have gone too: one from before the app, and one whose parent the
// runner saw. Of one that slipped away after the app came nobody can tell
// whether it is from there, so the stop names it, as it does the app's.
func TestStopLeavesAnAppTheJobOpened(t *testing.T) {
	const self = "^TestStopLeavesAnAppTheJobOpened$"
	if role := os.Getenv("TAKT_TEST_OPENED"); role != "" {
		start := func(role string) {
			cmd := exec.Command(os.Args[0], "-test.run="+self)
			cmd.Env = append(os.Environ(), "TAKT_TEST_OPENED="+role)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
		}
		// <what>-from starts what and ends, seen by the runner (detach) with
		// "seen" in the name.
		if what, ok := strings.CutSuffix(role, "-from"); ok {
			start(what)
			if strings.Contains(what, "seen") {
				time.Sleep(4 * time.Second)
			}
			os.Exit(0)
		}
		if role == "app" {
			start("app-seen-from")
		}
		name := filepath.Join(os.Getenv("D"), role)
		_ = os.WriteFile(name+".new", []byte(strconv.Itoa(os.Getpid())), 0o600)
		_ = os.Rename(name+".new", name)
		if role == "app" {
			for !fileExists(filepath.Join(os.Getenv("D"), "slip")) {
				time.Sleep(20 * time.Millisecond)
			}
			start("app-slipped-from")
		}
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
	from := func(what string) string {
		return "TAKT_TEST_OPENED=" + what + "-from " + shellQuote(os.Args[0]) + " -test.run=" + shellQuote(self) + " >/dev/null 2>&1 </dev/null\n"
	}
	command := "export TAKT_HERE_SHELL_HELPER=1\n" + from("before") + "until [ -e $D/before ]; do sleep 0.05; done\n" +
		"TAKT_TEST_OPENED=app open -g -n " + shellQuote(bundle) + " --args -test.run=" + shellQuote(self) + " || { echo 1 > $D/unable; exit 1; }\n" +
		"until [ -e $D/app ]; do sleep 0.05; done\nsleep 1\n" + from("seen") +
		"echo $$ > $D/up; until [ -e $D/slip ]; do sleep 0.02; done\n" + from("slipped") + "sleep 60"
	dir, run, runner := startJob(t, ownJob("stop-opened"), command, 0)
	for !fileExists(filepath.Join(dir, "up")) {
		if fileExists(filepath.Join(dir, "unable")) {
			t.Skip("no session here that macOS opens apps in")
		}
		if !processRunning(runner) {
			t.Fatal("the job ended")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Two slip away while the runner looks at nothing.
	if err := syscall.Kill(runner, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(runner, syscall.SIGCONT) })
	if err := os.WriteFile(filepath.Join(dir, "slip"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	pids := map[string]int{}
	for _, name := range []string{"app", "app-seen", "app-slipped", "before", "seen", "slipped"} {
		pids[name] = jobPID(t, dir, name)
		for end := time.Now().Add(30 * time.Second); name != "app" && listProcs()[pids[name]].ppid != 1 && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
		if markedKin(pids[name], ownJob("stop-opened")+"-r0") != ofJob {
			t.Fatalf("%s doesn't carry the job's mark: this shows nothing", name)
		}
		if name != "app" {
			apart(t, pids[name], runner)
		}
	}
	if err := syscall.Kill(runner, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	if k := noted(t, run, pids["app-seen"]); !k.Theirs {
		t.Fatalf("%+v: the runner saw the app start it", k)
	}
	for _, slipped := range []string{"app-slipped", "slipped"} {
		if k := noted(t, run, pids[slipped]); !k.Unsure {
			t.Errorf("%+v: nobody can tell whose %s is", k, slipped)
		}
	}
	says := stopSays(ownJob("stop-opened"))
	ended(t, runner)
	gone(t, dir, "before", "seen")
	for _, name := range []string{"app", "app-seen", "app-slipped", "slipped"} {
		if !processRunning(pids[name]) {
			t.Errorf("stopped %s", name)
		}
		named := strings.Contains(says, fmt.Sprintf("(process %d)", pids[name]))
		if named != strings.HasSuffix(name, "slipped") {
			t.Errorf("%s named: %v, by %q", name, named, says)
		}
	}
}

// A daemon that slipped away and runs one of macOS's own programs first, as
// a shell script does, shows nothing and leads a session, as macOS's
// services do. It is the job's all the same once its own program shows that.
func TestStopFindsADaemonThatAShellStarted(t *testing.T) {
	const self = "^TestStopFindsADaemonThatAShellStarted$"
	if os.Getenv("TAKT_TEST_SHELL") != "" {
		name := filepath.Join(os.Getenv("D"), "server")
		_ = os.WriteFile(name+".new", []byte(strconv.Itoa(os.Getpid())), 0o600)
		_ = os.Rename(name+".new", name)
		time.Sleep(2 * time.Minute)
		os.Exit(0)
	}
	script := "echo $$ > $D/shell; until [ -e $D/go ]; do sleep 0.05; done; exec " + shellQuote(os.Args[0]) + " -test.run=" + shellQuote(self)
	command := `TAKT_TEST_SHELL=1 TAKT_HERE_SHELL_HELPER=1 perl -MPOSIX -e 'exit if fork; setsid; select undef, undef, undef, 0.02 while getppid != 1; exec @ARGV' ` +
		"sh -c " + shellQuote(script) + " >/dev/null 2>&1 </dev/null\necho $$ > $D/up; sleep 60"
	dir, run, runner := startJob(t, ownJob("stop-shell"), command, 0)
	jobPID(t, dir, "up")
	shell := jobPID(t, dir, "shell")
	if sessionOf(shell) != shell || markedKin(shell, ownJob("stop-shell")+"-r0") != maybeKin {
		t.Fatal("it doesn't look like a service: this shows nothing")
	}
	noted(t, run, shell)
	time.Sleep(5 * kinEvery) // the runner looked at the shell more than once
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if server := jobPID(t, dir, "server"); server != shell {
		t.Fatalf("the server is %d, not the shell %d", server, shell)
	}
	if says := stopSays(ownJob("stop-shell")); strings.Contains(says, fmt.Sprintf("(process %d)", shell)) {
		t.Errorf("the stop says %v", says)
	}
	ended(t, runner)
	gone(t, dir, "server")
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
	unlooked(t, run, runner)
	if err := StopAttempt(ownJob("stop-late"), 0); err != nil {
		t.Errorf("the stop says %v", err)
	}
	_ = syscall.Kill(runner, syscall.SIGCONT)
	ended(t, runner)
	gone(t, dir, "server")
}
