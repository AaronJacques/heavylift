package worker

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"time"
)

// HoldAwake keeps a Mac that is a coordinator only from idle sleep while
// this process runs, as keepAwake does on a worker's. No setting changes:
// the hold ends with the process.
func HoldAwake(ctx context.Context) {
	for ctx.Err() == nil {
		_ = exec.CommandContext(ctx, "caffeinate", "-i", "-w", strconv.Itoa(os.Getpid())).Run()
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}
