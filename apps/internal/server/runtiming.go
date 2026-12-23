package server

import (
	"context"
	"log/slog"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue run timing (issue #677, 口径 B): the accumulated actually-executing
// time across all of an issue's run rounds. One round is exactly one lease
// lifetime — from admission (lease ClaimedAt) to the lease's release, its
// replacement after expiry, or its ineligible drop. Running and merge-queue
// verification both hold such a lease; every human wait (paused, approval,
// needs_input, blocked) ends the lease before it can accrue. The settled
// total persists in decision.RunSeconds and is written only inside the
// decision's existing atomic state transitions at a round boundary — never
// by a heartbeat, tick or read.

// roundSeconds measures one closed round. A boundary before the claim time
// (clock skew, a zero claim stamp) contributes nothing rather than ever
// producing a negative delta or losing an already-settled total.
func roundSeconds(start, end time.Time) int {
	if start.IsZero() || !end.After(start) {
		return 0
	}
	return int(end.Sub(start).Seconds())
}

// settleRunSeconds adds one closed round to d's settled total. It mutates d
// in memory only; the caller persists it inside the transition it is already
// saving.
func settleRunSeconds(d *decision, l *lease, end time.Time) {
	if d == nil || l == nil {
		return
	}
	if d.RunSeconds < 0 {
		d.RunSeconds = 0 // a corrupt legacy total never subtracts
	}
	d.RunSeconds += roundSeconds(l.ClaimedAt, end)
}

// settleRound closes the lease's run round at end and persists the settled
// total through the decision's atomic save. The decision is re-read so the
// settlement can never republish a caller's in-memory mutations, and the
// caller's own copy is updated so its later rendering stays consistent.
// Caller holds the issue's keyed lock.
func (s *Server) settleRound(ctx context.Context, pr p.Project, id string, l *lease, end time.Time) error {
	if l == nil || end.Before(l.ClaimedAt) {
		return nil
	}
	d, err := readDecision(ctx, pr, id)
	if err != nil {
		return err
	}
	before := d.RunSeconds
	settleRunSeconds(&d, l, end)
	if d.RunSeconds == before {
		return nil
	}
	return d.save(ctx, pr, id)
}

// settleRoundBestEffort closes a round without ever failing the state
// transition it rides on: a lost timing increment is a bounded diagnostic,
// not a delivery failure. Caller holds the issue's keyed lock.
func (s *Server) settleRoundBestEffort(ctx context.Context, pr p.Project, id string, l *lease, end time.Time) {
	if err := s.settleRound(ctx, pr, id, l, end); err != nil {
		slog.Warn("run timing settlement failed", "project", pr.Name, "issue", id, "err", Safe(err))
	}
}
