// Package simfleet runs a whole Takt fleet on one computer: a real
// coordinator and simulated machines, each a process of its own with its own
// home, all on 127.0.0.1. Tests and script/simfleet put its machines to
// sleep, cut their network, pull their power and set what they measure.
//
// The coordinator is cmd/takt built with the taktsim tag, which sends wake
// packets to the fleet's sink and notices a lost machine sooner. A machine's
// worker is cmd/takt-sim: the real link and the real calls, but for the few
// that would change or measure this computer. Its jobs run for real, on this
// computer: a container job without its container, a Windows job in a POSIX
// shell. There is no WSL, no Job Object and no GPU behind the figures.
//
// Nothing here is in a shipped takt.
package simfleet
