//go:build !windows

package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"takt.now/takt/internal/darwinproc"
)

// kinTestProc is a process as the kernel shows it. Its number is its pid too.
type kinTestProc struct {
	id, parent             uint64
	version, parentVersion int32
	session                int
	env, path              string
}

const (
	tLaunchd, tRunner, tJob = 1, 1 << 29, 1<<29 + 1
	tDead                   = 1<<29 + 20 // the process's parent, which has ended
	tProc                   = 1<<29 + 30 // the process in question
	tMark                   = "PATH=/bin " + runMarkEnv + "=j-r0"
	tPlain                  = "PATH=/bin"
	tOther                  = "PATH=/bin " + runMarkEnv + "=k-r0"
	tHidden                 = ""
	tAppPath                = "/Applications/Editor.app/Contents/MacOS/Editor"
)

// Whose a process is, in every case there is: its parent, whether that was
// seen, its session, what its environment shows, and whether it runs another
// program since its parent ended. What came of the job ends, what came of an
// app that the job had opened never does, and what may be of either is named.
func TestWhoseAProcessIs(t *testing.T) {
	const (
		ends  = "ends"
		named = "named"
		left  = "left alone"
	)
	launched := func(id uint64, env, path string) kinTestProc {
		return kinTestProc{id: id, parent: tLaunchd, version: int32(id), parentVersion: 5, session: tLaunchd, env: env, path: path}
	}
	before, after := launched(tDead-5, tMark, tAppPath), launched(tProc+5, tMark, tAppPath)
	// The dead parent, as it was seen: the job's, or the app's.
	jobs := kinTestProc{id: tDead, parent: tJob, version: tDead, parentVersion: tJob, session: tRunner}
	apps := kinTestProc{id: tDead, parent: before.id, version: tDead, parentVersion: before.version, session: tLaunchd}
	seen := func(p ...kinTestProc) []kinTestProc { return p }

	for _, c := range []struct {
		name    string
		seen    []kinTestProc // at the look before the process comes
		with    []kinTestProc // beside it
		session int           // 0: its own
		env     string
		want    string // when the runner looked all the time
		cold    string // when it hasn't looked since the job began
	}{
		{"the job started it, and it shows that", seen(jobs), nil, 0, tMark, ends, ends},
		{"the job started it, and it shows nothing", seen(jobs), nil, 0, tHidden, ends, left},
		{"the job started it with another environment", seen(jobs), nil, 0, tPlain, ends, left},
		{"the job started it after an app came", seen(before, jobs), seen(before), 0, tMark, ends, named},
		{"the app started it", seen(before, apps), seen(before), 0, tMark, left, named},
		{"the app started it, in the app's session", seen(before, apps), seen(before), tLaunchd, tMark, left, left},
		{"the app started it and has quit", seen(before, apps), nil, 0, tMark, left, ends /* nobody saw an app */},
		{"nobody saw its parent, in the job's session", nil, nil, tRunner, tHidden, ends, ends},
		{"nobody saw its parent, in the apps' session", nil, nil, tLaunchd, tMark, left, left},
		{"nobody saw its parent", nil, nil, 0, tMark, ends, ends},
		{"nobody saw its parent, and an app came later", nil, seen(after), 0, tMark, ends, ends},
		{"nobody saw its parent, and an app was there", seen(before), seen(before), 0, tMark, named, named},
		{"nobody saw its parent, and an app has quit", seen(before), nil, 0, tMark, named, ends /* nobody saw an app */},
		{"nobody saw its parent, and an app that hides whose it is was there", nil, seen(launched(before.id, tHidden, tAppPath)), 0, tMark, named, named},
		{"nobody saw its parent, and an app of the person's was there", nil, seen(launched(before.id, tPlain, tAppPath)), 0, tMark, ends, ends},
		{"nobody saw its parent, and a service was there", nil, seen(launched(before.id, tHidden, "/usr/libexec/served")), 0, tMark, ends, ends},
		{"nobody saw its parent, and an app that macOS keeps for itself was there", nil, seen(launched(before.id, tHidden, "/System/Library/CoreServices/ManagedClient.app/Contents/MacOS/ManagedClient")), 0, tMark, ends, ends},
		{"nobody saw its parent, and an app's service was there", nil, seen(launched(before.id, tHidden, "/Applications/Editor.app/Contents/XPCServices/helper.xpc/Contents/MacOS/helper")), 0, tMark, ends, ends},
		{"nobody saw its parent, and it shows nothing", nil, nil, 0, tHidden, named, left},
		{"nobody saw its parent, and it names no job", nil, nil, 0, tPlain, named, left},
		{"nobody saw its parent, and it names another job", nil, nil, 0, tOther, left, left},
	} {
		for _, exec := range []bool{false, true} {
			p := kinTestProc{id: tProc, parent: tDead, version: tProc, parentVersion: tDead, session: c.session, env: c.env}
			name := c.name
			if exec { // its parent has ended, and it runs another program
				name += ", and ran another program"
				p.parent, p.version = tLaunchd, tProc+1
			}
			t.Run(name, func(t *testing.T) {
				k := kinTestWatch(t)
				first := k.now()
				kinTestShows(append(slices.Clone(c.seen), c.with...))
				k.look()
				kinTestShows(append(slices.Clone(c.with), p))
				if got := kinTestFate(k.now(), true); got != c.want {
					t.Errorf("it is %s, want %s", got, c.want)
				}
				if got := kinTestFate(kinNote{Runner: first.Runner}, true); got != c.cold {
					t.Errorf("unlooked, it is %s, want %s", got, c.cold)
				}
			})
		}
	}

	// What launchd starts is never the job's, whatever it shows, be it in
	// launchd's session or in its own.
	for name, env := range map[string]string{"shows the job": tMark, "shows nothing": tHidden, "names no job": tPlain, "names another job": tOther} {
		for _, session := range []int{tLaunchd, 0} {
			for _, path := range []string{tAppPath, "/usr/libexec/served"} {
				k := kinTestWatch(t)
				p := launched(tProc, env, path)
				p.session = session
				kinTestShows([]kinTestProc{p})
				if note := k.now(); len(note.Procs) != 0 || kinTestFate(note, true) != left {
					t.Errorf("launchd started %s, which %s (session %d): noted %+v, it is %s", path, name, session, note, kinTestFate(note, true))
				}
			}
		}
	}

	// It can run one program after another: first a shell, which shows nothing.
	for _, app := range []bool{false, true} {
		k, with, want := kinTestWatch(t), []kinTestProc(nil), ends
		if app {
			with, want = seen(before), named
		}
		p := kinTestProc{id: tProc, parent: tLaunchd, version: tProc + 1, parentVersion: tDead}
		kinTestShows(append(with, p))
		if got := kinTestFate(k.now(), true); got != named {
			t.Errorf("an orphan's shell is %s", got)
		}
		p.version, p.env = tProc+2, tMark
		kinTestShows(append(with, p))
		if got := kinTestFate(k.now(), true); got != want {
			t.Errorf("what an orphan's shell became is %s, want %s (an app was there: %v)", got, want, app)
		}
	}

	// With the runner gone an app may have come and quit unseen. What the
	// runner knew stands.
	k := kinTestWatch(t)
	p := kinTestProc{id: tProc, parent: tDead, version: tProc, parentVersion: tDead, env: tMark}
	kinTestShows([]kinTestProc{p})
	if got := kinTestFate(kinNote{Runner: tRunner}, false); got != named {
		t.Errorf("with no runner it is %s", got)
	}
	if got := kinTestFate(k.now(), false); got != ends {
		t.Errorf("with no runner, but noted, it is %s", got)
	}

	// A macOS that doesn't say who started an orphan: its shell looks like
	// a service, and is looked at again.
	k = kinTestWatch(t)
	p = kinTestProc{id: tProc, parent: tLaunchd, version: tProc + 1}
	kinTestShows([]kinTestProc{p})
	if note := k.now(); len(note.Procs) != 0 {
		t.Errorf("what may be a service is noted: %+v", note)
	}
	p.version, p.env = tProc+2, tMark
	kinTestShows([]kinTestProc{p})
	if note := k.now(); kinTestFate(note, true) != ends || kinTestFate(kinNote{Runner: tRunner}, true) != ends || len(note.Procs) != 1 {
		t.Errorf("then %+v, it is %s", note, kinTestFate(note, true))
	}
	p.session = tLaunchd // an app
	k = kinTestWatch(t)
	kinTestShows([]kinTestProc{p})
	if note := k.now(); note.Opened != tProc || len(note.Procs) != 0 || kinTestFate(note, true) != left {
		t.Errorf("an app: %+v, it is %s", note, kinTestFate(note, true))
	}
}

// Only a few of the unsure are named: first those that may well be the job's.
func TestTheLikeliestAreNamedFirst(t *testing.T) {
	kinTestWatch(t)
	kinTestShows([]kinTestProc{{id: tProc, env: tHidden}, {id: tProc + 1, env: tPlain}, {id: tProc + 2, env: tHidden}, {id: tProc + 3, env: tMark}})
	job := &stopTargets{mark: "j-r0", unsure: map[int]bool{tProc: true, tProc + 1: true, tProc + 2: true, tProc + 3: true}}
	if got, want := job.likelyFirst(), []int{tProc + 3, tProc + 1, tProc, tProc + 2}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// The runner looks ten times a second for as long as its job runs, at every
// process of the machine. It reads what each program's environment says once,
// and a few times where that shows nothing.
func TestKinWatchReadsAProgramsEnvironmentOnce(t *testing.T) {
	k := kinTestWatch(t)
	reads := map[int]int{}
	env := envOf
	envOf = func(pid int) [][]byte { reads[pid]++; return env(pid) }
	launched := func(id uint64, env string) kinTestProc {
		return kinTestProc{id: id, parent: tLaunchd, version: int32(id), parentVersion: 5, session: tLaunchd, env: env, path: "/usr/libexec/served"}
	}
	orphan := func(id uint64, env string) kinTestProc {
		return kinTestProc{id: id, parent: tDead, version: int32(id), parentVersion: tDead, env: env}
	}
	procs := []kinTestProc{
		launched(tProc, tMark), launched(tProc+1, tPlain), orphan(tProc+2, tPlain), orphan(tProc+3, tMark),
		launched(tProc+4, tHidden), orphan(tProc+5, tHidden),
	}
	look := func(want ...int) {
		t.Helper()
		clear(reads)
		kinTestShows(procs)
		for range 5 * kinReads {
			k.look()
		}
		for i, n := range want {
			if got := reads[tProc+i]; got != n {
				t.Errorf("process %d: its environment was read %d times, want %d", i, got, n)
			}
		}
	}
	look(1, 1, 1, 1, kinReads, kinReads)
	look(0, 0, 0, 0, 0, 0)
	// Another program may show what the one before didn't.
	procs[4].version, procs[4].env, procs[4].path = tProc+100, tMark, tAppPath
	procs[5].version, procs[5].env = tProc+101, tOther
	look(0, 0, 0, 0, 1, 1)
	if note := k.now(); note.Opened != tProc || slices.ContainsFunc(note.Procs, func(p kinProc) bool { return p.PID == tProc+5 }) {
		t.Errorf("%+v", note)
	}
}

// With the runner gone, a daemon it noted keeps the attempt alive, so the
// reaper stops it. What an app that the job opened runs doesn't, nor does what
// may be anyone's: no stop ends those, and the reaper would try for ever.
func TestOnlyTheJobsOwnKeepsAnAttemptAlive(t *testing.T) {
	kinTestWatch(t)
	kinTestShows([]kinTestProc{{id: tProc, env: tMark}})
	for _, c := range []struct {
		name string
		proc kinProc
		want bool
	}{
		{"the job's", kinProc{PID: tProc, ID: tProc}, true},
		{"an app's", kinProc{PID: tProc, ID: tProc, Theirs: true}, false},
		{"anyone's", kinProc{PID: tProc, ID: tProc, Unsure: true}, false},
		{"the job's, ended", kinProc{PID: tProc + 1, ID: tProc + 1}, false},
	} {
		dir := t.TempDir()
		raw, _ := json.Marshal(kinNote{Runner: tRunner, Procs: []kinProc{c.proc}})
		if err := os.WriteFile(filepath.Join(dir, kinFile), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := runtimeDirAlive(dir, nil); got != c.want {
			t.Errorf("%s: alive %v, want %v", c.name, got, c.want)
		}
	}
}

var kinTestProcs []kinTestProc

// kinTestShows makes ps the machine's processes, besides launchd, the runner
// and its job.
func kinTestShows(ps []kinTestProc) {
	kinTestProcs = append([]kinTestProc{
		{id: tLaunchd, version: 5, session: tLaunchd},
		{id: tRunner, parent: tLaunchd, version: tRunner, parentVersion: 5, session: tRunner, env: tPlain},
		{id: tJob, parent: tRunner, version: tJob, parentVersion: tRunner, session: tRunner, env: tMark},
	}, ps...)
}

// kinTestWatch is this process as the runner of a job on such a machine.
func kinTestWatch(t *testing.T) *kinWatch {
	t.Helper()
	pid := func(p kinTestProc) int {
		if p.id == tRunner {
			return os.Getpid()
		}
		return int(p.id)
	}
	find := func(of int) kinTestProc {
		i := slices.IndexFunc(kinTestProcs, func(p kinTestProc) bool { return pid(p) == of })
		if i < 0 {
			return kinTestProc{}
		}
		return kinTestProcs[i]
	}
	oldBirths, oldEnv, oldPath, oldSession := births, envOf, pathOf, sessionOf
	t.Cleanup(func() {
		births, envOf, pathOf, sessionOf = oldBirths, oldEnv, oldPath, oldSession
		jobSession.Store(0)
	})
	births = func() (out []darwinproc.Birth, _ error) {
		for _, p := range kinTestProcs {
			out = append(out, darwinproc.Birth{PID: pid(p), ID: p.id, Parent: p.parent, Version: p.version, ParentVersion: p.parentVersion})
		}
		return out, nil
	}
	envOf = func(pid int) [][]byte { return splitWords(find(pid).env) }
	pathOf = func(pid int) string { return find(pid).path }
	sessionOf = func(pid int) int {
		if p := find(pid); p.session != 0 {
			return p.session
		}
		return pid
	}
	jobSession.Store(tRunner)
	kinTestShows(nil)
	k := &kinWatch{root: tJob, key: "j-r0"}
	k.look()
	return k
}

func splitWords(s string) (out [][]byte) {
	for _, w := range strings.Fields(s) {
		out = append(out, []byte(w))
	}
	return out
}

// kinTestFate is what a stop that has note does with tProc.
func kinTestFate(note kinNote, watched bool) string {
	t := treeTargets(nil, 0, tRunner)
	t.mark, t.runner, t.opened, t.unwatched = "j-r0", note.Runner, note.Opened, !watched
	ours, unsure := sortKin(note, t.mark)
	for _, k := range note.Procs {
		if k.Theirs {
			t.theirs[k.ID] = true
		}
	}
	is := func(p kinProc) bool { return p.PID == tProc }
	if slices.ContainsFunc(ours, is) || sessionOf(tProc) == tRunner {
		return "ends"
	}
	for _, p := range t.marked(map[int]procInfo{tProc: {pid: tProc, ppid: 1, pgid: tProc}}) {
		if p.pid == tProc {
			return "ends"
		}
	}
	if slices.ContainsFunc(unsure, is) || t.unsure[tProc] {
		return "named"
	}
	return "left alone"
}
