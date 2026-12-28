package worker

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// A Windows machine offers linux only once its distro has been set up, and
// its last setup worked; a failure is a blocking note with its reason, and
// the worker tries again after a while, or at once when asked to check
// again. A first container job was lost to a broken distro while doctor
// said "Everything is in order." and capabilities offered linux.
func TestPlanLinuxVMSetup(t *testing.T) {
	now := time.Date(2026, 12, 4, 21, 0, 0, 0, time.UTC)

	never := planLinuxVMSetup(linuxVMSetup{}, false, false, now)
	if never.Ready || !never.Start || never.Note == nil || !never.Note.Blocking || never.Note.Fix != "" ||
		never.Note.What != "Linux VM" || !strings.HasPrefix(never.Note.Detail, "setting up WSL 2 distro takt-linux") {
		t.Errorf("never set up: %+v %+v", never, never.Note)
	}
	if running := planLinuxVMSetup(linuxVMSetup{}, true, true, now); running.Ready || running.Start || running.Note == nil {
		t.Errorf("running: %+v", running)
	}

	failed := linuxVMSetup{Done: true, Error: "installing takt 0.1.0 in the distro: no space", At: now.Add(-time.Minute), Version: model.BuildVersion}
	older := failed
	older.Version = "0.0.9"
	if p := planLinuxVMSetup(older, false, false, now); !p.Start {
		t.Errorf("failed with another build: %+v", p)
	}
	p := planLinuxVMSetup(failed, false, false, now)
	if p.Ready || p.Start || p.Note == nil || !p.Note.Blocking ||
		p.Note.Detail != model.SetupFailed+"installing takt 0.1.0 in the distro: no space; Takt tries again in 9 min, or when takt doctor runs" {
		t.Errorf("failed: %+v %+v", p, p.Note)
	}
	if p := planLinuxVMSetup(failed, false, true, now); !p.Start || !strings.HasSuffix(p.Note.Detail, "; Takt tries again now") {
		t.Errorf("failed, asked to check again: %+v", p)
	}
	if p := planLinuxVMSetup(failed, false, false, now.Add(linuxVMSetupRetry)); !p.Start {
		t.Errorf("failed long ago: %+v", p)
	}
	if p := planLinuxVMSetup(failed, true, false, now); p.Start || p.Ready || !strings.Contains(p.Note.Detail, "again, after: installing takt") {
		t.Errorf("trying again: %+v", p)
	}

	if ok := planLinuxVMSetup(linuxVMSetup{Done: true, At: now}, false, true, now); !ok.Ready || ok.Start || ok.Note != nil {
		t.Errorf("set up: %+v", ok)
	}
}

// What the worker remembers: a failure keeps that a setup once worked, and
// a setup that works clears the failure.
func TestRecordLinuxVMSetup(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	now := time.Now()
	if st := loadLinuxVMSetup(); st.Done || st.Error != "" {
		t.Fatalf("fresh: %+v", st)
	}
	recordLinuxVMSetup(nil, now)
	recordLinuxVMSetup(errors.New("Docker didn't start in the distro within 2 minutes: x\n"), now)
	if st := loadLinuxVMSetup(); !st.Done || st.Error != "Docker didn't start in the distro within 2 minutes: x" {
		t.Fatalf("failed: %+v", st)
	}
	recordLinuxVMSetup(nil, now)
	if st := loadLinuxVMSetup(); !st.Done || st.Error != "" {
		t.Fatalf("worked: %+v", st)
	}
}

// WSL that fails time and again over a while is no passing trouble: the
// machine offers no container jobs any more, and its card and takt status say
// why, until a setup has worked. One failure, a burst of them at once, or some
// with a job in between that WSL took, change nothing.
func TestAWSLThatKeepsFailingIsSaid(t *testing.T) {
	start := time.Date(2026, 12, 4, 21, 0, 0, 0, time.Local)
	fail := fmt.Errorf("setting the distro up: %w: Catastrophic failure\nError code: Wsl/Service/E_UNEXPECTED", errWSLCall)
	const works = -1
	for name, tc := range map[string]struct {
		at      []time.Duration // of each failure, or works
		offered bool
	}{
		"once":                     {[]time.Duration{0}, true},
		"eight jobs at once":       {[]time.Duration{0, 0, 0, 0, 1, 1, 1, 1}, true},
		"twice over a while":       {[]time.Duration{0, 5 * time.Minute}, true},
		"with a job in between":    {[]time.Duration{0, time.Minute, works, 2 * time.Minute, 5 * time.Minute}, true},
		"long ago":                 {[]time.Duration{0, time.Minute, 3 * time.Hour}, true},
		"three times over a while": {[]time.Duration{0, time.Minute, 3 * time.Minute}, false},
		"one job on its only PC":   {[]time.Duration{0, 10 * time.Second, 30 * time.Second, 70 * time.Second, 150 * time.Second}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TAKT_CACHE_DIR", t.TempDir())
			recordLinuxVMSetup(nil, start.Add(-time.Hour))
			now := start
			for _, at := range tc.at {
				if at == works {
					noteWSLWorks()
					continue
				}
				now = start.Add(at)
				recordLinuxVMSetup(fail, now)
			}
			p := planLinuxVMSetup(loadLinuxVMSetup(), false, false, now)
			if p.Ready != tc.offered {
				t.Fatalf("offered %v: %+v", p.Ready, loadLinuxVMSetup())
			}
			if tc.offered {
				return
			}
			want := fmt.Sprintf("%sWSL has failed %d times in a row since 21:00: setting the distro up: WSL doesn't answer: Catastrophic failure Error code: Wsl/Service/E_UNEXPECTED; Takt tries again in 10 min, or when takt doctor runs", model.SetupFailed, len(tc.at))
			if p.Note == nil || !p.Note.Blocking || p.Note.Detail != want {
				t.Errorf("it says %+v, want %s", p.Note, want)
			}
			noteWSLWorks() // a job from before proves no setup
			if planLinuxVMSetup(loadLinuxVMSetup(), false, false, now).Ready {
				t.Error("offered again without a setup")
			}
			recordLinuxVMSetup(nil, now)
			recordLinuxVMSetup(fail, now.Add(time.Minute))
			if !planLinuxVMSetup(loadLinuxVMSetup(), false, false, now).Ready {
				t.Error("one failure after a setup that worked takes it back")
			}
		})
	}
}

// A job's call that WSL fails counts, though the setup before it worked. One
// that got to the distro ends the count, as soon as that is sure.
func TestAHandOverWSLFailsCounts(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	old := wslTookJob
	t.Cleanup(func() { wslTookJob = old })
	recordLinuxVMSetup(nil, time.Now())
	hand := func(res ExecResult) int {
		t.Helper()
		if got := notingWSLFailure(func() (ExecResult, bool) { return res, true }, func(run func() (ExecResult, bool)) ExecResult {
			res, _ := run()
			return res
		}); got != res {
			t.Errorf("%+v became %+v", res, got)
		}
		return loadLinuxVMSetup().Fails
	}
	never := ExecResult{ExitCode: 1, InfraError: "Linux VM (WSL 2): exit status 0xffffffff", VMGone: true, NoRun: true}
	for i, step := range []struct {
		res   ExecResult
		fails int
	}{
		{never, 1},
		{ExecResult{ExitCode: 1, InfraError: "x", VMGone: true, MayRun: true}, 2},
		{ExecResult{ExitCode: 124, InfraError: TimedOut}, 2}, // says nothing of WSL
		{ExecResult{ExitCode: 124, InfraError: TimedOut + "; couldn't confirm that it ended in the Linux VM (WSL doesn't answer)", MayRun: true}, 2},
		{ExecResult{ExitCode: 1, InfraError: "x", VMGone: true}, 2}, // the VM was shut down under it
		{ExecResult{ExitCode: 3}, 0},
		{never, 1},
	} {
		if got := hand(step.res); got != step.fails {
			t.Errorf("step %d: %d failures in a row, want %d", i, got, step.fails)
		}
	}
	wslTookJob = time.Millisecond
	call := func() (ExecResult, bool) { return never, false }
	notingWSLFailure(call, func(run func() (ExecResult, bool)) ExecResult {
		res, _ := run()
		time.Sleep(100 * time.Millisecond) // WSL hangs as it is asked to stop the job
		return res
	})
	if got := loadLinuxVMSetup().Fails; got != 2 {
		t.Errorf("a slow stop ended the count: %d failures in a row, want 2", got)
	}
	call = func() (ExecResult, bool) {
		for end := time.Now().Add(20 * time.Second); loadLinuxVMSetup().Fails != 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Error("a job that runs there doesn't end the count")
				break
			}
		}
		return ExecResult{}, true
	}
	notingWSLFailure(call, func(run func() (ExecResult, bool)) ExecResult {
		res, _ := run()
		return res
	})
}
