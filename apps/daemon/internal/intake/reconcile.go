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
	// Resolve before the settling transaction so the reopen decision sees the
	// live target identity; the update itself stays free of I/O.
	var issue codehost.IntakeIssue
	var repo config.Repo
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
		if err := r.checkCreatedLabels(issue.Labels); err != nil {
			return Session{}, fmt.Errorf("%w: %s", ErrReconcileLookup, err)
		}
		if issue.Number != decision.IssueNumber || issue.URL == "" {
			return Session{}, store.ErrConflict
		}
	} else if r.WritePhase == writeIssue && r.CreateTitle != "" {
		repo, err = s.Resolve(ctx, r.Repo)
		if err != nil {
			return Session{}, err
		}
	}
	updated, err := s.mutate(ctx, row, func(next *store.IntakeRow, r *record) error {
		if r.Status != statusWriteUnknown || r.Writing || r.Revision != decision.Revision {
			return store.ErrConflict
		}
		if issue.Number > 0 {
			finishIssue(next, r, issue.Number, issue.URL, issue.Labels...)
			return nil
		}
		if r.WritePhase == writeAttachment {
			// Keep the uncertain file manual, even if the new scope is approved.
			r.setAsset(r.UploadKey, "")
			r.WritePhase, r.UploadKey = "", ""
			r.Status, r.Error, r.Pending = statusCollecting, "", ""
			clearApproval(r)
			appendAssistant(r, "管理员已核对上次写入。请补充或复述建单范围，重新核对后可以确认建单。")
			next.NextAt = 0
			return nil
		}
		if validCreateJournal(*r) && r.validApproval() && createTargetUnchanged(repo, *r) {
			// The operator confirmed no Issue was created. Fence abandoned
			// lookups with a fresh operation marker, keep the exact approved
			// payload and target, and carry the unchanged approval forward
			// atomically with the revision bump: the requester's existing
			// resume action continues without reconfirming the scope, and the
			// revision change lets any later failure deliver a fresh notice.
			fresh, markerErr := newIntakeMarker()
			if markerErr != nil {
				return markerErr
			}
			r.CreateMarker = fresh
			r.CreateAttempts, r.CreateUnsent, r.LookedUp, r.CreateDispatchedAt = 0, false, false, 0
			r.Writing, r.WritePhase, r.UploadKey = false, "", ""
			r.Pending = pendingSummary
			appendAssistant(r, "管理员已核对 GitHub，确认该建单请求未创建 Issue。回复「继续处理」将继续按已确认的范围建单。")
			r.ApprovedRevision = r.Revision
			// Carry the approval binding forward atomically with the approval
			// itself: the same validated unchanged scope re-arms the exact
			// payload under the new revision.
			r.CreateApprovedID, r.CreateApprovedRevision = r.ApprovedID, r.ApprovedRevision
			r.Status, r.Error = statusPaused, ""
			next.NextAt = 0
			return nil
		}
		// Legacy record without a trustworthy journal, or a scope, target or
		// approval that no longer matches: re-collect from scratch. Nothing
		// dispatches under the prior authorization.
		clearCreateJournal(r)
		r.WritePhase, r.UploadKey = "", ""
		r.Status, r.Error, r.Pending = statusCollecting, "", ""
		clearApproval(r)
		appendAssistant(r, "管理员已核对上次写入。请补充或复述建单范围，重新核对后可以确认建单。")
		next.NextAt = 0
		return nil
	})
	if err != nil {
		return Session{}, err
	}
	if issue.Number > 0 && s.Scan != nil {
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
