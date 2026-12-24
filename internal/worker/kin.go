//go:build !windows

package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"takt.now/takt/internal/darwinproc"
	"takt.now/takt/internal/paths"
)

// Without a systemd scope, as on a Mac, nothing holds a job's processes
// together. One that opened a session of its own, and whose parent has
// ended, as every daemon does, is told by its parents, group and session to
// be nobody's. Two things still say whose it is:
//
//   - On a Mac the kernel names the process that started another for as long
//     as the other lives, by a number nobody gets again. The runner looks at
//     the machine's processes many times a second (kinWatch), so it knows
//     every parent that lived for a moment, and writes down what the job has
//     running where a stop wouldn't find it.
//   - The job's environment names its attempt (runMarkEnv), and what the job
//     starts inherits it. That finds what came and went between two looks.
//     macOS doesn't show the environment of its own programs, though.
//
// A process that neither tells apart is never stopped: the stop names it.

// runMarkEnv names the job attempt (AttemptKey) in the environment of what
// a job runs outside a container or VM.
const runMarkEnv = "TAKT_RUN"

// births lists this machine's processes with who started them, where the
// kernel says so; tests replace it.
var births = systemBirths

// kinProc is a process outside the runner's session that is the job's, or,
// with Unsure, one that came while the job ran from a parent nobody saw.
type kinProc struct {
	PID    int    `json:"pid"`
	Start  int64  `json:"start"`
	ID     uint64 `json:"id"`
	Unsure bool   `json:"unsure,omitempty"`
}

type kinship int

const (
	notKin kinship = iota
	ofJob
	maybeKin
)

// kinFile is in an attempt's runtime directory: the kinProcs that run.
const kinFile = "kin.json"

// kinWatch follows the processes of the job whose first one is root.
type kinWatch struct {
	root int
	key  string // the attempt's, in its processes' environment
	dir  string // its runtime directory, "" when it has none

	mu    sync.Mutex
	last  map[uint64]kinship // the processes there were at the last look
	found []kinProc
	done  chan struct{}
}

// kinEvery is how often a job's processes are looked at: about a millisecond
// of one core each time.
const kinEvery = 100 * time.Millisecond

func watchKin(root int, key, dir string) *kinWatch {
	k := &kinWatch{root: root, key: key, done: make(chan struct{})}
	if isDirPath(dir) { // a job Takt runs without its worker has none
		k.dir = dir
	}
	if !k.look() {
		return k
	}
	go func() {
		for t := time.NewTicker(kinEvery); ; {
			select {
			case <-k.done:
				t.Stop()
				return
			case <-t.C:
				k.look()
			}
		}
	}()
	return k
}

func (k *kinWatch) stop() { close(k.done) }

// look sorts the processes that came since the last look, and writes down
// what changed. It says whether this machine can tell.
func (k *kinWatch) look() bool {
	procs, err := births()
	if err != nil || len(procs) == 0 {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	// A process has a higher number than its parent, so parents come first.
	slices.SortFunc(procs, func(a, b darwinproc.Birth) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
	now := make(map[uint64]kinship, len(procs))
	var runner uint64
	for _, p := range procs {
		if p.PID == os.Getpid() {
			runner = p.ID
		}
	}
	var found []kinProc
	for _, p := range procs {
		is, seen := k.last[p.ID]
		if !seen {
			var known bool
			if is, known = now[p.Parent]; !known {
				is, known = k.last[p.Parent]
			}
			switch {
			case p.ID <= runner:
				is = notKin // there before the job
			case p.Parent == runner:
				is = notKin // a helper of the runner's
				if p.PID == k.root {
					is = ofJob
				}
			case !known:
				is = maybeKin
			}
		}
		if is == maybeKin { // looked at again each time: a new program may show it
			is = markedKin(p.PID, k.key)
		}
		now[p.ID] = is
		if is == maybeKin || is == ofJob && !inSession(p.PID, int(jobSession.Load())) {
			found = append(found, kinProc{PID: p.PID, Start: p.Start, ID: p.ID, Unsure: is == maybeKin})
		}
	}
	k.last = now
	if slices.Equal(found, k.found) {
		return true
	}
	k.found = found
	if k.dir == "" {
		return true
	}
	raw, _ := json.Marshal(found)
	file := filepath.Join(k.dir, kinFile)
	if os.WriteFile(file+".tmp", raw, 0o600) == nil {
		_ = os.Rename(file+".tmp", file)
	}
	return true
}

// now is what the job has running outside the runner's session.
func (k *kinWatch) now() []kinProc {
	if k == nil {
		return nil
	}
	k.look()
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.found)
}

func inSession(pid, session int) bool {
	if session == 0 {
		return false
	}
	sid, err := unix.Getsid(pid)
	return err == nil && sid == session
}

// kinIn is what the attempt whose runtime directory is dir left running, of
// what its runner wrote down.
func kinIn(dir string) []kinProc {
	raw, err := os.ReadFile(filepath.Join(dir, kinFile))
	var wrote []kinProc
	if err != nil || json.Unmarshal(raw, &wrote) != nil || len(wrote) == 0 {
		return nil
	}
	procs, err := births()
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(wrote, func(w kinProc) bool {
		return !slices.ContainsFunc(procs, func(p darwinproc.Birth) bool {
			// The numbers start again with the machine, the time doesn't.
			return p.ID == w.ID && p.PID == w.PID && p.Start == w.Start
		})
	})
}

// sortKin splits found into the job's processes and those nobody can tell,
// after one more look at their environment.
func sortKin(found []kinProc, key string) (ours, unsure []kinProc) {
	for _, p := range found {
		is := ofJob
		if p.Unsure {
			is = markedKin(p.PID, key)
		}
		switch is {
		case ofJob:
			ours = append(ours, p)
		case maybeKin:
			unsure = append(unsure, p)
		}
	}
	marked := marksAsOwners(unsure, key)
	unsure = slices.DeleteFunc(unsure, func(p kinProc) bool {
		is, ok := marked[p.PID]
		if ok && is == ofJob {
			ours = append(ours, p)
		}
		return ok && is != maybeKin
	})
	return ours, unsure
}

// markedKin says what the environment of pid tells: that it is of the job
// attempt key, that it isn't, or nothing. A program started with an emptied
// one has no PATH either.
func markedKin(pid int, key string) kinship {
	is := maybeKin
	for _, kv := range procEnv(pid) {
		k, v, _ := strings.Cut(string(kv), "=")
		switch {
		case k == runMarkEnv && v == key:
			return ofJob
		case k == runMarkEnv || k == "PATH":
			is = notKin
		}
	}
	return is
}

// marksAsOwners is markedKin for processes whose environment only their
// owners may read: a --here job of a system install runs as a person.
func marksAsOwners(procs []kinProc, key string) map[int]kinship {
	sys, ok := paths.SystemInstall()
	exe, err := os.Executable()
	if !ok || err != nil || len(procs) == 0 {
		return nil
	}
	out := map[int]kinship{}
	byOwner := map[string][]string{}
	for _, p := range procs {
		if owner := procOwner(p.PID); slices.Contains(sys.Users, owner) {
			byOwner[owner] = append(byOwner[owner], strconv.Itoa(p.PID))
		}
	}
	for owner, pids := range byOwner {
		raw, _ := exec.Command("sudo", append([]string{"-n", "-u", owner, "--", exe, "worker", "run-marks", key}, pids...)...).Output()
		for _, line := range strings.Split(string(raw), "\n") {
			var pid, is int
			if n, _ := fmt.Sscanf(line, "%d %d", &pid, &is); n == 2 {
				out[pid] = kinship(is)
			}
		}
	}
	return out
}

// runMarks is `takt worker run-marks <key> <pid>...`, as the person whose
// processes they are.
func runMarks(args []string) int {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: takt worker run-marks <job attempt> <pid>...")
		return 2
	}
	for _, a := range args[1:] {
		if pid, err := strconv.Atoi(a); err == nil {
			fmt.Println(pid, int(markedKin(pid, args[0])))
		}
	}
	return 0
}

// procOwner is the user pid runs as, "" when it has ended.
func procOwner(pid int) string {
	out, _ := exec.Command("ps", "-o", "user=", "-p", strconv.Itoa(pid)).Output()
	return strings.TrimSpace(string(out))
}

// namedProcs says which processes pids are, for people: "perl (process 12)".
// Those that have ended are left out.
func namedProcs(pids []int) []string {
	var out []string
	for _, pid := range pids {
		raw, _ := exec.Command("ps", "-o", "stat=,comm=", "-p", strconv.Itoa(pid)).Output()
		stat, name, _ := strings.Cut(strings.TrimSpace(string(raw)), " ")
		if stat == "" || strings.HasPrefix(stat, "Z") {
			continue
		}
		out = append(out, fmt.Sprintf("%s (process %d)", filepath.Base(strings.TrimSpace(name)), pid))
	}
	return out
}
