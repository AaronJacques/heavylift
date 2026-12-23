//go:build !windows

package simfleet

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"
)

// runnerEnv makes this test's binary act as a job's runner: it starts a job
// in a group of its own, and says so if the job ends before it.
const runnerEnv = "SIMFLEET_TEST_RUNNER"

// The job's work goes on in a process it forks again and again, each one
// ending as the next starts: what a list of processes always comes late for.
const restless = `echo x >>"$1/beats"; sleep 0.01; sh "$0" "$1" &`

func actAsRunner(dir string) {
	script := filepath.Join(dir, "restless.sh")
	if err := os.WriteFile(script, []byte(restless), 0o600); err != nil {
		os.Exit(1)
	}
	job := exec.Command("sh", "-c", `sh "$0" "$1" & while :; do sleep 1; done`, script, dir)
	job.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := job.Start(); err != nil {
		os.Exit(1)
	}
	_ = job.Wait()
	_ = os.WriteFile(filepath.Join(dir, "reported"), []byte("the job died"), 0o600)
}

func startRunner(t *testing.T) (root, dir string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin, dir := filepath.Join(root, "bin"), filepath.Join(root, "out")
	for _, d := range []string{bin, dir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := linkOrCopy(self, filepath.Join(bin, "takt")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(bin, "takt"))
	cmd.Env = append(os.Environ(), runnerEnv+"="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // as worker.StartDetached does
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait()
	t.Cleanup(func() { _ = powerCut(root) })
	eventually(t, 30*time.Second, "the job's first beats", func() bool { return beats(dir) > 2 })
	return root, dir
}

func beats(dir string) int64 {
	st, err := os.Stat(filepath.Join(dir, "beats"))
	if err != nil {
		return 0
	}
	return st.Size() / 2
}

func eventually(t testing.TB, within time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(within); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %s within %s", what, within)
		}
	}
}

func TestFreezeAndThaw(t *testing.T) {
	root, dir := startRunner(t)
	pids, err := freeze(root)
	if err != nil || len(pids) < 2 {
		t.Fatalf("froze %v, %v, want the runner and its job", pids, err)
	}
	was := beats(dir)
	time.Sleep(500 * time.Millisecond)
	if now := beats(dir); now != was {
		t.Fatalf("%d beats while frozen", now-was)
	}
	if err := thaw(root); err != nil {
		t.Fatal(err)
	}
	eventually(t, 30*time.Second, "beat after the thaw", func() bool { return beats(dir) > was })
}

func TestPowerOffLeavesNoProcess(t *testing.T) {
	for i := range 5 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			root, dir := startRunner(t)
			if err := powerCut(root); err != nil {
				t.Fatal(err)
			}
			was := beats(dir)
			time.Sleep(300 * time.Millisecond)
			if now := beats(dir); now != was {
				t.Fatalf("%d beats without power", now-was)
			}
			if _, err := os.Stat(filepath.Join(dir, "reported")); err == nil {
				t.Fatal("the runner outlived its job, and reported it")
			}
		})
	}
}

// A machine's processes are found by the path of its programs, by what
// those started and by what a job left behind, never by name, and never
// reach into the process or the pipeline that started them.
func TestPickMachine(t *testing.T) {
	ps := []process{
		{pid: 10, ppid: 1, pgid: 10, sid: 5, args: "go test", cwd: "/f/pc/home"},
		{pid: 11, ppid: 10, pgid: 10, sid: 5, args: "/f/pc/bin/takt run"},          // its command line, in the test's group
		{pid: 12, ppid: 11, pgid: 10, sid: 5, args: "git status"},                  // what that started
		{pid: 20, ppid: 10, pgid: 20, sid: 20, args: "/f/pc/bin/takt-sim worker"},  // its worker
		{pid: 21, ppid: 1, pgid: 21, sid: 21, args: "/f/pc/bin/takt worker run"},   // a job's runner, apart from it
		{pid: 22, ppid: 21, pgid: 22, sid: 21, args: "sh -c work"},                 // the job
		{pid: 23, ppid: 1, pgid: 22, sid: 21, args: "work"},                        // what the job left behind, in its group
		{pid: 24, ppid: 1, pgid: 29, sid: 28, args: "sleep 9", cwd: "/"},           // the same of a job whose runner ended
		{pid: 25, ppid: 1, pgid: 25, sid: 25, args: "daemon", cwd: "/f/pc/home/x"}, // one in a session of its own
		{pid: 26, ppid: 25, pgid: 25, sid: 25, args: "daemon's own", cwd: "/"},
		{pid: 30, ppid: 10, pgid: 30, sid: 30, args: "/f/laptop/bin/takt-sim worker"}, // another machine
		{pid: 31, ppid: 1, pgid: 31, sid: 31, args: "takt worker serve", cwd: "/"},    // this computer's own
		{pid: 32, ppid: 1, pgid: 32, sid: 32, args: "/f/pc/bin2/takt"},                // a folder that only starts the same
		{pid: 33, ppid: 1, pgid: 33, sid: 33, args: "vi /f/pc/bin/takt", cwd: "/f/pcs"},
		{pid: 40, ppid: 6, pgid: 40, sid: 6, args: "/f/pc/bin/takt run", tty: true},             // someone's pipeline:
		{pid: 41, ppid: 6, pgid: 40, sid: 6, args: "tee log", tty: true},                        // takt run | tee log
		{pid: 42, ppid: 1, pgid: 42, sid: 42, args: "zsh", cwd: "/f/pc/home", tty: true},        // someone's shell
		{pid: 43, ppid: 7, pgid: 43, sid: 43, args: "editor", cwd: "/f/pc/home"},                // and their editor
		{pid: 50, ppid: 1, pgid: 50, sid: 50, args: "someone's, with an old runner's number"},   //
		{pid: 51, ppid: 1, pgid: 51, sid: 50, args: "what that started", cwd: "/f/laptop/home"}, //
	}
	pids, groups := pickMachine(ps, "/f/pc", []int{21, 28, 50}, 10)
	if want := []int{11, 12, 20, 21, 22, 23, 24, 25, 26, 40}; !reflect.DeepEqual(pids, want) {
		t.Errorf("picked %v, want %v", pids, want)
	}
	if want := []int{20, 21, 22, 29, 25}; !reflect.DeepEqual(groups, want) {
		t.Errorf("groups %v, want %v", groups, want)
	}
}

// A session with nothing left in it is forgotten: its number can come back
// as someone else's.
func TestEndedSessionsAreForgotten(t *testing.T) {
	root, _ := startRunner(t)
	pids, _, err := machineProcs(root)
	if err != nil || len(pids) == 0 {
		t.Fatal(pids, err)
	}
	pidFile := filepath.Join(root, "pid")
	for _, sid := range []int{99999999, pids[0]} {
		if err := os.WriteFile(pidFile, []byte(fmt.Sprint(sid)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := noteRunner(root, pidFile); err != nil {
			t.Fatal(err)
		}
	}
	if err := dropEndedSessions(root); err != nil {
		t.Fatal(err)
	}
	if got, err := readSessions(root); err != nil || !reflect.DeepEqual(got, pids[:1]) {
		t.Fatalf("kept %v, %v, want %v", got, err, pids[:1])
	}
}
