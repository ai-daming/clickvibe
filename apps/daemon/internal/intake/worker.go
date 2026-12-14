package intake

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type IssueClient interface {
	// CreateIntakeIssue is the single instrumented POST for intake issue
	// creation. errors.Is(err, github.ErrIntakeIssueUnsent) positively proves
	// the request never began and is the only typed basis for one automatic
	// retry; every other outcome is ambiguous and must reconcile first.
	CreateIntakeIssue(context.Context, config.Repo, string, string) (codehost.CreatedIssue, error)
	// FindIntakeIssuesForReconciliation is the bounded pure marker lookup for
	// unknown create outcomes. It is only ever called from unknown-create
	// recovery with the exact recorded repository, marker and dispatch time.
	FindIntakeIssuesForReconciliation(context.Context, config.Repo, string, time.Time) ([]codehost.IntakeIssue, error)
	GetIntakeIssue(context.Context, config.Repo, int) (codehost.IntakeIssue, error)
	ListIntakeIssues(context.Context, config.Repo) ([]codehost.IntakeIssue, error)
}

type WorkerOptions struct {
	Agent         intakeagent.Agent
	GitHub        IssueClient
	Scan          func(string)
	AttachmentDir string
	DrainMode     func(context.Context) (string, error)
	// AgentBackend / AgentProvider / AgentModel describe the configured
	// identity of the backend for attempt telemetry. They are display-only:
	// admission and auth never depend on them.
	AgentBackend  string
	AgentProvider string
	AgentModel    string
}

func admitting(ctx context.Context, o WorkerOptions) bool {
	if ctx.Err() != nil {
		return false
	}
	if o.DrainMode == nil {
		return true
	}
	mode, err := o.DrainMode(ctx)
	return err == nil && mode == "" && ctx.Err() == nil
}

// Run processes persisted work until admission stops. One worker per daemon
// bounds model work separately from execution task slots. The owner joins Run
// before closing the database.
func (s *Service) Run(ctx context.Context, o WorkerOptions) {
	if o.Agent == nil || o.GitHub == nil {
		return
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.runDue(ctx, o)
		s.runSpec(ctx, o)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) runDue(ctx context.Context, o WorkerOptions) {
	if !admitting(ctx, o) {
		return
	}
	rows, err := s.DB.IntakeRows(ctx, store.IntakeFilter{PendingBy: nowMilli()})
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("read intake work", "cause", github.SummarizeDiagnostic(err.Error()))
		}
		return
	}
	for _, row := range rows {
		if !admitting(ctx, o) {
			return
		}
		r, err := unpack(row)
		if err == nil {
			if r.Writing {
				_, err = s.mutate(ctx, row, func(next *store.IntakeRow, rec *record) error {
					setWriteUnknown(next, rec, nil)
					return nil
				})
			} else {
				err = s.executeIntake(ctx, o, row, r)
			}
		}
		if err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrConflict) {
			slog.Warn("process intake work", "intake", row.ID, "cause", github.SummarizeDiagnostic(err.Error()))
		}
	}
}

// mutate applies an observation only to the exact state that was observed.
// The check and update run inside the same SQLite transaction.
func (s *Service) mutate(ctx context.Context, expected store.IntakeRow, update func(*store.IntakeRow, *record) error) (store.IntakeRow, error) {
	return s.mutateTx(ctx, expected, func(_ *store.Tx, row *store.IntakeRow, rec *record) error {
		return update(row, rec)
	})
}

func (s *Service) mutateTx(ctx context.Context, expected store.IntakeRow, update func(*store.Tx, *store.IntakeRow, *record) error) (store.IntakeRow, error) {
	var result store.IntakeRow
	err := s.DB.Change(ctx, func(tx *store.Tx) error {
		row, err := tx.Intake(expected.ID)
		if err != nil {
			return err
		}
		if row.NextAt != expected.NextAt || (!bytes.Equal(row.Data, expected.Data) && !onlyBufferedInputsChanged(expected, row)) {
			return store.ErrConflict
		}
		r, err := unpack(row)
		if err != nil {
			return err
		}
		wasLinked := r.IssueKey != ""
		if err := update(tx, &row, &r); err != nil {
			return err
		}
		if r.SpecEnabled && !r.Writing && r.Status != statusWriteUnknown {
			if err := r.settleSupplements(&row); err != nil {
				return err
			}
			if !wasLinked && r.IssueKey != "" {
				r.SpecRevision = max(1, r.SpecRevision)
				err := tx.BindSpec(r.IssueKey, r.ID, r.SpecRevision, r.CreateOnly)
				if r.IssueReused && errors.Is(err, store.ErrConflict) {
					resetReusedIssue(&r, &row)
				} else if err != nil {
					return err
				} else {
					r.SpecStatus = store.SpecPending
					r.SpecSummary = "已关联 Issue，等待准入和依赖核对，尚未启动实施。"
				}
			}
		}
		if err := pack(&row, r); err != nil {
			return err
		}
		if err := tx.SaveIntake(row); err != nil {
			return err
		}
		result = row
		return nil
	})
	return result, err
}

func (s *Service) failRead(ctx context.Context, row store.IntakeRow, phase string, cause error, retryable bool) error {
	if err := ctx.Err(); err != nil {
		return err // Leave the approved work due for restart.
	}
	_, err := s.mutate(ctx, row, func(next *store.IntakeRow, r *record) error {
		r.Attempts++
		r.Error = phase + "：" + github.SummarizeDiagnostic(cause.Error())
		if retryable && r.Attempts <= 3 {
			r.Status = statusRetrying
			delay := (1 << (r.Attempts - 1)) * time.Second
			next.NextAt = time.Now().Add(delay).UnixMilli()
		} else {
			r.Status = statusPaused
			next.NextAt = 0
		}
		return nil
	})
	return err
}
