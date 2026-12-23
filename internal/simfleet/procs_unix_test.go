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

func startRunner(t *testing.T) (bin, dir string) {
	t.Helper()
	root := t.TempDir()
	bin, dir = filepath.Join(root, "bin"), filepath.Join(root, "out")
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
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait()
	t.Cleanup(func() { _ = powerCut(bin) })
	eventually(t, 30*time.Second, "the job's first beats", func() bool { return beats(dir) > 2 })
	return bin, dir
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
	bin, dir := startRunner(t)
	pids, err := freeze(bin)
	if err != nil || len(pids) < 2 {
		t.Fatalf("froze %v, %v, want the runner and its job", pids, err)
	}
	was := beats(dir)
	time.Sleep(500 * time.Millisecond)
	if now := beats(dir); now != was {
		t.Fatalf("%d beats while frozen", now-was)
	}
	if err := thaw(bin); err != nil {
		t.Fatal(err)
	}
	eventually(t, 30*time.Second, "beat after the thaw", func() bool { return beats(dir) > was })
}

func TestPowerOffLeavesNoProcess(t *testing.T) {
	for i := range 5 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			bin, dir := startRunner(t)
			if err := powerCut(bin); err != nil {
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

// A machine's processes are found by the path of its programs, never by
// name, and never reach into the process that started them.
func TestPickMachine(t *testing.T) {
	ps := []process{
		{10, 1, 10, "go test"},
		{11, 10, 10, "/f/pc/bin/takt run"},            // its command line, in the test's group
		{12, 11, 10, "git status"},                    // what that started
		{20, 10, 20, "/f/pc/bin/takt-sim worker"},     // its worker
		{21, 1, 21, "/f/pc/bin/takt worker run"},      // a job's runner, apart from it
		{22, 21, 22, "sh -c work"},                    // the job
		{23, 1, 22, "work"},                           // what the job left behind, in its group
		{30, 10, 10, "/f/laptop/bin/takt-sim worker"}, // another machine
		{31, 1, 31, "takt worker serve"},              // this computer's own
		{32, 1, 32, "/f/pc/bin2/takt"},                // a folder that only starts the same
		{33, 1, 33, "vi /f/pc/bin/takt"},              // a file named, not run
	}
	if got, want := pickMachine(ps, "/f/pc/bin", 10), []int{11, 12, 20, 21, 22, 23}; !reflect.DeepEqual(got, want) {
		t.Fatalf("picked %v, want %v", got, want)
	}
}
