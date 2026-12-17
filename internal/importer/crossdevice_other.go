//go:build !unix && !windows

package importer

// crossDevice can't tell here; Discern runs on Linux and Windows. The
// rename's own error is reported as it is.
func crossDevice(error) bool { return false }
