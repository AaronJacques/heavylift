//go:build taktsim && !windows

// takt-sim is a simulated fleet's machinery (internal/simfleet): each
// machine's worker, and what script/simfleet runs. It is never shipped.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"takt.now/takt/internal/simfleet"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "takt-sim:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(args) == 2 && args[0] == "worker" {
		syscall.CloseOnExec(3) // the pipe to the fleet that started it isn't for its jobs
		events := os.NewFile(3, "events")
		return simfleet.ServeWorker(ctx, args[1], func() { fmt.Fprintln(events, "sleep") })
	}
	if len(args) == 2 && args[0] == "guard" {
		syscall.CloseOnExec(3) // the fleet's marker is the guard's to hold, not its ps's
		return simfleet.Guard(args[1], os.Stdin)
	}
	return simfleet.Command(ctx, args, os.Stdout)
}
