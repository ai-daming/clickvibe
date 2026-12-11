package intake

import (
	"context"
	"errors"
	"fmt"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// ErrReconcileLookup marks a failed, secret-redacted read of the known issue.
var ErrReconcileLookup = errors.New("核对已建 Issue")

// Reconciliation records an operator's verification of an uncertain write.
// Reopen confirms that no Issue was created and asks for fresh authorization.
type Reconciliation struct {
	Revision    int64 `json:"revision"`
	IssueNumber int   `json:"issue_number"`
	Reopen      bool  `json:"reopen"`
}

// Reconcile settles one previously dispatched effect. It never writes remotely.
func (s *Service) Reconcile(ctx context.Context, id string, decision Reconciliation) (Session, error) {
	if decision.Revision < 1 || decision.IssueNumber < 0 || (decision.IssueNumber > 0) == decision.Reopen {
		return Session{}, ErrInvalid
	}
	row, err := s.DB.ReadIntake(ctx, id)
	if err != nil {
		return Session{}, err
	}
	r, err := unpack(row)
	if err != nil {
		return Session{}, err
	}
	if r.Status != statusWriteUnknown || r.Writing || r.Revision != decision.Revision {
		return Session{}, store.ErrConflict
	}
	var issue codehost.IntakeIssue
	if decision.IssueNumber > 0 {
		if r.WritePhase != writeIssue || s.LookupIssue == nil {
			return Session{}, store.ErrConflict
		}
		repo, resolveErr := s.Resolve(ctx, r.Repo)
		if resolveErr != nil {
			return Session{}, resolveErr
		}
		issue, err = s.LookupIssue(ctx, repo, decision.IssueNumber)
		if err != nil {
			return Session{}, fmt.Errorf("%w: %s", ErrReconcileLookup, github.SummarizeDiagnostic(err.Error()))
		}
		if issue.Number != decision.IssueNumber || issue.URL == "" {
			return Session{}, store.ErrConflict
		}
	}
	updated, err := s.mutate(ctx, row, func(next *store.IntakeRow, r *record) error {
		if issue.Number > 0 {
			finishIssue(next, r, issue.Number, issue.URL)
			return nil
		}
		if r.WritePhase == writeAttachment {
			// Keep the uncertain file manual, even if the new scope is approved.
			r.setAsset(r.UploadKey, "")
		}
		r.WritePhase, r.UploadKey = "", ""
		r.Status, r.Error, r.Pending = statusCollecting, "", ""
		clearApproval(r)
		appendAssistant(r, "管理员已核对上次写入。请补充或复述建单范围，重新核对后可以确认建单。")
		return nil
	})
	if err != nil {
		return Session{}, err
	}
	if issue.Number > 0 && row.Owner != "" && s.Scan != nil {
		s.Scan(r.Repo)
	}
	result, err := unpack(updated)
	if err != nil {
		return Session{}, err
	}
	return result.snapshot().Session, nil
}

// IssueLookup is a verified read of one known repository and Issue number.
type IssueLookup func(context.Context, config.Repo, int) (codehost.IntakeIssue, error)
