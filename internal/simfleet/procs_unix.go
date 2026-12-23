//go:build !windows

package simfleet

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A machine's processes are those running a program in its own bin folder
// (its worker, its jobs' runners, its command line), what they started, and
// what a job left behind when it and its runner ended: all in the session a
// runner had, and what left that too but still is in the machine's folder.
// Only a leftover that left both its session and the folder isn't found: a
// Mac says nothing more of where a process came from. Nothing is ever picked
// by name.

// process is a line of ps, and what the kernel says besides.
type process struct {
	pid, ppid, pgid int
	args            string
	sid             int    // its session
	tty             bool   // it has a terminal
	cwd             string // the folder it is in, for one without parent or terminal
}

func listProcesses() ([]process, error) {
	out, err := exec.Command("ps", "-axww", "-o", "pid=,ppid=,pgid=,stat=,tty=,args=").Output()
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
		stat, tty := field(), field()
		if !ok || strings.HasPrefix(stat, "Z") {
			continue // ended, and only waiting for its parent
		}
		p := process{pid: nums[0], ppid: nums[1], pgid: nums[2], args: strings.TrimSpace(rest), tty: !strings.HasPrefix(tty, "?")}
		p.sid, _ = unix.Getsid(p.pid)
		if p.ppid == 1 && !p.tty {
			p.cwd = workingDir(p.pid)
		}
		ps = append(ps, p)
	}
	return ps, nil
}

// sessionsFile is where a machine's worker keeps the sessions of its jobs'
// runners, in the machine's folder: each is the runner's own process id.
const sessionsFile = "sessions"

func readSessions(dir string) (sids []int, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, sessionsFile))
	if os.IsNotExist(err) {
		return nil, nil
	}
	for f := range strings.FieldsSeq(string(raw)) {
		if sid, err := strconv.Atoi(f); err == nil && sid > 1 {
			sids = append(sids, sid)
		}
	}
	return sids, err
}

// sessionsMu keeps the worker's own changes to its sessions file apart.
var sessionsMu sync.Mutex

func changeSessions(dir string, change func([]int) []int) error {
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	was, err := readSessions(dir)
	if err != nil {
		return err
	}
	now := change(slices.Clone(was))
	if slices.Equal(was, now) {
		return nil
	}
	var b strings.Builder
	for _, sid := range now {
		fmt.Fprintln(&b, sid)
	}
	return writeFile(filepath.Join(dir, sessionsFile), []byte(b.String()))
}

// noteRunner adds the session of a runner that just started, whose process
// id is in pidFile, to those of the machine in dir.
func noteRunner(dir, pidFile string) error {
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		return err
	}
	sid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return err
	}
	return changeSessions(dir, func(sids []int) []int { return append(sids, sid) })
}

// forgetEndedSessions drops a session once nothing is in it, until ctx
// ends. Its number is free from then on, for a program of someone else's.
func forgetEndedSessions(ctx context.Context, dir string) {
	for tick := time.NewTicker(5 * time.Second); ; {
		select {
		case <-ctx.Done():
			tick.Stop()
			return
		case <-tick.C:
		}
		if err := dropEndedSessions(dir); err != nil {
			logf("forgetting ended sessions: %v", err)
		}
	}
}

func dropEndedSessions(dir string) error {
	return changeSessions(dir, func(sids []int) []int {
		if len(sids) == 0 {
			return sids
		}
		ps, err := listProcesses()
		if err != nil {
			return sids
		}
		return slices.DeleteFunc(sids, func(sid int) bool {
			return !slices.ContainsFunc(ps, func(p process) bool { return p.sid == sid })
		})
	})
}

// machineProcs are the processes of the machine in dir, and the process
// groups that are all its own.
func machineProcs(dir string) (pids, groups []int, err error) {
	sessions, err := readSessions(dir)
	if err != nil {
		return nil, nil, err
	}
	ps, err := listProcesses()
	if err != nil {
		return nil, nil, err
	}
	pids, groups = pickMachine(ps, dir, sessions, os.Getpid())
	return pids, groups, nil
}

func pickMachine(ps []process, dir string, sessions []int, self int) (pids, groups []int) {
	program := func(p process) bool { return strings.HasPrefix(p.args, filepath.Join(dir, "bin")+"/") }
	in, session, group := map[int]bool{}, map[int]bool{}, map[int]bool{}
	for _, sid := range sessions {
		session[sid] = true
	}
	for _, p := range ps {
		if session[p.pid] && !program(p) {
			delete(session, p.pid) // the runner is long gone, and its number another's
		}
	}
	for more := true; more; {
		more = false
		for _, p := range ps {
			left := p.ppid == 1 && !p.tty && (p.cwd == dir || strings.HasPrefix(p.cwd, dir+"/"))
			if in[p.pid] || p.pid == self || !(program(p) || in[p.ppid] || session[p.sid] || group[p.pgid] || left) {
				continue
			}
			in[p.pid], more = true, true
			session[p.pid] = session[p.pid] || p.sid == p.pid
			// The group of a command line can be a person's whole pipeline.
			group[p.pid] = p.pgid == p.pid && !program(p)
		}
	}
	seen := map[int]bool{}
	for _, p := range ps {
		if !in[p.pid] {
			continue
		}
		pids = append(pids, p.pid)
		if (session[p.sid] || group[p.pgid]) && !seen[p.pgid] {
			seen[p.pgid] = true
			groups = append(groups, p.pgid)
		}
	}
	return pids, groups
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
func freeze(dir string) ([]int, error) {
	stopped := map[int]bool{}
	for range 100 {
		pids, groups, err := machineProcs(dir)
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
		for _, g := range groups {
			_ = syscall.Kill(-g, syscall.SIGSTOP)
		}
		if err := signal(pids, syscall.SIGSTOP); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("the processes of %s go on multiplying", dir)
}

// thaw lets the machine's processes go on.
func thaw(dir string) error {
	pids, _, err := machineProcs(dir)
	if err != nil {
		return err
	}
	return signal(pids, syscall.SIGCONT)
}

// powerCut ends every process of the machine at one moment, as far as they
// can tell: killed one by one, a job's runner still saw its job die and
// reported it failed, which no machine without power does.
func powerCut(dir string) error {
	pids, err := freeze(dir)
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
			return fmt.Errorf("%d processes of %s survived SIGKILL", left, dir)
		}
	}
	if pids, _, err = machineProcs(dir); err != nil || len(pids) > 0 {
		return fmt.Errorf("processes %v of %s are still there: %v", pids, dir, err)
	}
	if err := os.Remove(filepath.Join(dir, sessionsFile)); err != nil && !os.IsNotExist(err) {
		return err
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
