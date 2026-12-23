package dataset

import "testing"

// Windows keeps its pipes outside the file system.
func makePipe(*testing.T, string) bool { return false }
