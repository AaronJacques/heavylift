package sched

import (
	"cmp"
	"slices"
	"time"

	"takt.now/takt/internal/model"
)

// SortQueue puts jobs in the order the planner looks at them: the class each
// queues in now (queuePriority), then its age. Status shows this order too, or
// people would see a queue Takt doesn't follow.
func SortQueue(jobs []model.Job, now time.Time) {
	slices.SortStableFunc(jobs, func(a, b model.Job) int {
		return cmp.Or(
			cmp.Compare(queuePriority(b, now), queuePriority(a, now)),
			a.CreatedAt.Compare(b.CreatedAt),
			cmp.Compare(a.ID, b.ID),
		)
	})
}
