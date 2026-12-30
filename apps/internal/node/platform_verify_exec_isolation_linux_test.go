//go:build linux

package node

import (
	"errors"

	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
)

// isInertIsolationError reports the Linux-only condition where bubblewrap
// accepts the sandbox argv but leaves the read-only mounts inert.
func isInertIsolationError(err error) bool {
	return errors.Is(err, fsbox.ErrNotEnforced)
}
