package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Development-progress lifecycle on the Server side (#689). An ordinary
// claim reads the issue's single progress ref under the issue lock and
// hands the saved candidate to the Team as Job.Progress; a ref that is
// known to exist but cannot be read back fails the claim with a bounded,
// redacted cause instead of being treated as no progress. Progress whose
// candidate is already contained in the formal task head is obsolete (the
// work was formally received, or a previous cleanup was lost): it is
// retired by compare-and-swap against its exact confirmed version, never
// handed out as a start point. Only a formally received delivery with no
// pending work, or a confirmed cancel/close, removes a still-pending ref.

// currentProgressVersion reads one ref's exact current value through the
// shared Git read helper. An empty value means the ref does not exist; any
// Git failure is returned as an error and is never mistaken for absence.
func currentProgressVersion(ctx context.Context, pr p.Project, ref string) (string, error) {
	return readProgressRef(ctx, pr.Path, ref)
}

// progressCandidateContained reports whether candidate is already in the
// formal task head — equal to it or an ancestor of it. A failed ancestry
// read is an error, never a silent "no".
func progressCandidateContained(ctx context.Context, pr p.Project, candidate, formalHead string) (bool, error) {
	if candidate == "" || formalHead == "" {
		return false, nil
	}
	if candidate == formalHead {
		return true, nil
	}
	if _, err := git(ctx, pr.Path, nil, "merge-base", "--is-ancestor", candidate, formalHead); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return false, nil
		}
		return false, fmt.Errorf("progress containment: %w", err)
	}
	return true, nil
}

// deleteProgressRefVersion removes one progress ref only while it still
// holds expected. A lost delete report is reconciled by reading the ref
// back: gone means the delete landed, a different value means a newer
// confirmed version replaced it (reported as superseded and left alone),
// the same value means a definite failure. A failed read-back is an error,
// never proof that the ref is gone.
func deleteProgressRefVersion(ctx context.Context, pr p.Project, ref, expected string) (superseded bool, err error) {
	if _, err := git(ctx, pr.Path, nil, "update-ref", "--no-deref", "-d", ref, expected); err != nil {
		cur, readErr := currentProgressVersion(ctx, pr, ref)
		if readErr != nil {
			return false, fmt.Errorf("progress cleanup: read back ref: %w", readErr)
		}
		switch cur {
		case "":
			return false, nil // the delete landed although its report was lost
		case expected:
			return false, fmt.Errorf("progress cleanup: delete ref: %w", err)
		default:
			return true, nil // a newer confirmed version replaced it
		}
	}
	return false, nil
}

// deleteProgressVersion is deleteProgressRefVersion for one issue's ref.
func deleteProgressVersion(ctx context.Context, pr p.Project, issueID, expected string) (bool, error) {
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		return false, fmt.Errorf("progress cleanup: %w", err)
	}
	return deleteProgressRefVersion(ctx, pr, ref, expected)
}

// claimProgress reads one issue's saved development progress for an
// ordinary claim under the issue's keyed lock. A missing ref is (nil, nil).
// A read or validation failure fails the claim instead of being reported
// as no progress. Progress whose candidate is already contained in the
// formal head is obsolete: it is retired by exact confirmed version before
// the claim is handed out, and the claim yields no start point. If that
// retirement cannot be confirmed (or another version replaced it while it
// ran), the claim fails too — the next Team must never receive an upload
// basis whose ref still holds an old value.
func claimProgress(ctx context.Context, pr p.Project, issueID, formalHead string) (*p.JobProgress, error) {
	jp, err := readJobProgress(ctx, pr.Path, issueID)
	if err != nil {
		return nil, fmt.Errorf("claim progress: %w", err)
	}
	if jp == nil {
		return nil, nil
	}
	contained, err := progressCandidateContained(ctx, pr, jp.Candidate, formalHead)
	if err != nil {
		return nil, fmt.Errorf("claim progress: %w", err)
	}
	if !contained {
		return jp, nil
	}
	superseded, err := deleteProgressVersion(ctx, pr, issueID, jp.Version)
	if err != nil {
		return nil, fmt.Errorf("claim progress: stale cleanup: %w", err)
	}
	if superseded {
		return nil, fmt.Errorf("claim progress: ref changed during stale cleanup")
	}
	return nil, nil
}

// retireProgressContained clears a saved progress ref when its candidate
// is already contained in the formal task head, and never touches progress
// that still carries work outside that head. It is called under the issue
// lock right after a formal acceptance or a partial merge; the delete is
// CAS on the exact confirmed version, and failures stay one bounded,
// redacted line — the next claim re-recognizes the obsolete ref.
func (s *Server) retireProgressContained(ctx context.Context, pr p.Project, issueID, formalHead string) {
	if formalHead == "" || ctx.Err() != nil {
		return
	}
	jp, err := readJobProgress(ctx, pr.Path, issueID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "server progress: retire:", Safe(err))
		return
	}
	if jp == nil {
		return
	}
	contained, err := progressCandidateContained(ctx, pr, jp.Candidate, formalHead)
	if err != nil {
		fmt.Fprintln(os.Stderr, "server progress: retire:", Safe(err))
		return
	}
	if !contained {
		return
	}
	if _, err := deleteProgressVersion(ctx, pr, issueID, jp.Version); err != nil {
		fmt.Fprintln(os.Stderr, "server progress: retire:", Safe(err))
	}
}

// clearProgressRef deletes the issue's progress ref by compare-and-swap:
// the delete names the exact old value it observed, so a version the
// Server never confirmed cannot be removed by a stale cleanup. A missing
// ref is a no-op; a read failure or a failed read-back after a delete is
// an error, never mistaken for absence. A lost delete report is reconciled
// by reading the ref back before any failure is reported.
func clearProgressRef(ctx context.Context, pr p.Project, issueID string) error {
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		return fmt.Errorf("progress cleanup: %w", err)
	}
	old, err := currentProgressVersion(ctx, pr, ref)
	if err != nil {
		return fmt.Errorf("progress cleanup: read ref: %w", err)
	}
	if old == "" {
		return nil // the ref does not exist: already clear
	}
	if _, err := deleteProgressRefVersion(ctx, pr, ref, old); err != nil {
		return err
	}
	return nil
}

// clearProgressBestEffort runs one cleanup round where the surrounding
// transition is already final — a formally received delivery or a
// confirmed cancel/close. A leftover ref only wastes space and cannot
// resurrect work, so a failure is reported as one bounded, redacted line
// and never fails the transition that already succeeded.
func (s *Server) clearProgressBestEffort(ctx context.Context, pr p.Project, issueID string) {
	if err := ctx.Err(); err != nil {
		return
	}
	if err := clearProgressRef(ctx, pr, issueID); err != nil {
		fmt.Fprintln(os.Stderr, "server progress:", Safe(err))
	}
}
