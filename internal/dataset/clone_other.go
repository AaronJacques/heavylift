//go:build !darwin && !linux

package dataset

import (
	"errors"
	"os"
)

// clone: NTFS can't.
func clone(string, string) error { return errors.ErrUnsupported }

func cloneOpen(*os.File, string) error { return errors.ErrUnsupported }
