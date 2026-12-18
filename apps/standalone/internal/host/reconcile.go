package host

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// ReconcileMerge only writes the missing GitSocial receipt. It never moves
// the target branch, including when an external integrator did the merge.
func (h *localHost) ReconcileMerge(ctx context.Context, issue string, expected protocol.PR) (protocol.PR, error) {
	if err := ctx.Err(); err != nil {
		return protocol.PR{}, err
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if err := h.prepareLocked(); err != nil {
		return protocol.PR{}, err
	}
	actual, err := h.lookupLocked(issue, expected.Branch)
	if err != nil || actual.ID != expected.ID || actual.Head != expected.Head || actual.Closed || actual.Merged {
		return actual, err
	}
	if !isAncestor(h.project.Path, expected.Head, "refs/heads/"+h.project.Base) {
		return actual, nil
	}
	return h.recordMergedLocked(h.workspace(), expected)
}
