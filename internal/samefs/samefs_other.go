//go:build !unix && !windows

package samefs

import "errors"

// Check can't tell here; Discern runs on Linux and Windows.
func Check(string, string) (bool, error) {
	return false, errors.New("the filesystem check needs Linux or Windows")
}
