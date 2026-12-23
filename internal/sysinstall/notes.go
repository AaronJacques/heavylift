package sysinstall

import (
	"os/exec"
	"runtime"
	"strings"
)

// CoordinatorNotes are what keeps a coordinator-only Mac from coming back by
// itself after a restart or a power cut. Setup says them and changes
// neither setting. It reads both without an administrator.
func CoordinatorNotes() []string {
	if runtime.GOOS != "darwin" {
		return nil
	}
	custom, _ := exec.Command("pmset", "-g", "custom").Output()
	return coordinatorNotes(fileVaultOn(), string(custom))
}

func coordinatorNotes(fileVault bool, pmsetCustom string) (notes []string) {
	if fileVault {
		notes = append(notes, "FileVault is on: after every restart or power cut the fleet has no coordinator until someone unlocks this Mac's disk, at its screen or, from macOS 26 on with Remote Login on, with a password over SSH. No login is needed after that. sudo fdesetup authrestart restarts it once without waiting, and only FileVault off lets it always start by itself")
	}
	for _, line := range strings.Split(pmsetCustom, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "autorestart" && f[1] == "0" {
			return append(notes, "this Mac stays off after a power cut: sudo pmset -a autorestart 1 has it start again. Takt leaves that setting to you")
		}
	}
	return notes
}

// fileVaultOn says whether FileVault encrypts this Mac's disk.
func fileVaultOn() bool {
	out, err := exec.Command("fdesetup", "isactive").Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}
