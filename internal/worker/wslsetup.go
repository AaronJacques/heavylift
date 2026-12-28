package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"takt.now/takt/internal/filelock"
	"takt.now/takt/internal/model"
)

// A Windows machine offers container jobs only once its Linux VM, Takt's
// WSL 2 distro, has been set up and its last setup worked: its worker sets
// it up by itself as soon as WSL 2 runs and the Linux VM is on, and tries
// again after a failure, while its readiness says why it can't take them.
// A job that found it broken once was lost with "infra failure", and the
// machine still said it was ready and offered linux.

// linuxVMSetupRetry is how long after a failed setup the worker tries
// again by itself; takt doctor and takt status, which ask the machine to
// check again, try at once.
const linuxVMSetupRetry = 10 * time.Minute

// linuxVMSetup is what the worker remembers of its Linux VM's setups, in
// linux-vm/setup.json.
type linuxVMSetup struct {
	Done    bool      `json:"done,omitempty"`  // a setup has worked here
	Error   string    `json:"error,omitempty"` // why the last one failed, "" when it worked
	At      time.Time `json:"at"`
	Version string    `json:"version,omitempty"` // the worker's build that tried it: another tries again at once
	// Fails is how often in a row WSL failed itself, since FailsSince and last
	// at FailedAt, whatever Takt asked of it: with that a distro that has
	// worked is offered until it lasts (wslFailsLast).
	Fails      int       `json:"wsl_fails,omitempty"`
	FailsSince time.Time `json:"wsl_fails_since,omitzero"`
	FailedAt   time.Time `json:"wsl_failed_at,omitzero"`
}

// WSL's own failures are no passing trouble once there were wslFailsMany in a
// row over wslFailsFor: a burst of jobs at a bad moment fails many times at
// once. After wslFailsForget without one they count afresh.
const (
	wslFailsMany   = 3
	wslFailsFor    = 2 * time.Minute
	wslFailsForget = time.Hour
)

func (st linuxVMSetup) wslFailsLast() bool {
	return st.Fails >= wslFailsMany && st.FailedAt.Sub(st.FailsSince) >= wslFailsFor
}

// noteWSLFailed counts one more failure of WSL's own.
func (st *linuxVMSetup) noteWSLFailed(now time.Time) {
	if now.Sub(st.FailedAt) >= wslFailsForget {
		st.Fails, st.FailsSince = 0, now
	}
	st.Fails, st.FailedAt = st.Fails+1, now
}

func linuxVMSetupPath() string { return filepath.Join(linuxVMStateDir(), "setup.json") }

func loadLinuxVMSetup() linuxVMSetup {
	var st linuxVMSetup
	if raw, err := os.ReadFile(linuxVMSetupPath()); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	return st
}

// recordLinuxVMSetup remembers how a setup went: err nil when it worked. That
// WSL didn't answer says nothing against a distro that has worked, unless it
// goes on: then the machine offers no container jobs and says why, until a
// setup has worked again.
func recordLinuxVMSetup(err error, now time.Time) {
	defer lockLinuxVMSetup()()
	st := loadLinuxVMSetup()
	if err == nil {
		saveLinuxVMSetup(linuxVMSetup{Done: true, At: now, Version: model.BuildVersion})
		return
	}
	said := strings.TrimSpace(err.Error())
	if errors.Is(err, errWSLCall) {
		st.noteWSLFailed(now)
		switch {
		case st.wslFailsLast():
			said = fmt.Sprintf("WSL has failed %d times in a row since %s: %s", st.Fails, st.FailsSince.Format("15:04"), oneLine(said))
		case st.Done && st.Error == "":
			saveLinuxVMSetup(st)
			return
		}
	}
	st.At, st.Version, st.Error = now, model.BuildVersion, said
	saveLinuxVMSetup(st)
}

// wslTookJob is how long a call that hands over a job goes on at least once it
// has reached the distro: wsl.exe gives up after 30 seconds.
var wslTookJob = time.Minute

// notingWSLFailure has hand give a job to the distro with run, and counts it
// when WSL failed to. A job that got there ends the count, also while it still
// runs. What hand does after run, such as asking a WSL that hangs to stop the
// job, may take long and shows nothing.
func notingWSLFailure(run func() (ExecResult, bool), hand func(run func() (ExecResult, bool)) ExecResult) ExecResult {
	res := hand(func() (ExecResult, bool) {
		defer time.AfterFunc(wslTookJob, noteWSLWorks).Stop()
		return run()
	})
	switch {
	case res.VMGone && (res.NoRun || res.MayRun):
		recordLinuxVMSetup(fmt.Errorf("%w: %s", errWSLCall, res.InfraError), time.Now())
		expireStaticProbe()
	case !res.VMGone && !res.MayRun && res.InfraError != TimedOut: // out of time, WSL may hang
		noteWSLWorks()
	}
	return res
}

// noteWSLWorks ends a row of WSL's failures that didn't last.
func noteWSLWorks() {
	if loadLinuxVMSetup().Fails == 0 {
		return
	}
	defer lockLinuxVMSetup()()
	if st := loadLinuxVMSetup(); st.Error == "" {
		st.Fails, st.FailsSince, st.FailedAt = 0, time.Time{}, time.Time{}
		saveLinuxVMSetup(st)
	}
}

// lockLinuxVMSetup keeps the runners of other jobs from writing what the
// worker remembers meanwhile.
func lockLinuxVMSetup() (unlock func()) {
	unlock, err := filelock.Lock(linuxVMSetupPath() + ".lock")
	if err != nil {
		return func() {}
	}
	return unlock
}

func saveLinuxVMSetup(st linuxVMSetup) {
	raw, _ := json.Marshal(st)
	p := linuxVMSetupPath()
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	tmp := p + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, p)
	}
}

// linuxVMSetupPlan is what a Windows machine's Linux VM setup means now.
type linuxVMSetupPlan struct {
	Ready bool             // container jobs may come: a setup worked, and the last one too
	Note  *model.ReadyItem // what readiness says, when not Ready
	Start bool             // the worker starts a setup now
}

// planLinuxVMSetup says, from what the worker remembers (st), whether a
// setup runs now (running), and whether someone asked the machine to
// check again (fresh), whether its Linux VM takes jobs, what its
// readiness says, and whether to set it up now. It is about WSL 2
// working already: what WSL itself lacks comes first.
func planLinuxVMSetup(st linuxVMSetup, running, fresh bool, now time.Time) linuxVMSetupPlan {
	note := func(detail string) *model.ReadyItem {
		return &model.ReadyItem{What: "Linux VM", Detail: detail, Blocking: true}
	}
	switch {
	case running && st.Error != "":
		return linuxVMSetupPlan{Note: note("setting up WSL 2 distro " + LinuxVMName + " again, after: " + st.Error)}
	case running:
		return linuxVMSetupPlan{Note: note("setting up WSL 2 distro " + LinuxVMName + " (once, a few minutes)")}
	case st.Error != "":
		next := st.At.Add(linuxVMSetupRetry)
		// A worker that has updated itself since tries at once: a build
		// the coordinator didn't serve yet is a common reason.
		start := fresh || !now.Before(next) || st.Version != model.BuildVersion
		when := "Takt tries again in " + untilWords(next.Sub(now)) + ", or when takt doctor runs"
		if start {
			when = "Takt tries again now"
		}
		return linuxVMSetupPlan{Note: note(model.SetupFailed + st.Error + "; " + when), Start: start}
	case !st.Done:
		return linuxVMSetupPlan{Note: note("setting up WSL 2 distro " + LinuxVMName + " (once, a few minutes)"), Start: true}
	}
	return linuxVMSetupPlan{Ready: true}
}
