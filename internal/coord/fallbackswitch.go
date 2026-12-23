package coord

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"

	"takt.now/takt/internal/worker"
)

// A fallback machine takes jobs only while no regular machine that could
// run them can be reached or woken (sched.FallbackFor): a laptop someone
// works on, which computes only when the machine that should is away.

// SetFallback turns a machine's fallback role on or off, and logs who
// asked.
func (c *Coordinator) SetFallback(name string, on bool, from string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok, err := c.store.GetMachine(name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no machine named %q", name)
	}
	if m.EphemeralJob != "" {
		return fmt.Errorf("%s is a Windows job's own VM, which runs only that job", name)
	}
	if on && m.CommandPower {
		return fmt.Errorf("%s is an overflow worker, which takes jobs once the others are full. Clear its power commands first (takt machine set %s --wake-command '' --sleep-command '')", name, name)
	}
	if m.Fallback == on {
		return nil
	}
	if err := c.store.SetFallback(name, on); err != nil {
		return err
	}
	if from == "" {
		from = "an API call"
	}
	state := "no longer a fallback machine"
	if on {
		state = "a fallback machine"
	}
	fmt.Fprintf(os.Stderr, "takt: %s is %s, from %s\n", name, state, from)
	c.triggerTick()
	go c.applyRole(name)
	return nil
}

// applyRole tells name's worker its role, when it is a Mac: a fallback one
// stays awake only while a job runs there. One that isn't connected hears
// it when it connects again. A worker from before roles doesn't know the
// call and stays awake for good, as it did.
func (c *Coordinator) applyRole(name string) {
	mu, _ := c.roleSends.LoadOrStore(name, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	m, ok, _ := c.store.GetMachine(name)
	if !ok || m.OS != "darwin" || m.EphemeralJob != "" || !c.hub.Connected(name) {
		return
	}
	role := worker.RoleRegular
	if m.Fallback {
		role = worker.RoleFallback
	}
	ctx, cancel := context.WithTimeout(context.Background(), InteractiveApplyTimeout)
	defer cancel()
	_ = c.hub.Call(ctx, name, []string{"role", role}, nil, nil, nil)
}

// errOldForFallback: the coordinator ignored the setting, as it does any
// it doesn't know.
var errOldForFallback = errors.New("the coordinator is older and doesn't know --fallback; update it first")

// SetFallback makes a machine a fallback one, or a regular one again. It
// reads the machine again: a coordinator from before the setting takes the
// request and changes nothing.
func (c *Client) SetFallback(ctx context.Context, name string, on bool) error {
	if err := c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/settings", map[string]bool{"fallback": on}, nil); err != nil {
		return err
	}
	ms, err := c.Machines(ctx)
	if err != nil {
		return err
	}
	for _, m := range ms {
		if m.Name == name && m.Fallback != on {
			return errOldForFallback
		}
	}
	return nil
}
