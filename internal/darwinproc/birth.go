// Package darwinproc asks the macOS kernel about processes, without cgo.
package darwinproc

// Birth is a process and where it came from. ID is the kernel's own number
// for it, which goes up with every process and is never given out again
// until a restart. Parent is that of the process that started it, whoever
// adopted it since.
type Birth struct {
	PID        int
	Start      int64 // seconds since 1970
	ID, Parent uint64
}
