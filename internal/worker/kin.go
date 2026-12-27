//go:build !windows

package worker

import (
	"cmp"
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
//   - On a Mac the kernel names the process that started another, by numbers
//     nobody gets again, after that one has ended too. The runner looks at
//     the machine's processes many times a second (kinWatch), so it knows
//     every parent that lived for a moment, and writes down what the job has
//     running where a stop wouldn't find it.
//   - The job's environment names its attempt (runMarkEnv), and what the job
//     starts inherits it. That finds what came and went between two looks.
//     macOS doesn't show the environment of its own programs, though, and a
//     job may start one with another.
//
// An app that the job has the system open (`open` on a Mac, xdg-open on some
// Linux desktops) gets that environment too, and so does what is started
// from it. That is the person's all the same, who goes on using it. The
// system started the app, not the job, and the kernel says so. But once such
// an app was open, the environment alone no longer tells the job's daemon
// from the app's.
//
// Only what is known to be the job's is stopped. What may be is left alone,
// and the stop names it.

// births lists this machine's processes with who started them, where the
// kernel says so. envOf is the environment a process started with, pathOf its
// program and sessionOf its session. Tests replace them.
var (
	births    = systemBirths
	envOf     = procEnv
	pathOf    = procPath
	sessionOf = func(pid int) int { // 0: it has ended
		sid, err := unix.Getsid(pid)
		if err != nil {
			return 0
		}
		return sid
	}
)

// kinProc is a process outside the runner's session that is the job's, or,
// with Unsure, one that may be, or, with Theirs, one that only looks like
// the job's: an app the job had the system open started it, and has ended.
type kinProc struct {
	PID    int    `json:"pid"`
	Start  int64  `json:"start"`
	ID     uint64 `json:"id"`
	Unsure bool   `json:"unsure,omitempty"`
	Theirs bool   `json:"theirs,omitempty"`
}

// kinNote is what a runner writes down for whoever stops its job.
type kinNote struct {
	Runner uint64    `json:"runner"`           // the kernel's number for it
	Opened uint64    `json:"opened,omitempty"` // and for the first app the job may have had the system open
	Procs  []kinProc `json:"procs,omitempty"`  // those that run
}

type kinship int

const (
	notKin kinship = iota
	ofJob
	maybeKin
	unmarked // of an environment: it is there to see, and names no job
)

// launchdID is launchd, the first process on a Mac, by its own number and by the
// kernel's, and leads the first session.
const launchdID = 1

// family is this machine's processes, by who started them.
type family struct {
	procs   []darwinproc.Birth // by ID: a parent comes before its children
	byPID   map[int]darwinproc.Birth
	byID    map[uint64]darwinproc.Birth
	launchd int32 // its version
}

// readFamily is empty where the kernel doesn't say.
func readFamily() (family, error) {
	procs, err := births()
	if err != nil {
		return family{}, err
	}
	slices.SortFunc(procs, func(a, b darwinproc.Birth) int { return cmp.Compare(a.ID, b.ID) })
	f := family{procs: procs, byPID: make(map[int]darwinproc.Birth, len(procs)), byID: make(map[uint64]darwinproc.Birth, len(procs))}
	for _, p := range procs {
		f.byPID[p.PID], f.byID[p.ID] = p, p
	}
	f.launchd = f.byID[launchdID].Version
	return f, nil
}

// launched says whether launchd itself started p, as it does the system's
// services and every app that is opened, but nothing of a job. The parent
// alone doesn't tell: the kernel names launchd as that of an orphan too, once
// that runs another program (`nohup server &`, and the shell ends).
func (f family) launched(p darwinproc.Birth) bool {
	if p.Parent != launchdID {
		return false
	}
	if p.ParentVersion != 0 {
		return p.ParentVersion == f.launchd
	}
	// This macOS doesn't tell the two apart. Apps are in launchd's session,
	// which nothing else can enter. Services may have one of their own, as
	// daemons do, but show nothing.
	sid := sessionOf(p.PID)
	return sid <= launchdID || sid == p.PID && markSays(p.PID, "") == maybeKin
}

// openedApp says whether p, which launchd started, and whose environment says
// mark, may be an app that the job had the system open. Such an app carries
// the job's mark. Some hide that, Apple's own among them, so one that shows
// nothing may be one too.
func openedApp(p darwinproc.Birth, mark kinship) bool {
	switch mark {
	case ofJob:
		return true
	case maybeKin:
		return isApp(pathOf(p.PID))
	}
	return false
}

// isApp says whether the program at path is an app's own, not a service or an
// extension that comes with one, nor one of the many that macOS keeps for
// itself and starts whenever it likes. Nobody starts a server from those.
func isApp(path string) bool {
	app := strings.LastIndex(path, ".app/")
	return app >= 0 && app > strings.LastIndex(path, ".xpc/") && app > strings.LastIndex(path, ".appex/") &&
		!strings.HasPrefix(path, "/System/Library/")
}

// kinFile is in an attempt's runtime directory: its kinNote.
const kinFile = "kin.json"

// kinWatch follows the processes of the job whose first one is root.
type kinWatch struct {
	root int
	key  string // the attempt's, in its processes' environment
	dir  string // its runtime directory, "" when it has none

	mu    sync.Mutex
	last  map[uint64]kinSeen // the processes there were at the last look
	apps  map[uint64]bool    // the apps the job may have had the system open, those that have ended too
	wrote kinNote
	done  chan struct{}
}

// kinSeen is what the last look knew of a process.
type kinSeen struct {
	is       kinship
	version  int32
	launched bool

	// Of the program it runs, as the version tells: what its environment
	// says (markSays), how often that was read, and openedApp.
	mark  kinship
	reads int
	app   bool
}

// kinReads is how often a look reads the environment of a program that shows
// nothing: it may only be starting, or be launchd's helper, which becomes the
// app. One that showed something is read once. Reading them all each time is
// most of what a look costs, on a Mac with many processes several times the
// rest.
const kinReads = 10

// read reads what p's environment says to the job attempt key, unless that
// is known.
func (s *kinSeen) read(p darwinproc.Birth, key string) {
	if p.Version != 0 && s.reads > 0 && (s.mark != maybeKin || s.reads >= kinReads) {
		return
	}
	s.mark, s.reads = markSays(p.PID, key), s.reads+1
	s.app = s.launched && openedApp(p, s.mark)
}

// kinEvery is how often a job's processes are looked at.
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

// stop ends the watch, with a last look at what the job leaves.
func (k *kinWatch) stop() {
	close(k.done)
	k.look()
}

// look sorts the processes that came since the last look, and writes down
// what changed. It says whether this machine can tell.
func (k *kinWatch) look() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	f, err := readFamily()
	runner := f.byPID[os.Getpid()].ID
	if err != nil || runner == 0 {
		return false
	}
	now := make(map[uint64]kinSeen, len(f.procs))
	var found []kinProc
	for _, p := range f.procs {
		s, seen := k.last[p.ID]
		launched := p.ID > runner && f.launched(p)
		if !seen || s.launched && !launched {
			s.is = k.born(p, runner, launched, now)
		}
		if s.version != p.Version || s.launched != launched {
			s.version, s.launched, s.reads = p.Version, launched, 0
		}
		if launched {
			s.read(p, k.key)
			delete(k.apps, p.ID)
			if s.app {
				if k.apps == nil {
					k.apps = map[uint64]bool{}
				}
				k.apps[p.ID] = true
			}
		}
		app := k.openedBefore(p.ID)
		if s.is == maybeKin { // looked at again too: a new program may show it
			s.read(p, k.key)
			s.is = strayKin(s.mark, app)
		}
		theirs := false
		if s.is == notKin && app && !launched {
			if _, alive := f.byID[p.Parent]; !alive || p.Parent == launchdID {
				s.read(p, k.key)
				theirs = s.mark == ofJob
			}
		}
		now[p.ID] = s
		if theirs || s.is == maybeKin || s.is == ofJob && !inSession(p.PID, int(jobSession.Load())) {
			found = append(found, kinProc{PID: p.PID, Start: p.Start, ID: p.ID, Unsure: s.is == maybeKin, Theirs: theirs})
		}
	}
	k.last = now
	note := kinNote{Runner: runner, Procs: found}
	for id := range k.apps {
		if note.Opened == 0 || id < note.Opened {
			note.Opened = id
		}
	}
	if note.Runner == k.wrote.Runner && note.Opened == k.wrote.Opened && slices.Equal(note.Procs, k.wrote.Procs) {
		return true
	}
	k.wrote = note
	if k.dir == "" {
		return true
	}
	raw, _ := json.Marshal(note)
	file := filepath.Join(k.dir, kinFile)
	if os.WriteFile(file+".tmp", raw, 0o600) == nil {
		_ = os.Rename(file+".tmp", file)
	}
	return true
}

// born says whose p is, which wasn't there at the last look, by who started
// it. now is what this look has sorted so far.
func (k *kinWatch) born(p darwinproc.Birth, runner uint64, launched bool, now map[uint64]kinSeen) kinship {
	switch {
	case p.ID <= runner:
		return notKin // there before the job
	case p.Parent == runner && p.PID == k.root:
		return ofJob
	case p.Parent == runner: // a helper of the runner's
		return notKin
	case launched:
		return notKin
	}
	for _, seen := range []map[uint64]kinSeen{now, k.last} {
		if p.Parent != launchdID {
			if s, ok := seen[p.Parent]; ok {
				return s.is
			}
			continue
		}
		for _, s := range seen { // an orphan that runs another program by now
			if s.version != 0 && s.version == p.ParentVersion {
				return s.is
			}
		}
	}
	// A session is entered by being born in it, so it tells as much.
	if session := int(jobSession.Load()); session != 0 {
		switch sessionOf(p.PID) {
		case session:
			return ofJob
		case launchdID: // an app's
			return notKin
		}
	}
	return maybeKin
}

// openedBefore says whether the job may have had an app opened before the
// process id came, which that one may be from.
func (k *kinWatch) openedBefore(id uint64) bool {
	for app := range k.apps {
		if app < id {
			return true
		}
	}
	return false
}

// now is what a stop is to know of the job.
func (k *kinWatch) now() kinNote {
	if k == nil {
		return kinNote{}
	}
	k.look()
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.wrote
}

func inSession(pid, session int) bool {
	return session != 0 && sessionOf(pid) == session
}

// kinIn is what the runner of the attempt whose runtime directory is dir
// wrote down, of its processes those that still run. It says false when
// there is nothing.
func kinIn(dir string) (kinNote, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, kinFile))
	var note kinNote
	if err != nil || json.Unmarshal(raw, &note) != nil {
		return kinNote{}, false
	}
	if len(note.Procs) == 0 {
		return note, true
	}
	f, err := readFamily()
	note.Procs = slices.DeleteFunc(note.Procs, func(w kinProc) bool {
		// The numbers start again with the machine, the time doesn't.
		p, ok := f.byID[w.ID]
		return err != nil || !ok || p.PID != w.PID || p.Start != w.Start
	})
	return note, true
}

// sortKin splits what the runner noted into the job's processes and those
// that may be, after one more look at their environment.
func sortKin(note kinNote, key string) (ours, unsure []kinProc) {
	whose := func(p kinProc, mark kinship) kinship {
		return strayKin(mark, note.Opened != 0 && note.Opened < p.ID)
	}
	for _, p := range note.Procs {
		if p.Theirs {
			continue
		}
		is := ofJob
		if p.Unsure {
			is = whose(p, markSays(p.PID, key))
		}
		switch is {
		case ofJob:
			ours = append(ours, p)
		case maybeKin:
			unsure = append(unsure, p)
		}
	}
	marks := marksAsOwners(unsure, key)
	unsure = slices.DeleteFunc(unsure, func(p kinProc) bool {
		mark, ok := marks[p.PID]
		if !ok {
			return false
		}
		is := whose(p, mark)
		if is == ofJob {
			ours = append(ours, p)
		}
		return is != maybeKin
	})
	return ours, unsure
}

// markSays is what the environment of pid tells: that it is of the job
// attempt key, that it is of another, that it names none (unmarked), or
// nothing (maybeKin), as macOS hides it or its owner isn't us. A program
// started with an emptied one has no PATH either.
func markSays(pid int, key string) kinship {
	says := maybeKin
	for _, kv := range envOf(pid) {
		switch k, v, _ := strings.Cut(string(kv), "="); {
		case k == runMarkEnv && v == key:
			return ofJob
		case k == runMarkEnv && v != "":
			return notKin
		case k == "PATH":
			says = unmarked
		}
	}
	return says
}

// markedKin is markSays of a process that has the mark if it is the job's.
func markedKin(pid int, key string) kinship {
	if says := markSays(pid, key); says != unmarked {
		return says
	}
	return notKin
}

// strayKin says whose a process is that came while the job ran, from a parent
// nobody saw, and whose environment says mark. That it names no job proves
// nothing then: the job may have started it with an environment of its own
// (`env -i PATH=... server`). Nor does the job's name, with app: the job may
// have had an app opened before, which passes the same on.
func strayKin(mark kinship, app bool) kinship {
	if mark == unmarked || mark == ofJob && app {
		return maybeKin
	}
	return mark
}

// whose says whose p is, which carries the job's mark, and which neither the
// job's tree nor what the runner noted has.
func (t *stopTargets) whose(pid int, f family) kinship {
	if ownUnit(pid, t.mark) {
		return notKin
	}
	p, ok := f.byPID[pid]
	if !ok { // Linux, where every app is in a unit of its own or a child of the job's
		return ofJob
	}
	for top, ok := p, true; ok; top, ok = f.byID[top.Parent] {
		if _, ours := t.known[top.PID]; ours || top.PID == os.Getpid() {
			return ofJob
		}
		if t.theirs[top.ID] {
			return notKin
		}
		if f.launched(top) {
			// Takt's own service, which launchd starts too, shows that it
			// has no mark: the job's runner is below it.
			if markedKin(top.PID, t.mark) == notKin {
				return ofJob
			}
			return notKin
		}
		if top.Parent == launchdID {
			break // adopted
		}
	}
	switch {
	case t.session != 0 && sessionOf(pid) == launchdID:
		return notKin // the job is in another, and an app's child stays there
	case t.unwatched || t.opened != 0 && t.opened < p.ID:
		return maybeKin
	}
	for _, app := range f.procs { // since the runner's last look
		if app.ID > t.runner && app.ID < p.ID && t.runner != 0 && f.launched(app) && openedApp(app, markSays(app.PID, t.mark)) {
			return maybeKin
		}
	}
	return ofJob
}

// procRoot is /proc; tests replace it.
var procRoot = "/proc"

// ownUnit says whether pid is in a unit of its own of the user's service
// manager, neither the job's nor the one Takt runs in. Linux desktops that
// open an app through systemd, as KDE's xdg-open does, put it in one, and the
// job's own scope never had it.
func ownUnit(pid int, key string) bool {
	unit := func(pid string) string {
		raw, _ := os.ReadFile(filepath.Join(procRoot, pid, "cgroup"))
		_, path, _ := strings.Cut(string(raw), "0::")
		path, _, _ = strings.Cut(path, "\n")
		_, path, _ = strings.Cut(path, "/user@")
		parts := strings.Split(path, "/")[1:]
		for i := len(parts) - 1; i >= 0; i-- {
			if strings.HasSuffix(parts[i], ".scope") || strings.HasSuffix(parts[i], ".service") {
				return parts[i]
			}
		}
		return ""
	}
	is := unit(strconv.Itoa(pid))
	return is != "" && is != unit("self") && is != "takt-"+key+".scope" && is != "takt-runner-"+key+".service"
}

// marksAsOwners is markSays for processes whose environment only their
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
			fmt.Println(pid, int(markSays(pid, args[0])))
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
