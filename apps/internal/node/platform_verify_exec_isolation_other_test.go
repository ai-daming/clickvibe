//go:build !linux

package node

// isInertIsolationError is Linux-only (§1017); other platforms have no fsbox
// mount-enforcement probe and keep their existing skip behaviour.
func isInertIsolationError(error) bool {
	return false
}
