//go:build !windows

package simfleet

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
)

// built are the programs every fleet of a test binary runs.
var built struct {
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

// Start runs a fleet for a test, in a folder of its own, and ends it with
// the test. Fleets are heavy: run such tests one after another.
func Start(t testing.TB, machines ...Machine) *Fleet {
	t.Helper()
	built.Do(func() {
		if built.dir, built.err = os.MkdirTemp("", "simbin"); built.err == nil {
			built.takt, built.sim, built.err = Build(built.dir)
		}
	})
	if built.err != nil {
		t.Fatal(built.err)
	}
	dir, err := os.MkdirTemp("", "sim") // t.TempDir's names are too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	f, err := Run(context.Background(), Config{Dir: dir, Takt: built.takt, Sim: built.sim}, machines...)
	if errors.Is(err, ErrUntried) {
		_ = os.RemoveAll(dir)
		t.Skip(err)
	}
	if err != nil {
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
