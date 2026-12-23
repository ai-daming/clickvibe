//go:build !windows

package node

// platformTransportError reports whether err is a Windows-specific
// transport error. On non-Windows platforms no such errors exist.
func platformTransportError(err error) bool {
	return false
}
