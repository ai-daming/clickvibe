package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
)

// WorkerVerification contains only fields the Worker may report. The Task
// controller supplies every binding field from its own actor and worktree.
type WorkerVerification struct {
	Identifier    string              `json:"identifier"`
	Command       string              `json:"command"`
	Result        verification.Result `json:"result"`
	Scopes        []string            `json:"scopes"`
	ArtifactIndex string              `json:"artifact_index,omitempty"`
	ExpectedHead  string              `json:"expected_head"`
}

func (c *TaskController) RecordVerification(ctx context.Context, actorID, requestID string, entry WorkerVerification) (int64, error) {
	reply := c.callWorker(ctx, workerCall{action: "record", id: actorID, requestID: requestID, evidence: entry, ctx: ctx})
	if reply.err != nil {
		return 0, fmt.Errorf("Worker verification recording: %s", github.SummarizeDiagnostic(reply.err.Error()))
	}
	return reply.recordID, nil
}

func (c *TaskController) recordWorkerVerification(call workerCall) (int64, error) {
	rt := c.actors[call.id]
	if c.handoffRequested() {
		return 0, errors.New("task controller is handing off")
	}
	if rt == nil || rt.actor.Role != "worker" || rt.turn == nil || rt.stop != nil {
		return 0, errors.New("authenticated Worker has no active turn in this task")
	}
	actor := rt.actor
	if actor.VerificationIssueDigest == "" {
		return 0, errors.New("Worker Issue snapshot is unavailable")
	}
	entry := call.evidence
	evidence := verification.Evidence{
		Source: verification.SourceWorker, Identifier: entry.Identifier, Command: entry.Command,
		Result: entry.Result, Scopes: slices.Clone(entry.Scopes), ArtifactIndex: entry.ArtifactIndex,
	}
	if err := verification.ValidateSubmission(evidence, entry.ExpectedHead); err != nil {
		return 0, err
	}
	for _, value := range append([]string{entry.Identifier, entry.Command, entry.ArtifactIndex}, entry.Scopes...) {
		if github.RedactDiagnostic(value) != value {
			return 0, errors.New("evidence contains a credential")
		}
	}

	ctx, cancel := context.WithTimeout(call.ctx, 8*time.Second)
	defer cancel()
	// Namespace the stable transport request ID with the authenticated actor.
	requestID := actor.ID + ":" + call.requestID
	prior, err := c.config.Store.WorkerVerificationReplay(ctx, c.task.ID, requestID, entry.ExpectedHead, evidence)
	if err != nil {
		return 0, err
	}
	if prior != 0 {
		return prior, nil
	}
	// Workers run in daemon-created linked worktrees. A replacement
	// checkout (including a standalone repository) cannot be recorded.
	canonical, err := filepath.EvalSymlinks(actor.WorktreePath)
	if err != nil || canonical != actor.WorktreePath {
		return 0, errors.New("verification capture: Worker worktree is unavailable or redirected")
	}
	marker, err := os.Lstat(filepath.Join(canonical, ".git"))
	if err != nil || !marker.Mode().IsRegular() {
		return 0, errors.New("verification capture: Worker linked-worktree metadata is unavailable")
	}
	evidence.Binding, err = verification.Capture(verification.WithGitDiagnostic(ctx, github.SummarizeDiagnostic), canonical, actor.VerificationIssueDigest, evidence.Scopes)
	if err != nil {
		return 0, err
	}
	if evidence.Binding.ObservedCommit != entry.ExpectedHead {
		return 0, errors.New("verification capture: tested HEAD does not match the Worker worktree HEAD")
	}
	record, _, err := c.config.Store.AddVerification(ctx, c.task.ID, requestID, evidence)
	if err != nil {
		return 0, err
	}
	if record.Evidence.Binding.ObservedCommit != entry.ExpectedHead {
		return 0, errors.New("verification replay: tested HEAD differs from the recorded request")
	}
	return record.ID, nil
}
