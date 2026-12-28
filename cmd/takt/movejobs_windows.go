package main

import "takt.now/takt/internal/sysinstall"

// On Windows the elevated PowerShell installer moves a per-user install
// (its Scheduled Tasks stop first); takt.exe moves nothing itself.

func prepareMove(string, moveFlags) ([]sysinstall.MovedJob, []string, []sysinstall.PersonJob) {
	return nil, nil, nil
}

func askYesNo() func(string) bool { return nil }
