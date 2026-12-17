//go:build unix

package importer

import (
	"errors"
	"syscall"
)

// crossDevice reports whether a rename failed because its two paths are on
// different filesystems.
func crossDevice(err error) bool { return errors.Is(err, syscall.EXDEV) }
