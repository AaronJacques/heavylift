//go:build !darwin && !linux

package dataset

import "errors"

// clone: NTFS can't.
func clone(string, string) error { return errors.ErrUnsupported }
