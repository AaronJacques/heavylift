//go:build !darwin

package sysinstall

// Refusal is for a Mac so far; elsewhere Install says it.
func Refusal(Options) error { return nil }
