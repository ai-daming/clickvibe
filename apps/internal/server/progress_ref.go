package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var errProgressCapability = errors.New("claim requires parallel development progress support")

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
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		cur, readErr := currentProgressVersion(readCtx, pr, ref)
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

// claimProgress runs under the issue lock. Any pending v2 work requires a
// compatible Runner before dispatch can replace the current lease.
func (s *Server) claimProgress(ctx context.Context, job p.Job) (*p.JobProgress, error) {
	jp, err := readJobProgress(ctx, job.Project.Path, job.Issue.ID)
	if err != nil {
		return nil, fmt.Errorf("claim progress: %w", err)
	}
	if jp == nil {
		return nil, nil
	}
	formal := job.Head
	if jp.Start != "" && formal == "" {
		// A new task branch (including after partial delivery) starts on
		// the current target. It has no old task ref to use for coverage.
		formal = job.Base
	}
	rewrite, obsolete, err := progressCoverage(ctx, job.Project, jp, formal)
	if err != nil {
		return nil, fmt.Errorf("claim progress: %w", err)
	}
	if jp.Start != "" && !obsolete && job.ProgressFormat != p.ProgressFormatV2 {
		return nil, errProgressCapability
	}
	jp, err = s.applyProgressCoverage(ctx, job.Project, jp, rewrite, obsolete)
	if err != nil {
		return nil, fmt.Errorf("claim progress: %w", err)
	}
	return jp, nil
}

// progressCoverage computes the remaining work by ancestry. An adopted
// Worker can still matter when its integrated candidate was only partly
// received. Its exact head must be covered for that record to disappear.
func progressCoverage(ctx context.Context, pr p.Project, jp *p.JobProgress, formalHead string) (rewrite *p.ProgressCommitMeta, obsolete bool, err error) {
	if formalHead == "" {
		return nil, false, nil
	}
	if jp.Start == "" {
		covered, err := progressCandidateContained(ctx, pr, jp.Candidate, formalHead)
		return nil, covered, err
	}
	meta, err := parseProgressCommit(ctx, pr.Path, jp.Version)
	if err != nil {
		return nil, false, err
	}
	resume := meta.ResumeHead()
	resumeCovered, err := progressCandidateContained(ctx, pr, resume, formalHead)
	if err != nil {
		return nil, false, err
	}
	remaining := make([]p.ProgressWorker, 0, len(meta.Workers))
	for _, worker := range meta.Workers {
		covered, err := progressCandidateContained(ctx, pr, worker.Head, formalHead)
		if err != nil {
			return nil, false, err
		}
		if !covered {
			remaining = append(remaining, worker)
		}
	}
	if resumeCovered && len(remaining) == 0 {
		return nil, true, nil
	}
	if len(remaining) == len(meta.Workers) && (!resumeCovered || resume == formalHead && meta.Candidate == "") {
		return nil, false, nil
	}
	meta.Workers = remaining
	if resumeCovered {
		meta.Start = formalHead
		meta.Candidate = ""
	}
	return &meta, false, nil
}

// applyProgressCoverage changes only the exact version coverage was
// calculated against. A rewrite uses code parents and keeps the original
// requirement, baseline and source records for all remaining work.
func (s *Server) applyProgressCoverage(ctx context.Context, pr p.Project, jp *p.JobProgress, rewrite *p.ProgressCommitMeta, obsolete bool) (*p.JobProgress, error) {
	if obsolete {
		superseded, err := deleteProgressRefVersion(ctx, pr, jp.Ref, jp.Version)
		if superseded {
			return nil, fmt.Errorf("progress cleanup: %w", p.ErrProgressExpectMismatch)
		}
		return nil, err
	}
	if rewrite == nil {
		return jp, nil
	}
	message := p.ProgressCommitMessage(*rewrite)
	if message == "" {
		return nil, errors.New("progress cleanup: invalid remaining metadata")
	}
	args := []string{"-c", "user.name=ClickVibe Server", "-c", "user.email=server@clickvibe", "-c", "commit.gpgsign=false", "commit-tree", p.EmptyTreeOID}
	for _, parent := range rewrite.Parents() {
		args = append(args, "-p", parent)
	}
	version, err := git(ctx, pr.Path, []byte(message), args...)
	if err != nil {
		return nil, fmt.Errorf("progress cleanup: write remaining commit: %w", err)
	}
	if _, err := git(ctx, pr.Path, nil, "update-ref", "--no-deref", jp.Ref, version, jp.Version); err != nil {
		if err := s.progressWriteUncertain(ctx, pr, jp.Ref, version, jp.Version, err); err != nil {
			return nil, fmt.Errorf("progress cleanup: update remaining ref: %w", err)
		}
	}
	next := *jp
	next.Version, next.Start, next.Candidate = version, rewrite.Start, rewrite.Candidate
	return &next, nil
}

// retireDeliveredProgress runs after a formal acceptance or merge, under
// the issue lock. A failed retirement is retried on a later ordinary claim.
// A confirmed close also clears v1, preserving its terminal behavior.
func (s *Server) retireDeliveredProgress(ctx context.Context, pr p.Project, issueID, formalHead string, closed bool) {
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
	var rewrite *p.ProgressCommitMeta
	obsolete := closed && jp.Start == ""
	if !obsolete {
		rewrite, obsolete, err = progressCoverage(ctx, pr, jp, formalHead)
	}
	if err == nil {
		_, err = s.applyProgressCoverage(ctx, pr, jp, rewrite, obsolete)
	}
	if err != nil {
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

// clearProgressBestEffort discards saved work after a confirmed cancel.
func (s *Server) clearProgressBestEffort(ctx context.Context, pr p.Project, issueID string) {
	if err := ctx.Err(); err != nil {
		return
	}
	if err := clearProgressRef(ctx, pr, issueID); err != nil {
		fmt.Fprintln(os.Stderr, "server progress:", Safe(err))
	}
}
