package coord

import (
	"context"
	"time"

	"takt.now/takt/internal/model"
)

// limitClock is the clock jobs' time limits go by. Tests have one they set
// past a limit, once what they wait for has happened: a short limit passes
// too early on a busy computer.
type limitClock interface {
	Now() time.Time
	WithDeadline(ctx context.Context, d time.Time) (context.Context, context.CancelFunc)
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

func (wallClock) WithDeadline(ctx context.Context, d time.Time) (context.Context, context.CancelFunc) {
	return context.WithDeadline(ctx, d)
}

// pastLimit says whether j's time limit has passed.
func (c *Coordinator) pastLimit(j model.Job) bool {
	d := j.Deadline()
	return !d.IsZero() && c.limits.Now().After(d)
}
