package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"takt.now/takt/internal/link"
	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// Sleep refuses a machine that runs jobs, and Wake waits until the machine is
// back, for minutes. Someone at a panel wants to say "sleep now, the jobs can
// start over", and to go on while a machine wakes.

// SleepStopWait is how long a machine told to sleep under its jobs may take
// to end them.
var SleepStopWait = 30 * time.Second

// SleepResult is what putting a machine to sleep answers.
type SleepResult struct {
	Asleep string `json:"asleep"`
	// Requeued is how many of its jobs went back to the queue, and JobsOff
	// whether Run jobs here is off there now, so that they don't wake it.
	Requeued int  `json:"requeued,omitempty"`
	JobsOff  bool `json:"jobs_off,omitempty"`
	// Ended are its --here jobs, which were ended and don't run again.
	Ended []string `json:"ended,omitempty"`
	// StandIns are the fallback machines that may take its jobs now: asleep
	// with its jobs off or draining it counts as away, since Takt doesn't
	// wake it for work (model.StandInWords). None stands in for a machine
	// that Takt wakes for them.
	StandIns []string `json:"stand_ins,omitempty"`
}

// sleepCall is a SleepRequeue on its way, for whoever asks for the same one.
type sleepCall struct {
	over chan struct{}
	res  SleepResult
	err  error
}

// SleepRequeue puts a machine to sleep though it runs jobs: it turns Run jobs
// here off, which sends them back to the queue (and ends --here jobs, which
// must not run twice), and waits for the machine to say that they ended. Jobs stay off, or the queue would wake it at once. A
// machine that can't sleep keeps its jobs; one whose jobs didn't end stays
// awake, and the error names them. A drain goes on, and one that ends in the
// machine's removal (drain --remove) is refused. Asked for twice at once, as
// by two panels, it is done once, and both hear how it went.
func (c *Coordinator) SleepRequeue(name string) (SleepResult, error) {
	call := &sleepCall{over: make(chan struct{})}
	if first, busy := c.sleepsAsked.LoadOrStore(name, call); busy {
		call = first.(*sleepCall)
		<-call.over
		return call.res, call.err
	}
	defer close(call.over)
	defer c.sleepsAsked.Delete(name)
	call.res, call.err = c.sleepRequeue(name)
	return call.res, call.err
}

func (c *Coordinator) sleepRequeue(name string) (SleepResult, error) {
	m, err := c.maySleep(name)
	if err != nil {
		return SleepResult{}, c.withHeld(m, err)
	}
	if why := c.data.keepsAwake(name, time.Now()); why != "" {
		return SleepResult{}, fmt.Errorf("%s %s", name, why)
	}
	res, err := c.stopUsing(name, true, true)
	if err != nil {
		return SleepResult{}, err
	}
	if len(res.Held) > 0 { // its link went just now
		return c.notSlept(name, fmt.Sprintf("%s is out of reach%s", name, staysWords(res.Held)), res)
	}
	runs := c.stopEnded(m, res.Ended)
	for deadline := time.Now().Add(SleepStopWait); ; {
		if m, ok, err := c.store.GetMachine(name); err == nil && ok && !m.Paused() {
			return c.notSlept(name, "Run jobs here was turned on again as Takt stopped the jobs on "+name, res)
		}
		left := append(jobIDs(c.jobsOn(name)), runs()...)
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			return c.notSlept(name, fmt.Sprintf("%s didn't end %s within %s", name, strings.Join(left, ", "), model.IdleWords(SleepStopWait)), res)
		}
		select {
		case <-c.stopCh:
			return SleepResult{}, errors.New("the coordinator is stopping")
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err := c.sleepMachine(name, false); err != nil {
		return c.notSlept(name, err.Error(), res)
	}
	return c.sleptNow(name, res), nil
}

// stopEnded has m stop the --here jobs ids, which are over for Takt already,
// and returns what says which of them m hasn't answered for yet. Asleep before
// that, it would go on with them once it wakes. The stop that ending them sent
// tells nobody when it was answered, and a second one does no harm.
func (c *Coordinator) stopEnded(m model.Machine, ids []string) (left func() []string) {
	var answered sync.Map
	for _, id := range ids {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), RequeueStopWait)
			defer cancel()
			if _, err := c.remoteFor(m).StopJob(ctx, id); ctx.Err() == nil && !link.LinkFailed(err) {
				answered.Store(id, true)
			}
		}()
	}
	return func() (left []string) {
		for _, id := range ids {
			if _, ok := answered.Load(id); !ok {
				left = append(left, id)
			}
		}
		return left
	}
}

// sleptNow is the answer for a machine that went to sleep; stopped is
// what became of its jobs.
func (c *Coordinator) sleptNow(name string, stopped PauseResult) SleepResult {
	m, _, _ := c.store.GetMachine(name)
	res := SleepResult{Asleep: name, Requeued: stopped.Requeued, Ended: stopped.Ended, JobsOff: m.Paused()}
	if machines, err := c.fleet(); err == nil && !sched.WakesForWork(m) {
		res.StandIns = standIns(machines, m)
	}
	return res
}

// notSlept is the answer when a machine didn't go to sleep because of why;
// stopped is what became of its jobs. Others may have changed it
// meanwhile, so it says how the machine is by now: asleep all the same, it is
// what was asked for.
func (c *Coordinator) notSlept(name, why string, stopped PauseResult) (SleepResult, error) {
	if ended := EndedWords(stopped.Ended); ended != "" {
		why += ". " + ended
	}
	m, ok, err := c.store.GetMachine(name)
	switch {
	case err != nil:
		return SleepResult{}, fmt.Errorf("%s (and reading %s: %w)", why, name, err)
	case !ok:
		return SleepResult{}, fmt.Errorf("%s. %s is no longer in the fleet", why, name)
	case m.Asleep():
		return c.sleptNow(name, stopped), nil
	}
	is := name + " stays awake, with"
	if !c.hub.Connected(name) {
		is = "Takt can't tell whether " + name + " is awake; it has"
	}
	if !m.Paused() {
		return SleepResult{}, fmt.Errorf("%s. %s Run jobs here on", why, is)
	}
	return SleepResult{}, fmt.Errorf("%s. %s Run jobs here off: takt machine set %s --jobs on turns it on again", why, is, name)
}

// withHeld is err, why m can't sleep, with the jobs that stay on it while it
// is out of reach.
func (c *Coordinator) withHeld(m model.Machine, err error) error {
	if m.Name == "" || c.hub.Connected(m.Name) {
		return err
	}
	var held []string
	for _, j := range c.jobsOn(m.Name) {
		if j.Stopping != nil || c.staysPut(j, m, time.Now()) {
			held = append(held, j.ID)
		}
	}
	if len(held) == 0 {
		return err
	}
	return fmt.Errorf("%w%s", err, staysWords(held))
}

func staysWords(ids []string) string {
	if len(ids) == 1 {
		return ", and a job may still run there, so Takt doesn't start it twice (takt cancel gives it up: " + ids[0] + ")"
	}
	return fmt.Sprintf(", and %d jobs may still run there, so Takt doesn't start them twice (takt cancel gives one up: %s)", len(ids), strings.Join(ids, ", "))
}

func (c *Coordinator) serveSleep(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if forbidden(w, c.refuseOtherMachine(clientMachine(r), name, "sleep")) {
		return
	}
	var in struct {
		Requeue bool `json:"requeue"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if in.Requeue {
		res, err := c.SleepRequeue(name)
		writeJSON(w, res, err)
		return
	}
	err := c.Sleep(name)
	writeJSON(w, c.sleptNow(name, PauseResult{}), err)
}

// SleepNow puts a machine to sleep, with requeue as Coordinator.SleepRequeue
// does, and says what that means for its jobs. An older coordinator refuses a
// machine that runs jobs, and leaves the jobs of an idle one on, which the
// answer shows.
func (c *Client) SleepNow(ctx context.Context, name string, requeue bool) (SleepResult, error) {
	var body any
	if requeue {
		body = map[string]bool{"requeue": true}
	}
	var out SleepResult
	err := c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/sleep", body, &out)
	return out, err
}

// refusedWithin is how long someone who doesn't wait for a machine to wake is
// kept for a refusal, which needs no machine.
const refusedWithin = 500 * time.Millisecond

// WakeNoWait wakes a machine and goes on sending wake packets and waiting for
// it after it returned, whoever asked. It says whether the machine is awake
// already. A wake that fails later is an event.
func (c *Coordinator) WakeNoWait(name string) (awake bool, err error) {
	if _, busy := c.wakesAsked.LoadOrStore(name, true); busy {
		return false, nil // asked twice, it is woken once
	}
	wake := c.Wake
	if c.wakeFn != nil {
		wake = c.wakeFn
	}
	done, gone := make(chan error), make(chan struct{})
	defer close(gone)
	go func() {
		defer c.wakesAsked.Delete(name)
		_, err := wake(context.Background(), name)
		select {
		case done <- err:
			return
		case <-gone:
		}
		// A power command says so itself.
		if m, _, _ := c.store.GetMachine(name); err != nil && !m.CommandPower && !c.isStopping() {
			_, _ = c.addEvent(name, WorkerEvent{Kind: "sleep", Text: err.Error()})
		}
	}()
	select {
	case err := <-done:
		return err == nil, err
	case <-time.After(refusedWithin):
		return false, nil
	}
}

func (c *Coordinator) serveWake(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if forbidden(w, c.refuseOtherMachine(clientMachine(r), name, "wake")) {
		return
	}
	var took time.Duration
	var err error
	if r.URL.Query().Get("wait") == "0" {
		var awake bool
		if awake, err = c.WakeNoWait(name); err == nil && !awake {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]string{"waking": name})
			return
		}
	} else {
		took, err = c.Wake(r.Context(), name)
	}
	writeJSON(w, map[string]any{"awake": name, "took_sec": took.Seconds()}, err)
}

// WakeNoWait is Coordinator.WakeNoWait over the client API. An older
// coordinator answers once the machine is awake.
func (c *Client) WakeNoWait(ctx context.Context, name string) (awake bool, err error) {
	var out struct {
		Awake string `json:"awake"`
	}
	err = c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/wake?wait=0", nil, &out)
	return out.Awake != "", err
}
