//go:build !windows

package simfleet

import (
	"context"
	"os"
	"sync"
	"testing"
)

// built are the programs every fleet of a test binary runs.
var built = &builds{}

type builds struct {
	sync.Once
	dir, takt, sim string
	err            error
}

// Main runs a package's tests and then removes the programs Start built. A
// package with tests that call Start calls it from its TestMain.
func Main(m *testing.M) int {
	code := m.Run()
	if built.dir != "" {
		_ = os.RemoveAll(built.dir)
	}
	return code
}

// programs builds the fleets' programs, once.
func programs(t testing.TB) (takt, sim string) {
	t.Helper()
	built.Do(func() {
		if built.dir, built.err = os.MkdirTemp("", "simbin"); built.err == nil {
			built.takt, built.sim, built.err = Build(built.dir)
		}
	})
	if built.err != nil {
		t.Fatal(built.err)
	}
	return built.takt, built.sim
}

// Start runs a fleet for a test, in a folder of its own, and ends it with
// the test. Fleets are heavy: run such tests one after another.
func Start(t testing.TB, machines ...Machine) *Fleet {
	t.Helper()
	return start(t, Config{}, machines...)
}

// start is Start with cfg, whose folder and programs it fills in.
func start(t testing.TB, cfg Config, machines ...Machine) *Fleet {
	t.Helper()
	if err := untried(); err != nil { // before it builds anything
		t.Skip(err)
	}
	cfg.Takt, cfg.Sim = programs(t)
	dir, err := os.MkdirTemp("", "sim") // t.TempDir's names are too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	cfg.Dir = dir
	f, err := Run(context.Background(), cfg, machines...)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Errorf("ending the fleet: %v", err)
		}
		if t.Failed() {
			t.Logf("the coordinator said:\n%s", f.Log(""))
			for _, m := range machines {
				t.Logf("%s said:\n%s", m.Name, f.Log(m.Name))
			}
		}
		if err := os.RemoveAll(f.cfg.Dir); err != nil {
			t.Errorf("removing the fleet: %v", err)
		}
	})
	return f
}
