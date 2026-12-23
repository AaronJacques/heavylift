//go:build !windows

package worker

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The hold is tied to this process, so it can't outlive it, and changes no
// setting.
func TestHoldAwakeEndsWithTheProcess(t *testing.T) {
	bin := t.TempDir()
	said := filepath.Join(bin, "said")
	script := "#!/bin/sh\necho \"$*\" >'" + said + ".new' && mv '" + said + ".new' '" + said + "'\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(bin, "caffeinate"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan struct{})
	go func() { HoldAwake(ctx); close(ended) }()
	var got []byte
	for i := 0; i < 1000 && len(got) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
		got, _ = os.ReadFile(said)
	}
	if want := "-i -w " + strconv.Itoa(os.Getpid()); strings.TrimSpace(string(got)) != want {
		t.Fatalf("caffeinate %q, want %q", got, want)
	}
	cancel()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("it still holds this Mac awake")
	}
}
