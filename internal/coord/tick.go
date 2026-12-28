package coord

import (
	"sync"
	"time"
)

// clock is what tick reads; a test stops it.
var clock = time.Now

var ticked struct {
	sync.Mutex
	last time.Time
}

// tick is the time now, and later than every tick before it. Windows' clock
// stands still for up to 15 ms: by time.Now, a link that dropped right after
// a probe was asked dropped at the same moment, and which came first was lost.
func tick() time.Time {
	ticked.Lock()
	defer ticked.Unlock()
	now := clock()
	if !now.After(ticked.last) {
		now = ticked.last.Add(1)
	}
	ticked.last = now
	return now
}
