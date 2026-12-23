//go:build !windows

package simfleet

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A machine's processes are those running a program in its own bin folder
// (its worker, its jobs' runners, its command line), what they started, and
// the process groups those lead. Nothing is ever picked by name.

// process is a line of ps.
type process struct {
	pid, ppid, pgid int
	args            string
}

func listProcesses() ([]process, error) {
	out, err := exec.Command("ps", "-axww", "-o", "pid=,ppid=,pgid=,stat=,args=").Output()
	if err != nil {
		return nil, fmt.Errorf("listing processes: %w", err)
	}
	var ps []process
	for l := range strings.Lines(string(out)) {
		var nums [3]int
		rest, ok := l, true
		field := func() (f string) {
			rest = strings.TrimLeft(rest, " ")
			f, rest, _ = strings.Cut(rest, " ")
			return f
		}
		for i := range nums {
			n, err := strconv.Atoi(field())
			nums[i], ok = n, ok && err == nil
		}
		if stat := field(); !ok || strings.HasPrefix(stat, "Z") {
			continue // ended, and only waiting for its parent
		}
		ps = append(ps, process{nums[0], nums[1], nums[2], strings.TrimSpace(rest)})
	}
	return ps, nil
}

// machineProcs are the processes of the machine whose programs are in bin.
func machineProcs(bin string) ([]int, error) {
	ps, err := listProcesses()
	if err != nil {
		return nil, err
	}
	return pickMachine(ps, bin, os.Getpid()), nil
}

func pickMachine(ps []process, bin string, self int) []int {
	in := map[int]bool{}
	for more := true; more; {
		more = false
		for _, p := range ps {
			// A group counts only by its leader: a command line started
			// from a test is in the test's own group.
			if !in[p.pid] && p.pid != self && (strings.HasPrefix(p.args, bin+"/") || in[p.ppid] || in[p.pgid]) {
				in[p.pid], more = true, true
			}
		}
	}
	var pids []int
	for _, p := range ps {
		if in[p.pid] {
			pids = append(pids, p.pid)
		}
	}
	return pids
}

// signal sends sig to each of pids; one that has ended is no error.
func signal(pids []int, sig syscall.Signal) error {
	for _, pid := range pids {
		if err := syscall.Kill(pid, sig); err != nil && err != syscall.ESRCH {
			return fmt.Errorf("signal %d: %w", pid, err)
		}
	}
	return nil
}

// freeze stops every process of the machine where it is. A process can fork
// while the others are being stopped, so it lists them again until it finds
// no new one.
func freeze(bin string) ([]int, error) {
	stopped := map[int]bool{}
	for range 100 {
		pids, err := machineProcs(bin)
		if err != nil {
			return nil, err
		}
		fresh := false
		for _, pid := range pids {
			fresh = fresh || !stopped[pid]
			stopped[pid] = true
		}
		if !fresh {
			return pids, nil
		}
		// The groups too: what a job forked since the listing is in its group.
		for _, pid := range pids {
			if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid {
				_ = syscall.Kill(-pid, syscall.SIGSTOP)
			}
		}
		if err := signal(pids, syscall.SIGSTOP); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("the processes in %s go on multiplying", bin)
}

// thaw lets the machine's processes go on.
func thaw(bin string) error {
	pids, err := machineProcs(bin)
	if err != nil {
		return err
	}
	return signal(pids, syscall.SIGCONT)
}

// powerCut ends every process of the machine at one moment, as far as they
// can tell: killed one by one, a job's runner still saw its job die and
// reported it failed, which no machine without power does.
func powerCut(bin string) error {
	pids, err := freeze(bin)
	if err != nil {
		return err
	}
	if err := signal(pids, syscall.SIGKILL); err != nil {
		return err
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		left := 0
		for _, pid := range pids {
			if alive(pid) {
				left++
			}
		}
		if left == 0 {
			break
		}
		if time.Now().After(end) {
			return fmt.Errorf("%d processes in %s survived SIGKILL", left, bin)
		}
	}
	if pids, err = machineProcs(bin); err != nil || len(pids) > 0 {
		return fmt.Errorf("processes %v in %s are still there: %v", pids, bin, err)
	}
	return nil
}

// alive says whether pid runs; one that ended and waits for its parent
// doesn't.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) == syscall.ESRCH {
		return false
	}
	out, _ := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	stat := strings.TrimSpace(string(out))
	return stat != "" && !strings.HasPrefix(stat, "Z")
}
