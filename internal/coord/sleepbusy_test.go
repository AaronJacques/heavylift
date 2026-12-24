package coord

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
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
	if err != nil || res != (SleepResult{Asleep: "win-pc", Requeued: 1, JobsOff: true}) {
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
