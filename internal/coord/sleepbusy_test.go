package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
)

// sleepyPC is win-pc, which can sleep and wake, running a job. slept counts
// the times it was told to sleep, answering with sleepErr, and woke the wakes
// Takt began for queued work.
type sleepyPC struct {
	c            *Coordinator
	f            *fakeWorker
	j            model.Job
	drop         context.CancelFunc
	slept, woken *atomic.Int32
}

func newSleepyPC(t *testing.T, sleepErr error) sleepyPC {
	t.Helper()
	setFor(t, &SleepStopWait, 2*time.Second)
	setFor(t, &RequeueStopWait, 6*time.Second)
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	p := sleepyPC{c: c, f: newFakeWorker(), slept: &atomic.Int32{}, woken: &atomic.Int32{}}
	c.probeFn = func(ctx context.Context, m model.Machine) (model.Machine, error) {
		m, err := linuxProbe(ctx, m)
		m.Power = ready()
		return m, err
	}
	c.wakeFn = func(context.Context, string) (time.Duration, error) { p.woken.Add(1); return 0, nil }
	calls := p.f.calls("win-pc")
	calls["sleep"] = link.Command(func(context.Context, []string, io.Reader, io.Writer) (any, error) {
		p.slept.Add(1)
		return nil, sleepErr
	})
	p.drop = linkWorkerCalls(t, c, "win-pc", false, calls)
	c.StartLoops()
	waitFor(t, "win-pc to say it can sleep", 20*time.Second, func() bool {
		m, _, _ := c.store.GetMachine("win-pc")
		return m.Online && m.Power.Ready()
	})
	if p.j, err = c.Submit(shippedJob()); err != nil {
		t.Fatal(err)
	}
	startedTimes(t, p.f, 1)
	return p
}

func (p sleepyPC) machine() model.Machine {
	m, _, _ := p.c.store.GetMachine("win-pc")
	return m
}

func (p sleepyPC) job() model.Job {
	j, _, _ := p.c.store.GetJob(p.j.ID)
	return j
}

// Asked to, Takt puts a machine to sleep under its job: the job is back in the
// queue once it was stopped there, and doesn't wake the machine for itself.
// Without the ask, a busy machine is refused as before. Jobs on again, awake,
// the job starts over.
func TestSleepRequeueSleepsABusyMachine(t *testing.T) {
	p := newSleepyPC(t, nil)
	if err := p.c.Sleep("win-pc"); err == nil || err.Error() != "win-pc is running 1 job(s); it sleeps once they finish" {
		t.Fatalf("a plain sleep: %v", err)
	}
	if m := p.machine(); m.Paused() || m.Asleep() || p.job().State != model.StateRunning {
		t.Fatalf("a refused sleep changed something: %+v", m)
	}
	// One that shares the job's run names win-pc too, and runs nothing there.
	twin := p.job()
	twin.ID, twin.AttachedTo = jobB, p.j.ID
	if err := p.c.store.SaveJob(twin); err != nil {
		t.Fatal(err)
	}
	res, err := p.c.SleepRequeue("win-pc")
	if err != nil || !reflect.DeepEqual(res, SleepResult{Asleep: "win-pc", Requeued: 1, JobsOff: true}) {
		t.Fatalf("%+v %v", res, err)
	}
	if m, j := p.machine(), p.job(); !m.Asleep() || !m.Paused() || p.slept.Load() != 1 || j.State != model.StateQueued || j.Requeues != 1 || j.Stopping != nil {
		t.Fatalf("slept %d times: %+v\n%+v", p.slept.Load(), m, j)
	}
	if s := p.f.stops(); len(s) != 1 || s[0] != p.j.ID {
		t.Fatalf("it was told to stop %v", s)
	}
	for range 3 {
		p.c.scheduleTick()
	}
	time.Sleep(100 * time.Millisecond)
	if n := p.woken.Load(); n != 0 || len(p.f.starts()) != 1 {
		t.Fatalf("the queue woke it %d times, and it started %v", n, p.f.starts())
	}
	// Waking a machine whose jobs are off works, and leaves them off.
	if _, err := p.c.WakeNoWait("win-pc"); err != nil || p.woken.Load() != 1 || !p.machine().Paused() {
		t.Fatalf("waking it: %v", err)
	}
	if err := p.c.setAsleepSince("win-pc", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.c.StopUsing("win-pc", false); err != nil {
		t.Fatal(err)
	}
	startedTimes(t, p.f, 2)
}

// A --here job would run a second time from the queue: it ends for good, the
// answer names it, and so does the one for a machine that didn't sleep. The
// machine sleeps only once it said that the job's run there is over.
func TestSleepRequeueNamesTheHereJobsItEnded(t *testing.T) {
	for name, refusal := range map[string]error{"asleep": nil, "it can't sleep": errors.New("systemctl suspend: denied")} {
		t.Run(name, func(t *testing.T) {
			p := newSleepyPC(t, refusal)
			setFor(t, &SleepStopWait, 10*time.Second)
			here, err := p.c.Submit(hereDeploy())
			if err != nil {
				t.Fatal(err)
			}
			startedTimes(t, p.f, 2)
			jobIn(t, p.c, here.ID, model.StateRunning, 20*time.Second)
			asked, stop := make(chan struct{}, 9), make(chan struct{})
			p.f.mu.Lock()
			p.f.onStop = func(context.Context) error { asked <- struct{}{}; <-stop; return nil }
			p.f.mu.Unlock()
			var res SleepResult
			over := make(chan struct{})
			go func() {
				defer close(over)
				res, err = p.c.SleepRequeue("win-pc")
			}()
			ended := jobIn(t, p.c, here.ID, model.StateCancelled, 20*time.Second)
			if want := "takt sleep --requeue stopped the jobs on win-pc; " + notRerun; ended.Reason != want {
				t.Errorf("it says %q, want %q", ended.Reason, want)
			}
			<-asked
			time.Sleep(300 * time.Millisecond)
			if n := p.slept.Load(); n != 0 {
				t.Error("it was put to sleep before it had stopped the job")
			}
			close(stop)
			<-over
			if refusal == nil {
				if want := (SleepResult{Asleep: "win-pc", Requeued: 1, Ended: []string{here.ID}, JobsOff: true}); err != nil || !reflect.DeepEqual(res, want) {
					t.Fatalf("%+v %v, want %+v", res, err, want)
				}
			} else if err == nil || !strings.Contains(err.Error(), ". 1 --here job was ended, and doesn't run again by itself ("+here.ID+"). win-pc stays awake") {
				t.Fatalf("got %+v %v", res, err)
			}
			if n := len(p.f.starts()); n != 2 {
				t.Fatalf("started %v", p.f.starts())
			}
		})
	}
}

// One whose --here job doesn't end stays awake, though the job is over for
// Takt: asleep, it would go on with it once it wakes.
func TestSleepRequeueWaitsForAHereJobsRun(t *testing.T) {
	p := newSleepyPC(t, nil)
	here, err := p.c.Submit(hereDeploy())
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, p.f, 2)
	jobIn(t, p.c, here.ID, model.StateRunning, 20*time.Second)
	if err := p.c.Cancel(p.j.ID, "a test"); err != nil {
		t.Fatal(err)
	}
	p.f.setSilent(true)
	if _, err := p.c.SleepRequeue("win-pc"); err == nil || !strings.HasPrefix(err.Error(), "win-pc didn't end "+here.ID+" within 2s. 1 --here job was ended") || p.slept.Load() != 0 {
		t.Fatalf("slept %d times: %v", p.slept.Load(), err)
	}
}

// What Takt can't stop in time stays the machine's, which stays awake: the
// job is named, and starts nowhere a second time.
func TestSleepRequeueLeavesAMachineThatKeepsItsJobAwake(t *testing.T) {
	stays := " stays awake, with Run jobs here off: takt machine set win-pc --jobs on turns it on again"
	t.Run("it never answers", func(t *testing.T) {
		p := newSleepyPC(t, nil)
		laptop := newFakeWorker()
		linkWorkerCalls(t, p.c, "laptop", false, laptop.calls("laptop"))
		if err := p.c.SetFallback("laptop", true, "a test"); err != nil {
			t.Fatal(err)
		}
		p.f.setSilent(true)
		_, err := p.c.SleepRequeue("win-pc")
		if err == nil || err.Error() != "win-pc didn't end "+p.j.ID+" within 2s. win-pc"+stays {
			t.Fatalf("got %v", err)
		}
		if m := p.machine(); m.Asleep() || !m.Paused() || p.slept.Load() != 0 {
			t.Fatalf("asleep %v, jobs off %v", m.Asleep(), m.Paused())
		}
		waitFor(t, "the job to be win-pc's again", 20*time.Second, func() bool {
			j := p.job()
			return j.State == model.StateRunning && j.Machine == "win-pc" && j.Held && j.StopUnheard
		})
		// Held there, the job stays whoever asks again.
		if _, err := p.c.SleepRequeue("win-pc"); err == nil || !strings.Contains(err.Error(), p.j.ID) {
			t.Fatalf("asked again: %v", err)
		}
		p.drop()
		waitFor(t, "win-pc to show offline", 20*time.Second, func() bool { return !p.machine().Online && p.job().Stopping == nil })
		_, err = p.c.SleepRequeue("win-pc")
		if err == nil || err.Error() != "win-pc isn't connected, so Takt can't put it to sleep, and a job may still run there, so Takt doesn't start it twice (takt cancel gives it up: "+p.j.ID+")" {
			t.Fatalf("out of reach: %v", err)
		}
		if a, b := p.f.starts(), laptop.starts(); len(a) != 1 || len(b) != 0 {
			t.Fatalf("win-pc started %v, the laptop %v; want one start", a, b)
		}
	})
	t.Run("it can't sleep after all", func(t *testing.T) {
		p := newSleepyPC(t, errors.New("no"))
		_, err := p.c.SleepRequeue("win-pc")
		if err == nil || !strings.HasPrefix(err.Error(), "win-pc didn't go to sleep: ") || !strings.HasSuffix(err.Error(), ". win-pc"+stays) {
			t.Fatalf("got %v", err)
		}
		if m := p.machine(); m.Asleep() || !m.Paused() || p.job().State != model.StateQueued {
			t.Fatalf("got %+v", m)
		}
	})
}

// While Takt waits for the jobs to end, someone else may change the machine:
// the answer goes by how it is then, and one that sleeps by then is what was
// asked for.
func TestSleepRequeueSaysHowTheMachineIsThen(t *testing.T) {
	const off = "Run jobs here off: takt machine set win-pc --jobs on turns it on again"
	for name, tc := range map[string]struct {
		meanwhile func(p sleepyPC) error
		want      string // the error, or "" for a machine that sleeps
	}{
		"jobs on again": {func(p sleepyPC) error { _, err := p.c.StopUsing("win-pc", false); return err },
			"Run jobs here was turned on again as Takt stopped the jobs on win-pc. win-pc stays awake, with Run jobs here on"},
		"data comes": {func(p sleepyPC) error { p.c.data.expect("win-pc", time.Now()); return nil },
			"win-pc just got data for a job, or is about to; when no more comes, it can sleep in 2 minutes. win-pc stays awake, with " + off},
		"its link drops": {func(p sleepyPC) error { p.c.hub.Drop("win-pc"); p.drop(); return nil },
			"win-pc didn't end ID within 2s. Takt can't tell whether win-pc is awake; it has " + off},
		"it left the fleet": {func(p sleepyPC) error { return p.c.store.DeleteMachine("win-pc") },
			`no machine named "win-pc". win-pc is no longer in the fleet`},
		"it sleeps already": {func(p sleepyPC) error { return p.c.setAsleepSince("win-pc", time.Now()) }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			p := newSleepyPC(t, nil)
			stopping, goOn := make(chan struct{}, 1), make(chan struct{})
			p.f.onStop = func(context.Context) error { stopping <- struct{}{}; <-goOn; return nil }
			type answer struct {
				res SleepResult
				err error
			}
			said := make(chan answer, 1)
			go func() { res, err := p.c.SleepRequeue("win-pc"); said <- answer{res, err} }()
			<-stopping
			if err := tc.meanwhile(p); err != nil {
				t.Fatal(err)
			}
			close(goOn)
			got := <-said
			if tc.want == "" {
				if got.err != nil || !reflect.DeepEqual(got.res, SleepResult{Asleep: "win-pc", Requeued: 1, JobsOff: true}) {
					t.Fatalf("%+v %v", got.res, got.err)
				}
			} else if want := strings.Replace(tc.want, "ID", p.j.ID, 1); got.err == nil || got.err.Error() != want {
				t.Fatalf("said %v\nwant %s", got.err, want)
			}
			if n := p.slept.Load(); n != 0 {
				t.Fatalf("told to sleep %d times", n)
			}
		})
	}
}

// Asleep with its jobs off, a machine counts as away, and the fallback machine
// takes its job: status says so before, and the answer names that machine.
func TestSleepRequeueNamesTheStandIn(t *testing.T) {
	p := newSleepyPC(t, nil)
	laptop := newFakeWorker()
	linkWorkerCalls(t, p.c, "laptop", false, laptop.calls("laptop"))
	standIns := func(name string) string {
		t.Helper()
		st, err := p.c.Status()
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range st.Machines {
			if m.Name == name {
				return strings.Join(m.StandIns, " ")
			}
		}
		t.Fatalf("no %s in status", name)
		return ""
	}
	if got := standIns("win-pc"); got != "" {
		t.Fatalf("%s stands in without the role", got)
	}
	if err := p.c.SetFallback("laptop", true, "a test"); err != nil {
		t.Fatal(err)
	}
	if pc, own := standIns("win-pc"), standIns("laptop"); pc != "laptop" || own != "" {
		t.Fatalf("%q stands in for win-pc, %q for the laptop", pc, own)
	}
	res, err := p.c.SleepRequeue("win-pc")
	if err != nil || strings.Join(res.StandIns, " ") != "laptop" || !res.JobsOff || res.Requeued != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	startedTimes(t, laptop, 1)
	if s := laptop.starts(); s[0] != p.j.ID+"#1" {
		t.Fatalf("the laptop started %v", s)
	}
}

// Who stands in for a sleeping machine: a fallback machine that takes jobs,
// and none while Takt wakes the machine for them.
func TestWhoStandsInForASleepingMachine(t *testing.T) {
	c, _, _ := powerCoord(t)
	winPC, laptop := fallbackMachines(t, c)
	for name, tc := range map[string]struct {
		change func(pc, laptop *model.Machine)
		want   string
	}{
		"Takt wakes it for work":    {func(_, _ *model.Machine) {}, ""},
		"jobs off":                  {func(pc, _ *model.Machine) { pc.PausedSince = time.Now() }, "laptop"},
		"draining":                  {func(pc, _ *model.Machine) { pc.DrainingSince = time.Now() }, "laptop"},
		"the laptop has jobs off":   {func(pc, l *model.Machine) { pc.PausedSince, l.PausedSince = time.Now(), time.Now() }, ""},
		"the laptop is draining":    {func(pc, l *model.Machine) { pc.PausedSince, l.DrainingSince = time.Now(), time.Now() }, ""},
		"the laptop isn't there":    {func(pc, l *model.Machine) { pc.PausedSince, l.Online = time.Now(), false }, ""},
		"the laptop is regular now": {func(pc, l *model.Machine) { pc.PausedSince, l.Fallback = time.Now(), false }, ""},
	} {
		pc, l := winPC, laptop
		tc.change(&pc, &l)
		for _, m := range []model.Machine{pc, l} {
			if err := c.store.UpsertMachine(m); err != nil {
				t.Fatal(err)
			}
			if err := c.store.SetAdmission(m); err != nil {
				t.Fatal(err)
			}
			if err := c.store.SetFallback(m.Name, m.Fallback); err != nil {
				t.Fatal(err)
			}
		}
		if got := strings.Join(c.sleptNow("win-pc", PauseResult{}).StandIns, " "); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// A machine that leaves the fleet once its jobs finish keeps them: asleep, it
// would stay in the fleet, credentials and all. A drain without that goes on.
func TestSleepRequeueKeepsADrain(t *testing.T) {
	p := newSleepyPC(t, nil)
	drain := func(on, remove bool) {
		t.Helper()
		if _, err := p.c.DrainMachine("win-pc", on, remove); err != nil {
			t.Fatal(err)
		}
	}
	drain(true, true)
	want := "win-pc is draining and leaves the fleet once its jobs finish, so Takt doesn't stop them: takt machine drain win-pc --cancel ends that, and then it can sleep"
	if _, err := p.c.SleepRequeue("win-pc"); err == nil || err.Error() != want {
		t.Fatalf("draining to leave: %v", err)
	}
	if m, j := p.machine(), p.job(); !m.RemoveWhenDrained || !m.Draining() || m.Paused() || m.Asleep() || j.State != model.StateRunning || len(p.f.stops()) != 0 {
		t.Fatalf("%+v\n%+v", m, j)
	}
	drain(false, false)
	drain(true, false)
	since := p.machine().DrainingSince
	if res, err := p.c.SleepRequeue("win-pc"); err != nil || res.Requeued != 1 {
		t.Fatalf("draining: %+v %v", res, err)
	}
	if m := p.machine(); !m.DrainingSince.Equal(since) || !m.Paused() || !m.Asleep() {
		t.Fatalf("it lost its drain: %+v", m)
	}
	// Turning its jobs off or on ends a drain, as before.
	for _, on := range []bool{false, true} {
		if _, err := p.c.StopUsing("win-pc", on); err != nil || p.machine().Draining() {
			t.Fatalf("jobs off %v: %v, draining %v", on, err, p.machine().Draining())
		}
		drain(true, false)
	}
}

// Two panels, or two clicks, put a machine to sleep once, and hear the same.
func TestSleepRequeueAskedTwice(t *testing.T) {
	p := newSleepyPC(t, nil)
	stopping, goOn := make(chan struct{}, 2), make(chan struct{})
	p.f.onStop = func(context.Context) error { stopping <- struct{}{}; <-goOn; return nil }
	said := make(chan string, 2)
	ask := func() {
		res, err := p.c.SleepRequeue("win-pc")
		said <- fmt.Sprintf("%+v %v", res, err)
	}
	go ask()
	<-stopping
	go ask()
	time.Sleep(300 * time.Millisecond) // for the second to be under way
	close(goOn)
	want := fmt.Sprintf("%+v %v", SleepResult{Asleep: "win-pc", Requeued: 1, JobsOff: true}, nil)
	for range 2 {
		if got := <-said; got != want {
			t.Errorf("said %s, want %s", got, want)
		}
	}
	if n := p.slept.Load(); n != 1 || p.job().Requeues != 1 {
		t.Fatalf("told to sleep %d times, the job requeued %d times", n, p.job().Requeues)
	}
	// Asked once that is over, it is asleep already.
	if _, err := p.c.SleepRequeue("win-pc"); err == nil || !strings.HasPrefix(err.Error(), "win-pc is already asleep") {
		t.Fatalf("asked again: %v", err)
	}
}

// A link that drops just before Takt stops the jobs leaves them there: Takt
// says so at once, and that it can't see the machine.
func TestSleepRequeueLosesTheLinkFirst(t *testing.T) {
	p := newSleepyPC(t, nil)
	p.c.mu.Lock() // which turning its jobs off needs
	said := make(chan error, 1)
	go func() { _, err := p.c.SleepRequeue("win-pc"); said <- err }()
	time.Sleep(300 * time.Millisecond) // for it to find the machine connected
	p.drop()
	for i := 0; p.c.hub.Connected("win-pc") && i < 1000; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	p.c.mu.Unlock()
	begun, want := time.Now(), "win-pc is out of reach, and a job may still run there, so Takt doesn't start it twice (takt cancel gives it up: "+p.j.ID+"). Takt can't tell whether win-pc is awake; it has Run jobs here off: takt machine set win-pc --jobs on turns it on again"
	if err := <-said; err == nil || err.Error() != want {
		t.Fatalf("said %v\nwant %s", err, want)
	}
	if took := time.Since(begun); took >= SleepStopWait {
		t.Errorf("it waited %s for a job it can't stop", took)
	}
	if j := p.job(); j.Requeues != 0 || p.slept.Load() != 0 {
		t.Fatalf("%+v", j)
	}
}

// A machine that can't sleep in the first place keeps its jobs.
func TestSleepRequeueLooksFirst(t *testing.T) {
	c, _, _ := powerCoord(t)
	_ = c.store.UpsertMachine(model.Machine{Name: "win-pc", Online: true, Power: ready()})
	_ = c.store.UpsertMachine(model.Machine{Name: "coordinator", Coordinator: true, Online: true})
	queueUp(t, c, model.Job{ID: jobA, Here: true}, model.Job{ID: jobR, State: model.StateRunning, Machine: "win-pc", CommandEndedAt: time.Now()})
	for name, want := range map[string]string{
		"win-pc":      "win-pc isn't connected, so Takt can't put it to sleep",
		"coordinator": "the coordinator's own machine never sleeps: every other machine needs it",
		"nobody":      `no machine named "nobody"`,
	} {
		if _, err := c.SleepRequeue(name); err == nil || err.Error() != want {
			t.Errorf("%s: %v", name, err)
		}
		if m, _, _ := c.store.GetMachine(name); m.Paused() {
			t.Errorf("%s has its jobs off", name)
		}
	}
}

// A machine that data goes to, or went to a moment ago, can't sleep, and keeps
// its jobs: none is stopped for a sleep that is refused then.
func TestSleepRequeueWaitsForData(t *testing.T) {
	p := newSleepyPC(t, nil)
	leave, err := p.c.data.enter(context.Background(), "win-pc", true)
	if err != nil {
		t.Fatal(err)
	}
	refused := func(when, want string) {
		t.Helper()
		if _, err := p.c.SleepRequeue("win-pc"); err == nil || !strings.HasPrefix(err.Error(), want) || strings.Contains(err.Error(), "stays awake") {
			t.Errorf("%s: %v", when, err)
		}
		if err := p.c.Sleep("win-pc"); err == nil || !strings.HasPrefix(err.Error(), "win-pc is running 1 job(s)") {
			t.Errorf("%s, a plain sleep: %v", when, err)
		}
		if m, j := p.machine(), p.job(); m.Paused() || m.Asleep() || j.State != model.StateRunning || j.Requeues != 0 || len(p.f.stops()) != 0 {
			t.Fatalf("%s: jobs off %v, asleep %v, the job %s, stopped %v", when, m.Paused(), m.Asleep(), j.State, p.f.stops())
		}
	}
	refused("on its way", "win-pc is receiving data for a job; it can sleep once that is there")
	leave()
	refused("a moment ago", "win-pc just got data for a job, or is about to; when no more comes, it can sleep in ")
	p.c.data.expect("win-pc", time.Now().Add(-100*time.Second))
	if why := p.c.data.keepsAwake("win-pc", time.Now()); !strings.HasSuffix(why, " in 20s") {
		t.Errorf("100s later: %q", why)
	}
	p.c.data.expect("win-pc", time.Now().Add(-dataAwakeFor))
	if res, err := p.c.SleepRequeue("win-pc"); err != nil || res.Requeued != 1 {
		t.Fatalf("2 minutes later: %+v %v", res, err)
	}
}

// powerRoute posts to a machine's sleep or wake route and decodes the answer.
func powerRoute(c *Coordinator, path, body string) (int, map[string]any, string) {
	w := httptest.NewRecorder()
	c.routes().ServeHTTP(w, httptest.NewRequest("POST", "/machines/win-pc/"+path, strings.NewReader(body)))
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, strings.TrimSpace(w.Body.String())
}

func TestSleepRoute(t *testing.T) {
	p := newSleepyPC(t, nil)
	for _, body := range []string{"", "{}", `{"requeue":false}`} {
		if code, _, text := powerRoute(p.c, "sleep", body); code != 500 || !strings.Contains(text, "is running 1 job(s)") {
			t.Fatalf("%q: %d %s", body, code, text)
		}
	}
	if code, _, _ := powerRoute(p.c, "sleep", "{"); code != 400 {
		t.Fatalf("half a body: %d", code)
	}
	if code, _, text := powerRoute(p.c, "sleep", `{"requeue":true}`); code != 200 || text != `{"asleep":"win-pc","requeued":1,"jobs_off":true}` {
		t.Fatalf("%d %s", code, text)
	}
}

// Without waiting, a wake answers at once and goes on when whoever asked is
// gone. What fails later is an event, what fails at once the answer.
func TestWakeNoWait(t *testing.T) {
	c, _, _ := powerCoord(t)
	_ = c.store.UpsertMachine(model.Machine{Name: "win-pc", AsleepSince: time.Now()})
	end, wakes := make(chan error), atomic.Int32{}
	c.wakeFn = func(ctx context.Context, _ string) (time.Duration, error) {
		wakes.Add(1)
		select {
		case err := <-end:
			return 0, err
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	texts := func() (out []string) {
		events, _ := c.store.ListEvents(9)
		for _, e := range events {
			out = append(out, e.Machine+": "+e.Text)
		}
		return out
	}
	srv := httptest.NewServer(c.routes())
	defer srv.Close()
	client := &Client{base: srv.URL, http: srv.Client()}
	ctx, cancel := context.WithCancel(context.Background())
	begun := time.Now()
	for range 2 { // asked twice, woken once
		if awake, err := client.WakeNoWait(ctx, "win-pc"); err != nil || awake {
			t.Fatalf("awake %v: %v", awake, err)
		}
	}
	if took := time.Since(begun); took > 10*time.Second || wakes.Load() != 1 {
		t.Fatalf("answered after %s, woken %d times", took, wakes.Load())
	}
	cancel()
	srv.CloseClientConnections()
	select {
	case end <- errors.New("win-pc didn't come back within 3m0s after the wake packet"):
	case <-time.After(5 * time.Second):
		t.Fatal("the wake ended with whoever asked")
	}
	waitFor(t, "the event", 10*time.Second, func() bool { return len(texts()) > 0 })
	if got := texts(); len(got) != 1 || got[0] != "win-pc: win-pc didn't come back within 3m0s after the wake packet" {
		t.Fatalf("events: %q", got)
	}

	for name, tc := range map[string]struct {
		err  error
		code int
		want string
	}{
		"awake already": {nil, 200, `{"awake":"win-pc","took_sec":0}`},
		"refused":       {errors.New("win-pc's lid is closed"), 500, "win-pc's lid is closed"},
	} {
		c.wakeFn = func(context.Context, string) (time.Duration, error) { return 0, tc.err }
		waitFor(t, "the last wake to be over", 5*time.Second, func() bool { _, busy := c.wakesAsked.Load("win-pc"); return !busy })
		if code, _, text := powerRoute(c, "wake?wait=0", ""); code != tc.code || text != tc.want {
			t.Errorf("%s: %d %s", name, code, text)
		}
	}
	if got := texts(); len(got) != 1 {
		t.Fatalf("events: %q", got)
	}
}
