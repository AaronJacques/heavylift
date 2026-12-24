package coord

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

// testClock is the wall clock until passLimit sets it ahead.
type testClock struct {
	mu    sync.Mutex
	ahead time.Duration
	armed map[*limitCtx]bool
}

func newTestClock() *testClock { return &testClock{armed: map[*limitCtx]bool{}} }

func (k *testClock) Now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return time.Now().Add(k.ahead)
}

// limitCtx ends when the clock it is from reaches at.
type limitCtx struct {
	context.Context
	at   time.Time
	done chan struct{}
	once sync.Once
	err  error // once done is closed
}

func (l *limitCtx) Deadline() (time.Time, bool) { return time.Time{}, false } // none on the wall clock
func (l *limitCtx) Done() <-chan struct{}       { return l.done }

func (l *limitCtx) Err() error {
	select {
	case <-l.done:
		return l.err
	default:
		return nil
	}
}

func (l *limitCtx) end(err error) { l.once.Do(func() { l.err = err; close(l.done) }) }

func (k *testClock) WithDeadline(ctx context.Context, d time.Time) (context.Context, context.CancelFunc) {
	l := &limitCtx{Context: ctx, at: d, done: make(chan struct{})}
	k.mu.Lock()
	k.armed[l] = true
	left := time.Until(d.Add(-k.ahead))
	k.mu.Unlock()
	timer := time.AfterFunc(left, func() { l.end(context.DeadlineExceeded) })
	stop := context.AfterFunc(ctx, func() { l.end(ctx.Err()) })
	return l, func() {
		timer.Stop()
		stop()
		l.end(context.Canceled)
		k.mu.Lock()
		delete(k.armed, l)
		k.mu.Unlock()
	}
}

// passLimit has j's time run out now.
func passLimit(t *testing.T, c *Coordinator, j model.Job) {
	t.Helper()
	j, _, err := c.store.GetJob(j.ID)
	if err != nil || j.Deadline().IsZero() {
		t.Fatalf("no limit to pass: %+v %v", j, err)
	}
	k := c.limits.(*testClock)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.ahead = time.Until(j.Deadline()) + time.Second
	for l := range k.armed {
		if !time.Now().Add(k.ahead).Before(l.at) {
			l.end(context.DeadlineExceeded)
		}
	}
}

// followed waits until a run is followed up to its limit.
func followed(t *testing.T, c *Coordinator) {
	t.Helper()
	k := c.limits.(*testClock)
	waitFor(t, "the run to be followed", 20*time.Second, func() bool {
		k.mu.Lock()
		defer k.mu.Unlock()
		return len(k.armed) > 0
	})
}

func TestTestClock(t *testing.T) {
	k := newTestClock()
	ctx, cancel := k.WithDeadline(t.Context(), time.Now().Add(20*time.Millisecond))
	defer cancel()
	<-ctx.Done()
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Errorf("at its time: %v", ctx.Err())
	}
	over, stop := context.WithCancel(t.Context())
	ctx, cancel = k.WithDeadline(over, time.Now().Add(time.Hour))
	defer cancel()
	child, end := context.WithCancel(ctx)
	defer end()
	stop()
	<-child.Done()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Errorf("with its parent over: %v", ctx.Err())
	}
}
