//go:build !darwin

package sysinstall

// Refusal is for a Mac so far; elsewhere Install says it.
func Refusal(Options) error { return nil }

// Replaces is for a Mac so far.
func Replaces(string) []string { return nil }

// CoordinatorNotes is for a Mac so far.
func CoordinatorNotes(Options) []string { return nil }

// Leftovers is for a Mac so far.
func Leftovers(string) []string { return nil }
