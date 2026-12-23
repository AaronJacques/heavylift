package worker

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestNativeMacProcessTreeCanBeMeasured(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "20")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	procs := listProcs()
	if procs[cmd.Process.Pid].ppid != os.Getpid() {
		t.Fatal("ps did not report the native child")
	}
	if memory, _ := nativeTreeUsage(procs, os.Getpid()); memory == 0 {
		t.Fatal("the native child did not contribute memory")
	}
}

// diskWithFree makes every disk one with percent of it free.
func diskWithFree(t *testing.T, percent uint64) {
	t.Helper()
	old := diskSpace
	diskSpace = func(string) (free, size uint64, ok bool) { return percent << 30, 100 << 30, true }
	t.Cleanup(func() { diskSpace = old })
}

// A Mac takes no job with under 5% of its disk free. This only looks: a job
// there would tidy the machine running the tests.
func TestMacDiskLimit(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	for _, c := range []struct {
		free  uint64
		short bool
	}{{4, true}, {5, false}, {60, false}} {
		diskWithFree(t, c.free)
		if got := disksShort(context.Background(), minFreePercent); got != c.short {
			t.Errorf("%d%% free: too full for a job %v", c.free, got)
		}
	}
}

func TestNativeMacShippedCheckout(t *testing.T) {
	t.Setenv("TAKT_CACHE_DIR", t.TempDir())
	req, remote := withJob(t)
	req.RemoteGitURL, req.NativeMac = remote, true
	req.Command = "test -f prepared && cat \"$TAKT_WITH_LIB/version\""
	req.PrepareCmd = "touch prepared"
	req.MemMB, req.Cores = 1024, 1
	diskWithFree(t, 60)
	var out bytes.Buffer
	res := RunExec(context.Background(), req, &out)
	if res.ExitCode != 0 || !strings.Contains(out.String(), "uncommitted") {
		t.Fatalf("%+v %s", res, out.String())
	}
	for _, on := range []bool{false, true} {
		if err := writeCapabilities(Capabilities{MacOSVMs: &on}); err != nil {
			t.Fatal(err)
		}
		if res := RunExec(context.Background(), req, &out); res.InfraError == "" {
			t.Fatalf("accepted native work after mode changed: %+v", res)
		}
	}
}
