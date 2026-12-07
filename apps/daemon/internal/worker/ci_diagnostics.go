package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	ciDiagnoseOp       = "ci-diagnose"
	ciDiagnoseBudget   = 8 * time.Second
	ciDiagnoseReplyGap = 250 * time.Millisecond
)

func (m *Manager) ciDiagnose(ctx context.Context, taskID, token string, req Request) (Response, error) {
	if !github.ValidCandidateSHA(req.Head) {
		return Response{}, errors.New("ci-diagnose requires a full candidate HEAD SHA")
	}
	if m.opts.CIDiagnostics == nil {
		return Response{}, errors.New("CI diagnostics are unavailable on this daemon")
	}
	// Leave room inside the transport's aggregate deadline for a reply.
	// A request supplied by hand cannot extend the daemon's own budget.
	deadline := time.Now().Add(ciDiagnoseBudget)
	if req.DeadlineMS != 0 {
		clientDeadline := time.UnixMilli(req.DeadlineMS).Add(-ciDiagnoseReplyGap)
		if clientDeadline.Before(deadline) {
			deadline = clientDeadline
		}
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	task, err := m.ciCandidate(ctx, taskID, req.Head)
	if err != nil {
		return Response{}, err
	}
	if task.BaseBranchError != "" {
		cause := github.SummarizeDiagnostic(redactToken(task.BaseBranchError, token))
		return Response{}, fmt.Errorf("diagnose CI target: %w (%s)", store.ErrBaseBranchMetadata, cause)
	}
	if task.EffectiveBaseBranch == "" && task.BaseBranch != "" {
		return Response{}, errors.New("diagnose CI target: declared base branch is not bound")
	}
	report, err := m.opts.CIDiagnostics(ctx, task.Repo, task.PRNumber, task.Branch, strings.ToLower(req.Head), task.EffectiveBaseBranch)
	if err != nil {
		return Response{}, fmt.Errorf("diagnose CI: %s", github.SummarizeDiagnostic(redactToken(err.Error(), token)))
	}
	return Response{CIDiagnostics: redactToken(report, token)}, nil
}

func (m *Manager) ciCandidate(ctx context.Context, taskID, head string) (store.Task, error) {
	var task store.Task
	err := m.opts.Store.Change(ctx, func(tx *store.Tx) error {
		var err error
		task, err = tx.Task(taskID)
		if err != nil {
			return fmt.Errorf("read CI repair task: %w", err)
		}
		if task.State != store.Running || task.CIRepairRounds <= 0 || task.PendingEffect != "" ||
			task.PRNumber <= 0 || task.Branch == "" {
			return errors.New("task has no active CI repair candidate")
		}

		// Entering CI repair clears ReviewedSHA. The current round's durable
		// event binds the candidate even after the Lead consumes the message.
		var payload, status string
		err = tx.QueryRow(`SELECT payload_json, status FROM actor_mailbox
			WHERE task_id=? AND to_actor_id=? AND kind=? ORDER BY id DESC LIMIT 1`,
			task.ID, store.LeadActorID(task.ID), store.MailboxCIChecksFailed).Scan(&payload, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("task has no recorded CI repair candidate")
		}
		if err != nil {
			return fmt.Errorf("read CI repair event: %w", err)
		}
		var event struct {
			PRNumber int    `json:"pr_number"`
			Head     string `json:"head_sha"`
			Round    int    `json:"round"`
		}
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			return fmt.Errorf("decode CI repair event: %w", err)
		}
		if (status != "pending" && status != "delivered") || event.PRNumber != task.PRNumber ||
			event.Round != task.CIRepairRounds || !strings.EqualFold(event.Head, head) {
			return errors.New("requested HEAD does not match the active CI repair candidate")
		}
		return nil
	})
	return task, err
}
