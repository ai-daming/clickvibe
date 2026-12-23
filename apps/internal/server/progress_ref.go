package server

import (
	"context"
	"fmt"
	"os"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Development-progress lifecycle on the Server side (#689). An ordinary
// claim reads the issue's single progress ref under the issue lock and
// hands the saved candidate to the Team as Job.Progress; a ref that is
// known to exist but cannot be read back fails the claim with a bounded,
// redacted cause instead of being treated as no progress. The ref is
// cleaned up only when the delivery is formally received with nothing
// pending, or when a cancel is confirmed — by compare-and-swap delete, so
// a late or concurrent write can never be silently discarded.

// claimProgress reads one issue's saved development progress for an
// ordinary claim. Caller holds the issue's keyed lock under a valid
// claim, so the ref cannot move behind the Server's back. A missing ref
// is (nil, nil) — the original start path applies. A read or validation
// failure is returned as the claim's own failure: the next claim retries
// with backoff, and an existing saved candidate is never dropped or
// overwritten because one read was lost.
func claimProgress(ctx context.Context, pr p.Project, issueID string) (*p.JobProgress, error) {
	jp, err := readJobProgress(ctx, pr.Path, issueID)
	if err != nil {
		return nil, fmt.Errorf("claim progress: %w", err)
	}
	return jp, nil
}

// clearProgressRef deletes the issue's progress ref by compare-and-swap:
// the delete names the exact old value it observed, so a version the
// Server never confirmed cannot be removed by a stale cleanup. A lost
// delete report is reconciled by reading the ref back before any failure
// is reported — the outcome, not the command result, is the fact.
func clearProgressRef(ctx context.Context, pr p.Project, issueID string) error {
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		return fmt.Errorf("progress cleanup: %w", err)
	}
	old, err := git(ctx, pr.Path, nil, "show-ref", "--hash", "--verify", ref)
	if err != nil {
		if _, vErr := git(ctx, pr.Path, nil, "show-ref", "--verify", "--quiet", ref); vErr != nil {
			return nil // the ref does not exist: already clear
		}
		return fmt.Errorf("progress cleanup: read ref: %w", err)
	}
	if _, err := git(ctx, pr.Path, nil, "update-ref", "-d", ref, old); err != nil {
		// The delete outcome is unknown. Read back: a ref that is gone, or
		// that no longer holds the observed value, needs no further write.
		cur, vErr := git(ctx, pr.Path, nil, "show-ref", "--hash", "--verify", ref)
		if vErr != nil {
			return nil // the delete landed although its report was lost
		}
		if cur != old {
			return nil // a newer confirmed version replaced it; leave it alone
		}
		return fmt.Errorf("progress cleanup: delete ref: %w", err)
	}
	return nil
}

// clearProgressBestEffort runs one cleanup round where the surrounding
// transition is already final — a formally received delivery or a
// confirmed cancel. A leftover ref only wastes space and cannot resurrect
// work, so a failure is reported as one bounded, redacted line and never
// fails the transition that already succeeded.
func (s *Server) clearProgressBestEffort(ctx context.Context, pr p.Project, issueID string) {
	if err := ctx.Err(); err != nil {
		return
	}
	if err := clearProgressRef(ctx, pr, issueID); err != nil {
		fmt.Fprintln(os.Stderr, "server progress:", Safe(err))
	}
}
