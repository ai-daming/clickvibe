//go:build !darwin && !linux && !windows

package gocache

import "os"

// A hard link also refuses to replace the target. The common code drops
// the temporary second link immediately after installation.
func installNoReplace(root *os.Root, staging, marker string) error {
	return root.Link(staging, marker)
}
