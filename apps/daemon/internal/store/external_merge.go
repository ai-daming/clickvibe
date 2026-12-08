package store

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
)

const ExternalMergeSource = "github_external"

const (
	MergeEvidenceSatisfied = "satisfied"
	MergeEvidenceMissing   = "missing"
	MergeEvidenceUnknown   = "unknown"
)

// ExternalMerge records the observed PR's landing separately from the task's
// historical review and approval fields.
type ExternalMerge struct {
	Source             string                     `json:"source"`
	CandidateSHA       string                     `json:"candidate_sha"`
	MergeCommitSHA     string                     `json:"merge_commit_sha"`
	IndependentReview  string                     `json:"independent_review"`
	AcceptanceEvidence string                     `json:"acceptance_evidence"`
	Requirements       []review.RequirementStatus `json:"requirements"`
}

const externalMergeCandidate = `pr_number>0 AND branch<>'' AND pending_effect='' AND reconcile_action=''
	AND (state='ready_to_merge' OR (state='needs_input' AND resume_state<>'merging')
		OR (state='reconcile' AND resume_state='reviewing'))`

func (s *Store) ExternalMergeCandidates(ctx context.Context) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+taskFields+" FROM tasks WHERE "+externalMergeCandidate+" ORDER BY created_at,id")
	if err != nil {
		return nil, err
	}
	return collectTasks(rows)
}

// ChangeExternalMerge repeats the local safety checks under the same hold
// lock used for admission. Callers perform GitHub reads between transactions.
func (s *Store) ChangeExternalMerge(ctx context.Context, expected Task, apply func(*Tx, *Task) error) error {
	s.holdsMu.Lock()
	defer s.holdsMu.Unlock()
	if _, held := s.holds[expected.ID]; held {
		return ErrConflict
	}
	return s.Change(ctx, func(tx *Tx) error {
		current, err := readTask(tx.QueryRow("SELECT "+taskFields+" FROM tasks WHERE id=? AND revision=? AND "+externalMergeCandidate,
			expected.ID, expected.Revision))
		if err == ErrNotFound {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		runs, err := tx.ActiveRuns(current.ID)
		if err != nil {
			return err
		}
		if len(runs) != 0 {
			return ErrConflict
		}
		var busy bool
		err = tx.QueryRow(`SELECT
			EXISTS(SELECT 1 FROM task_actors WHERE task_id=? AND (state='running' OR pid<>0))
			OR EXISTS(SELECT 1 FROM merge_queue WHERE task_id=? AND managed=1 AND state IN (?,?))
			OR EXISTS(SELECT 1 FROM lead_github_edits WHERE task_id=? AND state='pending' AND candidate<>'')`,
			current.ID, current.ID, MergeQueued, MergePublishing, current.ID).Scan(&busy)
		if err != nil {
			return err
		}
		if busy {
			return ErrConflict
		}
		if apply == nil {
			return nil
		}
		return apply(tx, &current)
	})
}
