// Package darwinproc asks the macOS kernel about processes, without cgo.
package darwinproc

// Birth is a process and where it came from. ID is the kernel's own number
// for it, which goes up with every process and is never given out again
// until a restart. Parent is that of the process that started it, whoever
// adopted it since. Once its parent has ended and it runs another program,
// that is launchd's, though launchd didn't start it.
//
// Version is another such number, and a new one each time the process runs
// another program. ParentVersion is that of its parent as it started it, and
// stays so whatever happens after: 0 from a macOS that doesn't say.
type Birth struct {
	PID                    int
	Start                  int64 // seconds since 1970
	ID, Parent             uint64
	Version, ParentVersion int32
}
