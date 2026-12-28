package coord

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
)

// shortFleet is a coordinator with gpubox, 32 GB, free MB of it free, which
// takes its jobs and never ends them.
func shortFleet(t *testing.T, free int) (c *Coordinator, f *fakeWorker, setFree func(int)) {
	t.Helper()
	c, err := New(Config{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.probeFn = linuxProbe
	f = newFakeWorker()
	linkWorkerCalls(t, c, "gpubox", false, f.calls("gpubox"))
	setFree = func(mb int) {
		t.Helper()
		m := model.Machine{Name: "gpubox", OS: "linux", Arch: "amd64", Online: true, Cores: 12, MemTotalMB: 32768, MemAvailMB: mb, Features: []string{"linux", "git"}}
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	setFree(free)
	return c, f, setFree
}

// shortFor makes job id one that has been short of memory for d.
func shortFor(t *testing.T, c *Coordinator, id string, d time.Duration) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.memShort[id]; !ok {
		t.Fatalf("%s isn't known to be short of memory", id)
	}
	c.memShort[id] = time.Now().Add(-d)
}

// queuedForAnHour is a job of 16 GB that has been in the queue for an hour.
func queuedForAnHour(t *testing.T, c *Coordinator) model.Job {
	t.Helper()
	j := queueJob(t, c, model.Job{ID: "j", Project: "webapp", Kind: "k", Needs: model.Needs{Cores: 2, MemMB: 16384}})
	j.CreatedAt = time.Now().Add(-time.Hour)
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	return j
}

// waitsWhole says that job id is in the queue, with no clamp in its status.
func waitsWhole(t *testing.T, c *Coordinator, when string) {
	t.Helper()
	st, err := c.Status()
	if err != nil || len(st.Queued) != 1 {
		t.Fatalf("%s: %v, %+v", when, err, st.Queued)
	}
	if q := st.Queued[0]; strings.Contains(q.WaitReason, "is more than any eligible machine can give") || q.ReservedMemMB < q.Needs.MemMB {
		t.Fatalf("%s: it says %d MB, %s", when, q.ReservedMemMB, q.WaitReason)
	}
}

// Tick after tick: a job long in the queue is clamped only once it has found
// too little memory for two minutes without a break, and its status says the
// same. Room in between, though something else keeps it waiting, starts the
// time afresh, and so does a return to the queue.
func TestAJobIsClampedOnlyAfterALastingShortage(t *testing.T) {
	c, f, setFree := shortFleet(t, 9000)
	j := queuedForAnHour(t, c)
	waitsWhole(t, c, "before the first tick")
	c.scheduleTick()
	waitsWhole(t, c, "short for a moment")
	shortFor(t, c, j.ID, sched.ClampAfter-20*time.Second)
	c.scheduleTick()
	waitsWhole(t, c, "short for less than two minutes")

	setFree(30000)
	other := model.Job{ID: "other", Kind: "other", Command: "true", State: model.StateRunning, Machine: "gpubox", StartedAt: time.Now(), Detached: true, Needs: model.Needs{Cores: 12, MemMB: 512}}
	if err := c.store.SaveJob(other); err != nil {
		t.Fatal(err)
	}
	c.scheduleTick() // enough, but no core is free
	other.State = model.StateDone
	if err := c.store.SaveJob(other); err != nil {
		t.Fatal(err)
	}
	setFree(9000)
	c.scheduleTick()
	c.mu.Lock()
	since := time.Since(c.memShort[j.ID])
	c.mu.Unlock()
	if since > 10*time.Second {
		t.Fatalf("counted over the break: short for %s", since)
	}
	waitsWhole(t, c, "short again")

	shortFor(t, c, j.ID, sched.ClampAfter)
	c.scheduleTick()
	got, _, _ := c.store.GetJob(j.ID)
	if got.State != model.StateRunning || got.MemClampMB == 0 || got.MemClampMB >= 16384 || got.ClampNote == "" {
		t.Fatalf("after two minutes: %s with %d MB (%s)", got.State, got.MemClampMB, got.ClampNote)
	}
	startedTimes(t, f, 1)

	c.updateRun(got, backToQueue)
	c.scheduleTick()
	waitsWhole(t, c, "back in the queue")
}

// A job stopped at its memory cap asks for half as much again. Short of memory
// at that moment, the machine doesn't give it less than that at once, which
// may be the very cap it was stopped at.
func TestARetryAfterTheMemoryCapIsNotClampedAtOnce(t *testing.T) {
	c, f, setFree := shortFleet(t, 9000)
	j := queuedForAnHour(t, c)
	c.scheduleTick()
	shortFor(t, c, j.ID, sched.ClampAfter)
	c.scheduleTick()
	run, _, _ := c.store.GetJob(j.ID)
	if run.State != model.StateRunning || run.MemClampMB == 0 {
		t.Fatalf("not started with less: %+v", run)
	}
	startedTimes(t, f, 1)
	m, _, _ := c.store.GetMachine("gpubox")
	c.handleMemoryCapOOM(run, m, run.MemClampMB, run.MemClampMB, "killed: memory cap reached", nil)
	again, _, _ := c.store.GetJob(j.ID)
	if again.State != model.StateQueued || again.Needs.MemMB <= run.MemClampMB || again.MemClampMB != 0 {
		t.Fatalf("not back in the queue with more: %+v", again)
	}
	for range 3 {
		c.scheduleTick()
		waitsWhole(t, c, "retried")
	}
	setFree(30000)
	c.scheduleTick()
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateRunning || got.MemClampMB != 0 || got.Needs.MemMB != again.Needs.MemMB {
		t.Errorf("with room: %s, %d of %d MB", got.State, got.MemClampMB, again.Needs.MemMB)
	}
	startedTimes(t, f, 2)
}

// Nor does a job that another machine takes over keep the clamp of the one
// that failed it.
func TestARetryElsewhereAsksForAllItsMemoryAgain(t *testing.T) {
	c, _, _ := shortFleet(t, 9000)
	other := model.Machine{Name: "coordinator", OS: "linux", Arch: "amd64", Online: true, Cores: 12, MemTotalMB: 32768, MemAvailMB: 30000, Features: []string{"linux", "git"}}
	if err := c.store.UpsertMachine(other); err != nil {
		t.Fatal(err)
	}
	j := queuedForAnHour(t, c)
	j.State, j.Machine, j.StartedAt, j.MemClampMB, j.ClampNote = model.StateRunning, "gpubox", time.Now(), 7168, "less"
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	m, _, _ := c.store.GetMachine("gpubox")
	c.handleInfraFailure(j, m, "docker: no space", 0)
	if got, _, _ := c.store.GetJob(j.ID); got.State != model.StateQueued || got.MemClampMB != 0 || got.ClampNote != "" {
		t.Errorf("%s, clamped to %d MB: %s", got.State, got.MemClampMB, got.ClampNote)
	}
}

// Container jobs that keep a PC's Linux VM busy, with a break now and then,
// don't hold up a native job for ever: it waits for the VM's memory for
// sched.VMMemoryWait in all, and its status shows no clamp until then.
func TestAJobWaitsForAVMsMemoryOnlySoLong(t *testing.T) {
	c, f, _ := shortFleet(t, 9000)
	setVM := func(up bool) {
		t.Helper()
		m := model.Machine{Name: "gpubox", OS: "windows", Arch: "amd64", Online: true, Cores: 12, MemTotalMB: 32768, MemAvailMB: 9000, LinuxVMUp: up,
			Features: []string{"windows", "amd64", "git", "powershell", "docker"}, Docker: &model.DockerEngine{Platform: "linux/amd64", CPUs: 12, MemMB: 16384}}
		if err := c.store.UpsertMachine(m); err != nil {
			t.Fatal(err)
		}
	}
	setVM(true)
	j := queuedForAnHour(t, c)
	j.SnapshotRef, j.Needs.Features = "refs/takt/snap-1", []string{"windows"}
	if err := c.store.SaveJob(j); err != nil {
		t.Fatal(err)
	}
	waitedFor := func(d time.Duration) {
		t.Helper()
		c.mu.Lock()
		defer c.mu.Unlock()
		if _, ok := c.vmMemory[j.ID]; !ok {
			t.Fatal("it isn't known to wait for the VM's memory")
		}
		c.vmMemory[j.ID] = time.Now().Add(-d)
	}
	c.scheduleTick()
	waitsWhole(t, c, "the VM is up")
	waitedFor(sched.VMMemoryWait - time.Minute)
	setVM(false) // for a moment
	c.scheduleTick()
	waitsWhole(t, c, "the VM is down")
	setVM(true)
	c.scheduleTick()
	waitsWhole(t, c, "the VM is up again")
	c.mu.Lock()
	since := time.Since(c.vmMemory[j.ID])
	c.mu.Unlock()
	if since < sched.VMMemoryWait-2*time.Minute {
		t.Fatalf("the VM's break had it wait afresh: %s", since)
	}
	waitedFor(sched.VMMemoryWait)
	c.scheduleTick()
	got, _, _ := c.store.GetJob(j.ID)
	if got.State != model.StateRunning || got.MemClampMB == 0 || got.MemClampMB >= 16384 {
		t.Fatalf("after %s: %s with %d MB (%s)", sched.VMMemoryWait, got.State, got.MemClampMB, got.Reason)
	}
	startedTimes(t, f, 1)
}
