package sched

import (
	"cmp"
	"slices"
	"time"

	"takt.now/takt/internal/model"
)

// SortQueue puts jobs in the order the planner looks at them: the class each
// queues in now (queuePriority), then its place there, then its age. Status
// shows this order too, or people would see a queue Takt doesn't follow. The
// order says who is looked at first, never where a job may run.
func SortQueue(jobs []model.Job, now time.Time) {
	slices.SortStableFunc(jobs, func(a, b model.Job) int {
		return cmp.Or(
			cmp.Compare(queuePriority(b, now), queuePriority(a, now)),
			queuePlace(a, now).Compare(queuePlace(b, now)),
			a.CreatedAt.Compare(b.CreatedAt),
			cmp.Compare(a.ID, b.ID),
		)
	})
}

// queuePlace is j's place in its class: when it was submitted, until someone
// moves it. A place counts in the class it was given in: taken along as the
// job ages into the next one, it would put the job ahead of jobs there that
// nobody moved it past, or behind them.
func queuePlace(j model.Job, now time.Time) time.Time {
	in := j.QueueIn
	if in == "" { // from before a place named its class: the job's own
		in = j.Priority.String()
	}
	if j.QueueAt.IsZero() || in != QueueClass(j, now) {
		return j.CreatedAt
	}
	return j.QueueAt
}

// queueClass is the jobs that queue in the class of the job id, in order, and
// id's index among them, -1 when it has no place of its own: a job attached to
// another waits for that one's run, wherever it stands.
func queueClass(jobs []model.Job, id string, now time.Time) ([]model.Job, int) {
	byID := func(j model.Job) bool { return j.ID == id && j.AttachedTo == "" }
	i := slices.IndexFunc(jobs, byID)
	if i < 0 {
		return nil, -1
	}
	class := queuePriority(jobs[i], now)
	var same []model.Job
	for _, j := range jobs {
		if j.AttachedTo == "" && queuePriority(j, now) == class {
			same = append(same, j)
		}
	}
	SortQueue(same, now)
	return same, slices.IndexFunc(same, byID)
}

// MarkMoves writes on each job of a sorted queue which jobs it can be moved
// past, for status.
func MarkMoves(queue []model.Job, now time.Time) {
	last := map[model.Priority]int{}
	for i := range queue {
		if queue[i].AttachedTo != "" {
			continue
		}
		class := queuePriority(queue[i], now)
		if up, ok := last[class]; ok {
			queue[i].MoveUp, queue[up].MoveDown = queue[up].ID, queue[i].ID
		}
		last[class] = i
	}
}

// MoveInQueue moves the job id one place up or down in its class and returns
// the jobs whose place that changes: it and its neighbour, and any behind them
// that shared a place. Their ages stay, which their waits are counted from.
// None is returned at the edge of the class.
func MoveInQueue(jobs []model.Job, id string, up bool, now time.Time) []model.Job {
	class, i := queueClass(jobs, id, now)
	other := i + 1
	if up {
		other = i - 1
	}
	if i < 0 || other < 0 || other >= len(class) {
		return nil
	}
	places := make([]time.Time, len(class))
	for k, j := range class {
		places[k] = queuePlace(j, now)
	}
	class[i], class[other] = class[other], class[i]
	var moved []model.Job
	for k := min(i, other); k < len(class); k++ {
		if k > 0 && !places[k].After(places[k-1]) {
			places[k] = places[k-1].Add(1)
		}
		if !queuePlace(class[k], now).Equal(places[k]) {
			class[k].QueueAt, class[k].QueueIn = places[k], QueueClass(class[k], now)
			moved = append(moved, class[k])
		}
	}
	return moved
}

// QueueClass is the class j queues in now, for people ("P1").
func QueueClass(j model.Job, now time.Time) string { return queuePriority(j, now).String() }
