//go:build windows

package samefs

import (
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// Check reports whether two paths live on the same volume: the same volume
// mount point, which is what makes a move between them a rename.
func Check(a, b string) (bool, error) {
	va, err := volume(a)
	if err != nil {
		return false, err
	}
	vb, err := volume(b)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(va, vb), nil
}

func volume(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	// A path that doesn't exist has no volume to speak of.
	if _, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(abs)); err != nil {
		return "", fmt.Errorf("%s: %w", p, err)
	}
	buf := make([]uint16, windows.MAX_PATH+1)
	if err := windows.GetVolumePathName(windows.StringToUTF16Ptr(abs), &buf[0], uint32(len(buf))); err != nil {
		return "", fmt.Errorf("%s: %w", p, err)
	}
	return windows.UTF16ToString(buf), nil
}
