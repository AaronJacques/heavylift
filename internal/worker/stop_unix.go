//go:build !windows

package worker

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Stopping a job must take everything it started with it, including
// daemons that left its process group (pg_ctl start, nohup, setsid):
//
//   - Linux with systemd: every scope and runner service of the job is
//     stopped one unit at a time (a single `systemctl stop a b c` refuses the
//     whole list when one unit is not loaded, which left every cancelled job
//     running), then any cgroup still holding processes is killed with
//     cgroup.kill.
//   - Elsewhere (macOS): the runner, its descendants, their process groups,
//     and whatever is or comes to be in the runner's session until nothing
//     is left, also when the runner itself is gone (leftSession). So is what
//     left that session and lost its parent, where Takt can tell that it is
//     the job's (kin.go).

// Stop terminates every attempt of a job and everything it started. Its
// error says what may still run, for people.
func Stop(jobID string) error { return StopAttempt(jobID, -1) }

// StopNaming is Stop, and names what it left alone, as it can't tell whether
// the job started it. That is no failure: most often it is someone else's.
func StopNaming(jobID string) (unsure []string, err error) {
	left := stopAttempt(jobID, -1)
	return left.unsure, left.err()
}

// StopAttempt is Stop for one attempt of a job.
func StopAttempt(jobID string, attempt int) error { return stopAttempt(jobID, attempt).err() }

func stopAttempt(jobID string, attempt int) leftovers {
	defer StopContainers(jobID, attempt)
	return stopJob(sanitizeUnit(jobID), attempt)
}

// leftovers are what a stop couldn't end: processes of the job, and some
// that may be the job's or someone else's, which it left alone.
type leftovers struct {
	running, unsure []string
	vm              []string // what the Linux VM says of it (vmstop.go)
}

// err is what the stop failed at: what is left of the job for certain.
func (l leftovers) err() error {
	var parts []string
	if len(l.running) > 0 {
		parts = append(parts, "still running: "+strings.Join(l.running, ", "))
	}
	parts = append(parts, l.vm...)
	if len(parts) == 0 {
		return nil
	}
	return errors.New(strings.Join(parts, "; "))
}

func stopJob(clean string, attempt int) (left leftovers) {
	stopAndClear(clean, attempt, func() { left = stopProcesses(clean, attempt) })
	return left
}

func stopProcesses(clean string, attempt int) (left leftovers) {
	if hasSystemdUser() {
		for _, unit := range jobUnits(clean, attempt) {
			_ = exec.Command("systemctl", "--user", "stop", unit).Run()
		}
		for _, cg := range jobCgroupDirs(clean, attempt) {
			if cgroupHasProcs(cg) {
				_ = os.WriteFile(filepath.Join(cg, "cgroup.kill"), []byte("1"), 0o644)
			}
		}
	}
	for _, dir := range jobRuntimeDirs(clean, attempt) {
		l := stopRuntimeDirProcesses(dir)
		left.running = append(left.running, l.running...)
		left.unsure = append(left.unsure, l.unsure...)
		if err := stopMarked(dir); err != nil {
			left.vm = append(left.vm, err.Error())
		}
	}
	return left
}

// jobUnits names every systemd unit an attempt can run in: the job scope
// and the detached runner service. With attempt < 0
// it returns globs covering every attempt; systemctl accepts a glob that
// matches nothing.
func jobUnits(clean string, attempt int) []string {
	att := "*"
	if attempt >= 0 {
		att = strconv.Itoa(attempt)
	}
	return []string{
		fmt.Sprintf("takt-%s-r%s.scope", clean, att),
		fmt.Sprintf("takt-runner-%s-r%s.service", clean, att),
	}
}

// cgroupBases lists the cgroup directories that hold Takt job scopes and
// runner services (a variable so tests never scan the real machine's).
var cgroupBases = func() []string {
	uid := os.Getuid()
	user := fmt.Sprintf("/sys/fs/cgroup/user.slice/user-%d.slice/user@%d.service", uid, uid)
	return []string{
		filepath.Join(user, "takt.slice", "takt-jobs.slice"),
		filepath.Join(user, "takt.slice"),
	}
}

func jobCgroupDirs(clean string, attempt int) []string {
	var out []string
	for _, base := range cgroupBases() {
		for _, pattern := range jobUnits(clean, attempt) {
			matches, _ := filepath.Glob(filepath.Join(base, pattern))
			out = append(out, matches...)
		}
	}
	return out
}

func cgroupHasProcs(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	return err == nil && strings.TrimSpace(string(data)) != ""
}

// stopRuntimeDirProcesses signals the runner and every process of its job
// tree: SIGTERM first, SIGKILL for whatever is left StopGrace later. Without
// a runner it does so to what is left of the job.
func stopRuntimeDirProcesses(dir string) leftovers {
	procs := listProcs()
	runner, session := liveRunnerPID(dir, procs), 0
	if runner == 0 {
		session = leftSession(dir, procs)
	}
	note, noted := kinIn(dir)
	t := treeTargets(procs, runner, session)
	t.unwatched = runner == 0 || !noted
	return t.stopWith(note, filepath.Base(dir))
}

// stopGrace is StopGrace; tests shorten it.
var stopGrace = StopGrace

// stopTargets are the processes of a job being stopped. The job goes on
// starting some while it is, and those whose parent goes can't be told by
// their parent after: more adds them.
type stopTargets struct {
	pids    []int
	groups  []int
	known   map[int]procInfo // pids, as they were when found
	grouped map[int]bool     // groups
	session int              // the runner's, 0 when there is none to look in
	mark    string           // the attempt's, in its processes' environment (kin.go)
	unsure  map[int]bool     // may be the job's

	// What the job's runner noted, by the kernel's numbers (kin.go).
	runner    uint64
	opened    uint64          // the first app the job may have had the system open
	theirs    map[uint64]bool // what carries the mark and isn't the job's
	unwatched bool            // no runner looks, so there may be more of these
}

// treeTargets are root, its descendants, the process groups they lead and
// all that is in session, or in root's when it leads one. root is 0 when
// only the session is left.
func treeTargets(procs map[int]procInfo, root, session int) *stopTargets {
	t := &stopTargets{known: map[int]procInfo{}, grouped: map[int]bool{}, unsure: map[int]bool{}, theirs: map[uint64]bool{}, session: session}
	if p, ok := procs[root]; ok && root > 0 {
		if sid, err := unix.Getsid(root); err == nil && sid == root {
			t.session = sid
		}
		t.add(p)
	}
	t.more(procs)
	return t
}

// stopWith stops the targets, what of the runner's note is the job's, and what
// the job attempt key marked, and says what is left.
func (t *stopTargets) stopWith(note kinNote, key string) leftovers {
	t.mark = key
	t.join(note)
	t.stop(stopGrace)
	for pid := range t.known {
		delete(t.unsure, pid) // told after all
	}
	return leftovers{running: namedProcs(t.pids), unsure: namedProcs(t.likelyFirst())}
}

// likelyFirst are the unsure ones, those that are the job's most likely
// first: what carries its mark, then what shows that it has none.
func (t *stopTargets) likelyFirst() []int {
	rank := map[int]int{}
	for pid := range t.unsure {
		rank[pid] = slices.Index([]kinship{ofJob, unmarked, maybeKin, notKin}, markSays(pid, t.mark))
	}
	return slices.SortedFunc(maps.Keys(t.unsure), func(a, b int) int {
		return cmp.Or(cmp.Compare(rank[a], rank[b]), cmp.Compare(a, b))
	})
}

// join adds what of note is the job's.
func (t *stopTargets) join(note kinNote) {
	procs := listProcs()
	t.runner, t.opened = note.Runner, note.Opened
	for _, k := range note.Procs {
		if k.Theirs {
			t.theirs[k.ID] = true
		}
	}
	ours, unsure := sortKin(note, t.mark)
	for _, k := range ours {
		p, ok := procs[k.PID]
		if start, known := parsePSStart(p.start); !ok || !known || start.Unix() != k.Start {
			continue
		}
		if _, ok := t.known[p.pid]; !ok {
			t.add(p)
		}
	}
	for _, k := range unsure {
		t.unsure[k.PID] = true
	}
	t.more(procs)
}

func (t *stopTargets) add(p procInfo) {
	t.known[p.pid] = p
	t.pids = append(t.pids, p.pid)
	if p.pgid == p.pid && p.pgid != syscall.Getpgrp() {
		t.grouped[p.pgid] = true
		t.groups = append(t.groups, p.pgid)
	}
}

// forget drops the numbers that are another process's now: the job's ended,
// and its number went to someone who must not be signalled. The system gives
// out the number of a group or a session again only once nobody is in it, so
// one whose number leads a new process is over as well.
func (t *stopTargets) forget(procs map[int]procInfo) {
	t.pids = slices.DeleteFunc(t.pids, func(pid int) bool {
		p, ok := procs[pid]
		if !ok || sameStart(p.start, t.known[pid].start) {
			return false
		}
		delete(t.known, pid)
		if t.grouped[pid] {
			delete(t.grouped, pid)
			t.groups = slices.DeleteFunc(t.groups, func(g int) bool { return g == pid })
		}
		return true
	})
	if _, ok := procs[t.session]; ok && t.session != os.Getpid() {
		if _, ours := t.known[t.session]; !ours {
			t.session = 0
		}
	}
}

// more adds the processes of procs that belong to the job and weren't known,
// and says whether there were any. Those that are no longer the job's go. The
// Mac's Linux VM never is: a system install's runner starts it as a child of
// its own, but other jobs run in it too.
func (t *stopTargets) more(procs map[int]procInfo) bool {
	t.forget(procs)
	if vm := linuxVMPID(procs); vm != 0 {
		procs = maps.Clone(procs)
		for _, p := range descendants(procs, vm) {
			delete(procs, p.pid)
		}
		delete(procs, vm)
	}
	was := len(t.pids)
	for _, p := range t.marked(procs) {
		t.add(p)
	}
	for n := -1; n != len(t.pids); {
		n = len(t.pids)
		for _, p := range procs {
			if _, ok := t.known[p.pid]; ok || p.pid <= 1 || p.pid == os.Getpid() {
				continue
			}
			_, ok := t.known[p.ppid]
			// In the runner's own session are its helpers too, such as ps.
			if !ok && !t.grouped[p.pgid] && t.session > 0 && p.ppid != os.Getpid() {
				sid, err := unix.Getsid(p.pid)
				ok = err == nil && sid == t.session
			}
			if ok || t.grouped[p.pgid] {
				t.add(p)
			}
		}
	}
	return len(t.pids) > was
}

// marked are the processes of procs that weren't known and that the mark in
// their environment tells to be the job's. Those it can't tell are unsure.
func (t *stopTargets) marked(procs map[int]procInfo) (out []procInfo) {
	if t.mark == "" {
		return nil
	}
	for _, p := range procs {
		if _, ok := t.known[p.pid]; !ok && p.pid > 1 && p.pid != os.Getpid() && p.ppid != os.Getpid() && markedKin(p.pid, t.mark) == ofJob {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	f, err := readFamily()
	if err != nil {
		return nil // looked at again soon
	}
	return slices.DeleteFunc(out, func(p procInfo) bool {
		is := t.whose(p.pid, f)
		if is == maybeKin {
			t.unsure[p.pid] = true
		}
		return is != ofJob
	})
}

// signal sends sig to every target. A process in one of the groups gets
// TERM once, with its group: a second one makes some programs quit at once,
// their cleanup undone.
func (t *stopTargets) signal(sig syscall.Signal) {
	var refused []int
	send := func(target int) {
		if errors.Is(syscall.Kill(target, sig), syscall.EPERM) {
			refused = append(refused, target)
		}
	}
	for _, g := range t.groups {
		send(-g)
	}
	for _, p := range t.pids {
		if sig != syscall.SIGTERM || !t.grouped[t.known[p].pgid] {
			send(p)
		}
	}
	// A --here job of a system install runs as a person (here_unix.go):
	// the worker signals it as them.
	signalAsOwners(refused, sig)
}

// stop sends the job TERM, and KILL for what is left grace later. It
// returns once nothing of it is left.
func (t *stopTargets) stop(grace time.Duration) {
	t.signal(syscall.SIGTERM)
	for deadline := time.Now().Add(grace); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if t.anyAlive() {
			continue
		}
		if !t.more(listProcs()) {
			return
		}
		t.signal(syscall.SIGTERM) // forked as its parent went, before it had one
	}
	// One KILL of a group misses a child being forked at that moment. Each
	// looks first who has the numbers now: the grace is time enough for one
	// to be another's.
	for end := time.Now().Add(killGroupWait); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		gone := !t.anyAlive()
		if !t.more(listProcs()) && gone {
			return
		}
		t.signal(syscall.SIGKILL)
	}
}

func (t *stopTargets) anyAlive() bool {
	alive := func(err error) bool { return err == nil || errors.Is(err, syscall.EPERM) }
	for _, p := range t.pids {
		if alive(syscall.Kill(p, 0)) {
			return true
		}
	}
	for _, g := range t.groups {
		if alive(syscall.Kill(-g, 0)) {
			return true
		}
	}
	return false
}

type procInfo struct {
	pid, ppid, pgid int
	rssKB           int64
	cpuPct          float64
	start           string
}

// listProcs reads every process's ids, RSS, CPU, and start time from one ps
// call, or from /proc where ps can't tell: that of the Alpine distro a
// Windows machine's containers run in has no start times.
func listProcs() map[int]procInfo {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,pgid=,rss=,%cpu=,lstart=").Output()
	if err != nil {
		return procfsProcs("/proc")
	}
	return parseProcList(string(out))
}

// procfsProcs is listProcs from the /proc at root, without the CPU. A start
// is in ticks since the machine started, which no clock change moves.
func procfsProcs(root string) map[int]procInfo {
	var procs map[int]procInfo
	stats, _ := filepath.Glob(filepath.Join(root, "[0-9]*", "stat"))
	for _, name := range stats {
		raw, _ := os.ReadFile(name)
		pid, err := strconv.Atoi(filepath.Base(filepath.Dir(name)))
		// Its name, in parentheses, can hold anything, so count from its end:
		// state, ppid, pgrp, ... the 20th is the start, the 22nd the pages.
		f := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
		if err != nil || len(f) < 22 {
			continue
		}
		ppid, _ := strconv.Atoi(f[1])
		pgid, _ := strconv.Atoi(f[2])
		pages, _ := strconv.ParseInt(f[21], 10, 64)
		if procs == nil {
			procs = map[int]procInfo{}
		}
		procs[pid] = procInfo{pid: pid, ppid: ppid, pgid: pgid, rssKB: pages * int64(os.Getpagesize()) / 1024, start: "tick " + f[19]}
	}
	return procs
}

func parseProcList(out string) map[int]procInfo {
	procs := map[int]procInfo{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 6 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		pgid, e3 := strconv.Atoi(f[2])
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		rss, _ := strconv.ParseInt(f[3], 10, 64)
		cpu, _ := strconv.ParseFloat(f[4], 64)
		procs[pid] = procInfo{pid: pid, ppid: ppid, pgid: pgid, rssKB: rss, cpuPct: cpu, start: strings.Join(f[5:], " ")}
	}
	return procs
}

// descendants returns every process below root in the parent tree.
func descendants(procs map[int]procInfo, root int) []procInfo {
	children := map[int][]procInfo{}
	for _, p := range procs {
		children[p.ppid] = append(children[p.ppid], p)
	}
	var out []procInfo
	queue := []int{root}
	seen := map[int]bool{root: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, c := range children[cur] {
			if !seen[c.pid] {
				seen[c.pid] = true
				out = append(out, c)
				queue = append(queue, c.pid)
			}
		}
	}
	return out
}

// Reap stops every Takt job attempt on this machine whose "<job>-r<attempt>"
// key (sanitized job id) is not in keep, that started more than grace ago,
// and that this coordinator started (owner, see OwnsJob). The coordinator
// passes every attempt it still considers running here, so only work it has
// forgotten (cancelled, failed over, finished with daemons left behind) is
// stopped. Work another coordinator on this machine started (a test or
// staged coordinator next to the live one shares its systemd manager and
// Docker daemon, but not its jobs) is never touched: an empty keep list
// from such a coordinator once stopped every job on the machine.
func Reap(keep map[string]bool, grace time.Duration, owner string) ReapResult {
	var res ReapResult
	keepJobs := map[string]bool{}
	for k := range keep {
		if job, _, ok := splitAttemptKey(k); ok {
			keepJobs[job] = true
		}
	}
	owned := map[string]bool{}
	owns := func(job string) bool {
		o, seen := owned[job]
		if !seen {
			o = OwnsJob(job, owner)
			owned[job] = o
		}
		return o
	}
	// Only ever touch jobs the coordinator named (not `takt run` fallbacks)
	// and this coordinator started.
	reapable := func(job string) bool {
		return !keepJobs[job] && coordinatorJobID.MatchString(job) && owns(job)
	}
	now := time.Now()
	for key, started := range localJobAttempts() {
		if keep[key] || now.Sub(started) < grace {
			continue
		}
		job, attempt, ok := splitAttemptKey(key)
		if !ok || !coordinatorJobID.MatchString(job) || !owns(job) {
			continue
		}
		_ = StopAttempt(job, attempt)
		res.Reaped = append(res.Reaped, key)
	}
	res.Reaped = append(res.Reaped, reapInVM(keep, grace, owner)...)
	if ReapContainers != nil {
		ReapContainers(reapable)
	}
	if ReapMacVMs != nil {
		ReapMacVMs(reapable)
	}
	if ReapWindowsVMs != nil {
		// A job's VM is one attempt's: the job retried, here or elsewhere,
		// or sent back to the queue no longer runs in it.
		ReapWindowsVMs(func(job string, attempt int) bool {
			return !keep[fmt.Sprintf("%s-r%d", job, attempt)] && coordinatorJobID.MatchString(job) && owns(job) &&
				!attemptStartedWithin(job, attempt, grace, now)
		})
	}
	return res
}

// localJobAttempts finds every job attempt with live processes on this
// machine (systemd scopes and runner services, or runtime directories that
// are alive, see runtimeDirAlive), keyed "<job>-r<attempt>", with the time
// it started.
func localJobAttempts() map[string]time.Time {
	out := map[string]time.Time{}
	note := func(key string, at time.Time) {
		job, attempt, ok := splitAttemptKey(key)
		if !ok {
			return
		}
		key = fmt.Sprintf("%s-r%d", job, attempt)
		if prev, ok := out[key]; !ok || at.Before(prev) {
			out[key] = at
		}
	}
	if hasSystemdUser() {
		for _, base := range cgroupBases() {
			entries, err := os.ReadDir(base)
			if err != nil {
				continue
			}
			for _, e := range entries {
				name := e.Name()
				var key string
				switch {
				case strings.HasPrefix(name, "takt-runner-") && strings.HasSuffix(name, ".service"):
					key = strings.TrimSuffix(strings.TrimPrefix(name, "takt-runner-"), ".service")
				case strings.HasPrefix(name, "takt-") && strings.HasSuffix(name, ".scope"):
					key = strings.TrimSuffix(strings.TrimPrefix(name, "takt-"), ".scope")
				default:
					continue
				}
				dir := filepath.Join(base, name)
				if !e.IsDir() || !cgroupHasProcs(dir) {
					continue
				}
				at := time.Now()
				if st, err := os.Stat(dir); err == nil {
					at = st.ModTime()
				}
				note(key, startedAt(key, at))
			}
		}
	}
	base := filepath.Dir(JobRuntimeDir("x", 0))
	entries, _ := os.ReadDir(base)
	var procs map[int]procInfo
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(base, e.Name())
		if _, err := os.Stat(filepath.Join(dir, "req.json")); err != nil {
			continue
		}
		if procs == nil {
			procs = listProcs()
		}
		if !runtimeDirAlive(dir, procs) {
			continue
		}
		at := time.Now()
		if st, err := os.Stat(filepath.Join(dir, "req.json")); err == nil {
			at = st.ModTime()
		}
		note(e.Name(), at)
	}
	return out
}

// startedAt prefers the attempt's req.json time (written when it was started)
// over a cgroup directory's time.
func startedAt(key string, fallback time.Time) time.Time {
	job, attempt, ok := splitAttemptKey(key)
	if !ok {
		return fallback
	}
	if st, err := os.Stat(filepath.Join(JobRuntimeDir(job, attempt), "req.json")); err == nil && st.ModTime().Before(fallback) {
		return st.ModTime()
	}
	return fallback
}

// liveRunnerPID returns the attempt's runner pid while that runner is still
// the process holding it: the runner writes its pid file as it starts, so a
// process with that pid that started at another time is someone else's.
func liveRunnerPID(dir string, procs map[int]procInfo) int {
	return livePID(filepath.Join(dir, "pid"), procs)
}

// livePID is the process in file, which was written as it started, or 0.
func livePID(file string, procs map[int]procInfo) int {
	pid := readPID(file)
	if pid <= 1 {
		return 0
	}
	p, ok := procs[pid]
	if !ok {
		return 0
	}
	st, err := os.Stat(file)
	if err != nil {
		return 0
	}
	if started, ok := parsePSStart(p.start); ok {
		if d := st.ModTime().Sub(started); d < -5*time.Second || d > 30*time.Second {
			return 0
		}
	}
	return pid
}

// aliveFile is in an attempt's runtime directory: its runner lived at the
// file's time (leadJob).
const aliveFile = "alive"

// aliveEvery is how often a runner says that it lives.
const aliveEvery = time.Second

// jobSession is the session this process leads as a job's runner, 0 in any
// other process: what is in it is the job's.
var jobSession atomic.Int64

// leadJob makes this process the runner of the attempt in dir, until the
// function it returns is called.
func leadJob(dir string) (done func()) {
	if sid, err := unix.Getsid(0); err == nil && sid == os.Getpid() {
		jobSession.Store(int64(sid))
	}
	mark := filepath.Join(dir, aliveFile)
	_ = os.WriteFile(mark, nil, 0o600)
	lives := func() { _ = os.Chtimes(mark, time.Time{}, time.Now()) }
	lives()
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for t := time.NewTicker(aliveEvery); ; {
			select {
			case <-stop:
				t.Stop()
				return
			case <-t.C:
				lives()
			}
		}
	}()
	return func() {
		close(stop)
		<-stopped
		lives()
		jobSession.Store(0)
	}
}

// leftSession is the session of an attempt whose runner is gone, while some
// of the job is still in it, else 0. A session's number is its runner's. Once
// all of it has ended that number can go to someone else's session, so it is
// the job's only with a process in it from when the runner lived.
func leftSession(dir string, procs map[int]procInfo) int {
	session := readPIDFile(dir)
	if session <= 1 {
		return 0
	}
	if _, ok := procs[session]; ok {
		return 0 // the runner, or another process with its number
	}
	from, err := os.Stat(filepath.Join(dir, "pid"))
	if err != nil {
		return 0
	}
	mark := filepath.Join(dir, aliveFile)
	to, err := os.Stat(mark)
	if err != nil {
		return 0 // a runner from before the mark
	}
	for _, p := range procs {
		started, ok := parsePSStart(p.start)
		if !ok || started.After(to.ModTime()) || started.Before(from.ModTime().Add(-5*time.Second)) {
			continue
		}
		if sid, err := unix.Getsid(p.pid); err == nil && sid == session {
			// Still the job's now, so what it has started since is too.
			_ = os.Chtimes(mark, time.Time{}, time.Now())
			return session
		}
	}
	return 0
}

// sameStart says whether two of ps's lstart are of one process. Linux works
// them out anew each time, and may be a second off.
func sameStart(a, b string) bool {
	if a == b {
		return true
	}
	at, ok1 := parsePSStart(a)
	bt, ok2 := parsePSStart(b)
	return ok1 && ok2 && at.Sub(bt).Abs() <= time.Second
}

// parsePSStart parses ps's lstart ("Sun Nov 29 08:00:01 2026") in local time.
func parsePSStart(s string) (time.Time, bool) {
	t, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", strings.Join(strings.Fields(s), " "), time.Local)
	return t, err == nil
}

// runtimeDirAlive says whether the attempt in dir runs: its runner does, or
// the runner is gone and some of the job isn't. A runner that wrote its
// result saw the job end by itself. What such a job left running was meant
// to stay, as the dev server a --here job starts, so it is nobody's to reap.
func runtimeDirAlive(dir string, procs map[int]procInfo) bool {
	if liveRunnerPID(dir, procs) > 0 {
		return true
	}
	if fileExists(filepath.Join(dir, "result.json")) {
		return false
	}
	note, _ := kinIn(dir)
	return leftSession(dir, procs) > 0 || slices.ContainsFunc(note.Procs, func(k kinProc) bool { return !k.Unsure && !k.Theirs })
}
