//go:build !darwin

package dataset

import "os"

// writeThrough puts a file's content in safety from a power cut.
func writeThrough(f *os.File) error { return f.Sync() }

// flushDisk: writeThrough did it (sync_darwin.go).
func flushDisk(string) error { return nil }
