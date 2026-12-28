package coord

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// notBegun is what a machine says of a job that its Linux VM never began.
var notBegun = worker.ExecResult{ExitCode: 1, InfraError: "Linux VM (WSL 2): exit status 0xffffffff: Catastrophic failure\nError code: Wsl/Service/E_UNEXPECTED", VMGone: true, NoRun: true}

// A job that the only machine's Linux VM never began goes back to the queue
// and runs there after a pause, with no failure or retry counted. While it
// waits, its status says why.
func TestAJobItsLinuxVMNeverBeganRunsAgain(t *testing.T) {
	setFor(t, &VMStartPause, 700*time.Millisecond)
	f := newFakeWorker()
	c, _ := fakeFleet(t, t.TempDir(), "win-pc", f)
	j, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, f, 1)
	f.end(j.ID+"#1", worker.ExecResult{})
	f.end(j.ID+"#0", notBegun)
	jobIn(t, c, j.ID, model.StateQueued, 20*time.Second)
	waited := time.Now()
	c.triggerTick()
	waitFor(t, "the status to say why it waits", 5*time.Second, func() bool {
		st, err := c.Status()
		return err == nil && len(st.Queued) == 1 && strings.HasPrefix(st.Queued[0].WaitReason, "back in the queue: win-pc's Linux VM failed to take the job, which never began; Takt starts it again in 700ms (Linux VM (WSL 2): ")
	})
	if n := len(f.starts()); n != 1 {
		t.Fatalf("started %d times before its pause was over", n)
	}
	if b, err := os.ReadFile(attachOffsetPath(j.LogPath)); err == nil {
		t.Errorf("the next attempt's output would be read from %s", b)
	}
	done := jobIn(t, c, j.ID, model.StateDone, 20*time.Second)
	if done.VMStartRequeues != 1 || done.Retries != 0 || done.RunnerLost != 0 || len(done.TriedMachines) != 0 {
		t.Errorf("got %+v", done)
	}
	if s := f.starts(); len(s) != 2 || time.Since(waited) < 500*time.Millisecond {
		t.Errorf("started %v, the second time after %s", s, time.Since(waited))
	}
	if log, _ := os.ReadFile(j.LogPath); strings.Count(string(log), "takt: back in the queue: ") != 1 {
		t.Errorf("its log says\n%s", log)
	}
}

// Another machine with room for the job gets it at once, whether the first one's
// Linux VM failed for a moment or for good: the job isn't started there time and
// again until it is lost. Once both failed it they take turns after the pauses,
// up to the same number of times in all, so one whose VM is broken doesn't lose
// a job that the other can run.
func TestAJobItsLinuxVMNeverBeganRunsElsewhereAtOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		fails         []int // attempts, of six
		pause         time.Duration
		first, second int // starts there
		state         model.JobState
	}{
		"the other takes it":        {[]int{0}, time.Hour, 1, 1, model.StateDone},
		"the other is broken":       {[]int{0, 1}, time.Millisecond, 2, 1, model.StateDone},
		"both fail, time and again": {[]int{0, 1, 2, 3, 4, 5}, time.Millisecond, 3, 3, model.StateLost},
	} {
		t.Run(name, func(t *testing.T) {
			setFor(t, &VMStartPause, tc.pause)
			on := map[string]*fakeWorker{"win-pc": newFakeWorker(), "laptop": newFakeWorker()}
			c, _ := fakeFleet(t, t.TempDir(), "win-pc", on["win-pc"])
			linkWorkerCalls(t, c, "laptop", false, on["laptop"].calls("laptop"))
			j, err := c.Submit(shippedJob())
			if err != nil {
				t.Fatal(err)
			}
			first := jobIn(t, c, j.ID, model.StateRunning, 20*time.Second).Machine
			other := map[string]string{"win-pc": "laptop", "laptop": "win-pc"}[first]
			for n := range VMStartRequeues + 3 {
				res := worker.ExecResult{}
				if slices.Contains(tc.fails, n) {
					res = notBegun
				}
				on[other].end(fmt.Sprintf("%s#%d", j.ID, n), res)
				on[first].end(fmt.Sprintf("%s#%d", j.ID, n), res)
			}
			got := jobIn(t, c, j.ID, tc.state, 20*time.Second)
			if len(on[first].starts()) != tc.first || len(on[other].starts()) != tc.second || got.Retries != 0 {
				t.Errorf("%s started it %d times, %s %d times: %+v", first, len(on[first].starts()), other, len(on[other].starts()), got)
			}
			last := []string{first, other}[(min(len(tc.fails), VMStartRequeues)-1)%2]
			if len(got.TriedMachines) != 1 || got.TriedMachines[0] != last || time.Since(got.TriedAt) > time.Minute {
				t.Errorf("avoids %v since %s, want %s", got.TriedMachines, got.TriedAt, last)
			}
			log, _ := os.ReadFile(j.LogPath)
			if !strings.Contains(string(log), "takt: back in the queue: "+first+"'s Linux VM failed to take the job, which never began; another machine can run it (") {
				t.Errorf("its log says\n%s", log)
			}
			if turn := strings.Contains(string(log), other+"'s Linux VM failed to take the job, which never began; another machine gets it again in "); turn != (len(tc.fails) > 1) {
				t.Errorf("the turn is told %v:\n%s", turn, log)
			}
		})
	}
}

// A machine whose Linux VM failed for a moment keeps the job while no other has
// room: avoided, it would idle for ten minutes with the job in the queue. When
// it fails the job again, the job waits for the other one, and its status says
// why the first doesn't get it.
func TestAMomentsFailureDoesntKeepAJobOffItsMachine(t *testing.T) {
	setFor(t, &VMStartPause, time.Millisecond)
	for name, again := range map[string]bool{"it takes the job then": false, "it fails twice in a row": true} {
		t.Run(name, func(t *testing.T) {
			pc, laptop := newFakeWorker(), newFakeWorker()
			c, _ := fakeFleet(t, t.TempDir(), "win-pc", pc)
			linkWorkerCalls(t, c, "laptop", false, laptop.calls("laptop"))
			full, err := c.Submit(model.Job{Command: "sleep 60", Detached: true, PinMachine: "laptop", Needs: model.Needs{Cores: 1, MemMB: 14000}})
			if err != nil {
				t.Fatal(err)
			}
			jobIn(t, c, full.ID, model.StateRunning, 20*time.Second)
			asked := shippedJob()
			asked.Needs.MemMB = 4096
			asked.VMStartFailed = "win-pc" // whoever submits a job has no say in it
			j, err := c.Submit(asked)
			if err != nil {
				t.Fatal(err)
			}
			second := worker.ExecResult{}
			if again {
				second = notBegun
			}
			pc.end(j.ID+"#1", second)
			pc.end(j.ID+"#0", notBegun)
			laptop.end(j.ID+"#2", worker.ExecResult{})
			if again {
				waitFor(t, "the status to say why it waits", 20*time.Second, func() bool {
					st, err := c.Status()
					return err == nil && len(st.Queued) == 1 && strings.Contains(st.Queued[0].WaitReason, "win-pc: already tried, its Linux VM failed to take the job")
				})
				laptop.end(full.ID+"#0", worker.ExecResult{})
			}
			got := jobIn(t, c, j.ID, model.StateDone, 20*time.Second)
			want := []int{2, 1} // starts on win-pc and laptop, with the job that filled it
			if again {
				want[1]++
			}
			if n := []int{len(pc.starts()), len(laptop.starts())}; !slices.Equal(n, want) || got.VMStartRequeues != want[1] || len(got.TriedMachines) != want[1]-1 {
				t.Errorf("started %v times, want %v: %+v", n, want, got)
			}
		})
	}
}

// A Linux VM that never takes the job doesn't have it start for ever.
func TestAJobItsLinuxVMNeverBeginsEndsAtLast(t *testing.T) {
	setFor(t, &VMStartPause, time.Millisecond)
	f := newFakeWorker()
	c, _ := fakeFleet(t, t.TempDir(), "win-pc", f)
	asked := shippedJob()
	asked.VMStartRequeues = -10 // whoever submits a job has no say in it
	j, err := c.Submit(asked)
	if err != nil {
		t.Fatal(err)
	}
	for n := range VMStartRequeues + 3 {
		f.end(fmt.Sprintf("%s#%d", j.ID, n), notBegun)
	}
	lost := jobIn(t, c, j.ID, model.StateLost, 20*time.Second)
	if n := len(f.starts()); n != 6 || !strings.HasPrefix(lost.Reason, "its Linux VM failed 6 times to take the job; it never began (last, on win-pc: Linux VM (WSL 2): ") {
		t.Errorf("started %d times: %s", n, lost.Reason)
	}
}

// The pause holds a job that waits, and brings none back that is over.
func TestACancelledJobDoesNotComeBackAfterItsPause(t *testing.T) {
	setFor(t, &VMStartPause, 400*time.Millisecond)
	f := newFakeWorker()
	c, _ := fakeFleet(t, t.TempDir(), "win-pc", f)
	j, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, f, 1)
	f.end(j.ID+"#0", notBegun)
	jobIn(t, c, j.ID, model.StateQueued, 20*time.Second)
	if err := c.Cancel(j.ID, "no longer needed"); err != nil {
		t.Fatal(err)
	}
	jobIn(t, c, j.ID, model.StateCancelled, time.Second)
	time.Sleep(800 * time.Millisecond)
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateCancelled || len(f.starts()) != 1 {
		t.Errorf("started %v: %s", f.starts(), got.State)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if why, ok := c.requeueing[j.ID]; ok {
		t.Errorf("still held: %s", why)
	}
}

// A job that may still run in a machine's Linux VM never starts a second time,
// though another machine could take it. A worker from before MayRun says that
// only in its words.
//
// One that the VM says it ended, or whose VM runs no more, can't run twice: the
// other machine takes it, as it does when a runner is lost without a VM.
func TestAJobThatMayStillRunIsNotRunElsewhere(t *testing.T) {
	setFor(t, &ShutdownWait, 300*time.Millisecond)
	const call = "Linux VM (WSL 2): exit status 1"
	for name, tc := range map[string]struct {
		mayRun bool
		said   string
		starts int
	}{
		"no answer":                         {true, call, 1},
		"no answer, by an older worker":     {false, call + "; couldn't confirm that it ended in the Linux VM (no answer)", 1},
		"still there, by an older worker":   {false, call + "; in the Linux VM: still there: container c9", 1},
		"no answer, and its runner is gone": {true, worker.RunnerGone + "; couldn't confirm that it ended in the Linux VM (no answer)", 1},
		"ended there":                       {false, call, 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeWorker() // both machines: whichever takes it
			c, _ := fakeFleet(t, t.TempDir(), "win-pc", f)
			linkWorkerCalls(t, c, "gpubox", false, f.calls("gpubox"))
			j, err := c.Submit(shippedJob())
			if err != nil {
				t.Fatal(err)
			}
			startedTimes(t, f, 1)
			f.end(j.ID+"#1", worker.ExecResult{})
			f.end(j.ID+"#0", worker.ExecResult{ExitCode: 1, InfraError: tc.said, VMGone: true, MayRun: tc.mayRun})
			waitFor(t, "the job to end", 20*time.Second, func() bool {
				got, _, _ := c.store.GetJob(j.ID)
				return got.State.Terminal()
			})
			got, _, _ := c.store.GetJob(j.ID)
			want := model.StateDone
			if tc.starts == 1 {
				want = model.StateLost
			}
			if len(f.starts()) != tc.starts || got.State != want || tc.starts == 1 && !strings.Contains(got.Reason, "it may still run there") {
				t.Errorf("started %v, %s: %s", f.starts(), got.State, got.Reason)
			}
		})
	}
}

// With no other machine such a job runs again only when an older worker's
// machine said that it shuts down, too: a link that goes is no proof.
func TestAnOlderWorkersJobThatMayStillRunIsNotRunAfterItsLinkWent(t *testing.T) {
	setFor(t, &GoodbyeWait, 300*time.Millisecond)
	f := newFakeWorker()
	c, drop := fakeFleet(t, t.TempDir(), "win-pc", f)
	j, err := c.Submit(shippedJob())
	if err != nil {
		t.Fatal(err)
	}
	startedTimes(t, f, 1)
	f.end(j.ID+"#0", worker.ExecResult{ExitCode: 1, InfraError: "Linux VM (WSL 2): exit status 1; couldn't confirm that it ended in the Linux VM (no answer)", VMGone: true})
	waitFor(t, "the VM's end to be noticed", 20*time.Second, func() bool {
		log, _ := os.ReadFile(j.LogPath)
		return strings.Contains(string(log), "to see whether win-pc is shutting down")
	})
	drop()
	jobIn(t, c, j.ID, model.StateLost, 20*time.Second)
	linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
	time.Sleep(300 * time.Millisecond)
	if n := len(f.starts()); n != 1 {
		t.Errorf("started %d times", n)
	}
}

// Nor does it start again when its machine's link goes, for the VM may outlive
// that: a worker restarts to update. A machine that said it shuts down takes
// its VM along, and the job runs again once it is back.
func TestAJobThatMayStillRunComesBackOnlyFromAShutdown(t *testing.T) {
	setFor(t, &GoodbyeWait, 300*time.Millisecond)
	for name, tc := range map[string]struct{ goodbye, unseen bool }{
		"its worker restarts": {}, "it shuts down": {goodbye: true},
		"its worker restarts, unseen": {unseen: true}, "it shuts down, unseen": {goodbye: true, unseen: true},
	} {
		t.Run(name, func(t *testing.T) {
			wait := 20 * time.Second // for the link to go
			if tc.unseen {
				wait = 300 * time.Millisecond // it is back, and stays
			}
			setFor(t, &ShutdownWait, wait)
			f := newFakeWorker()
			c, drop := fakeFleet(t, t.TempDir(), "win-pc", f)
			j, err := c.Submit(shippedJob())
			if err != nil {
				t.Fatal(err)
			}
			startedTimes(t, f, 1)
			f.end(j.ID+"#1", worker.ExecResult{})
			gone := func() {
				f.end(j.ID+"#0", worker.ExecResult{ExitCode: 1, InfraError: "Linux VM (WSL 2): exit status 1", VMGone: true, MayRun: true})
			}
			if !tc.unseen {
				gone()
				waitFor(t, "the VM's end to be noticed", 20*time.Second, func() bool {
					log, _ := os.ReadFile(j.LogPath)
					return strings.Contains(string(log), "to see whether win-pc is shutting down")
				})
			}
			if tc.goodbye {
				c.mu.Lock()
				m, _, _ := c.store.GetMachine("win-pc")
				m.ShutDownAt = time.Now()
				_ = c.store.UpsertMachine(m)
				c.mu.Unlock()
			}
			drop()
			waitFor(t, "the link to go", 20*time.Second, func() bool { return !c.hub.Connected("win-pc") })
			if tc.unseen {
				waitFor(t, "the drop to be noticed", 20*time.Second, func() bool {
					log, _ := os.ReadFile(j.LogPath)
					return strings.Contains(string(log), "the link to win-pc dropped")
				})
				time.Sleep(50 * time.Millisecond)
				gone()
			} else if tc.goodbye {
				jobIn(t, c, j.ID, model.StateQueued, 20*time.Second)
			} else {
				jobIn(t, c, j.ID, model.StateLost, 20*time.Second)
			}
			linkWorkerCalls(t, c, "win-pc", false, f.calls("win-pc"))
			want, starts := model.StateLost, 1
			if tc.goodbye {
				want, starts = model.StateDone, 2
			}
			if jobIn(t, c, j.ID, want, 20*time.Second); len(f.starts()) != starts {
				t.Errorf("started %v, want %d times", f.starts(), starts)
			}
		})
	}
}
