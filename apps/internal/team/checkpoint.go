package team

import (
	"context"
	"slices"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// attachCheckpoint runs after the final exit decision and before the private
// checkouts are removed. integrateResults keeps the adopted provenance and
// advances base and job.Base together after syncing the Lead checkout.
func (t *team) attachCheckpoint(parent context.Context, res *protocol.Result, runErr error) {
	if parent.Err() != nil || t.job.Queue != nil || t.base == t.job.Base ||
		!slices.ContainsFunc(t.adopted, func(r workResult) bool { return len(r.commits) > 0 }) {
		return
	}
	status := res.Status
	switch status {
	case "":
		if runErr == nil {
			return
		}
		status = "failed"
	case "failed", "wait":
	case "needs_input":
		if h := t.firedHalt(); h == nil || h.kind != "budget" {
			return
		}
	default:
		return
	}

	// Use the still-live parent so an expired work budget can preserve the
	// candidate without changing the original error or stop reason.
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	// The integrated commit is already in the project repo, independent of
	// subsequent edits or commits in the Lead checkout.
	if err := t.ensureNetChange(ctx, t.base); err != nil {
		_ = t.logf(ctx, "team", "system", "note", "", "Inspect interrupted candidate: "+protocol.DiagnosticTail(t.failureCauseText(err.Error())))
		return
	}
	if ctx.Err() != nil {
		return
	}
	// Node packages these objects from the project repo. Only normal
	// delivery updates the publication ref and attaches approval evidence.
	res.Status, res.Head, res.CheckpointBase = status, t.base, t.job.Base
}
