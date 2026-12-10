package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
)

type workerVerificationObservation struct {
	RecordID      int64                `json:"record_id"`
	WorkerID      string               `json:"worker_id"`
	Identifier    string               `json:"identifier"`
	Command       string               `json:"command"`
	Scopes        []string             `json:"scopes"`
	Result        verification.Result  `json:"result"`
	Binding       verification.Binding `json:"binding"`
	Artifact      string               `json:"artifact_index,omitempty"`
	Applicability string               `json:"applicability"`
	Cause         string               `json:"cause,omitempty"`
	// RunID mirrors the completion event's run_id (ActorTurn.ID); zero
	// means the historical event predates the field.
	RunID int64 `json:"run_id,omitempty"`
	// ArtifactStatus resolves a managed artifact reference at wake time:
	// ok, missing or invalid. Legacy artifact_index strings stay opaque and
	// carry no status. A missing or invalid entry is never proof.
	ArtifactStatus string `json:"artifact_status,omitempty"`
	ArtifactCause  string `json:"artifact_cause,omitempty"`
}

// workerVerificationWake provides execution history for completed,
// failed and stalled Workers in this delivery. Read it at dispatch so a
// pending event still has its evidence after controller adoption.
func (c *TaskController) workerVerificationWake(messages []store.ActorMessage, digest string) string {
	workers := make(map[string]bool)
	runIDs := make(map[string]int64)
	for _, message := range messages {
		if message.FromActorID == "" {
			continue
		}
		switch message.Kind {
		case "worker_finished", "worker_failed", "worker_stalled":
		default:
			continue
		}
		workers[message.FromActorID] = true
		// Lenient decode: historical payloads without run_id keep zero and
		// the advisory stays compatible with older deliveries.
		var payload struct {
			RunID int64 `json:"run_id"`
		}
		if json.Unmarshal(message.Payload, &payload) == nil && payload.RunID > 0 {
			runIDs[message.FromActorID] = payload.RunID
		}
	}
	if len(workers) == 0 {
		return ""
	}

	const phase = "Lead Worker verification advisory"
	ctx, cancel := context.WithTimeout(c.ctx, 3*time.Second)
	defer cancel()
	ctx = verification.WithGitDiagnostic(ctx, github.SummarizeDiagnostic)
	records, err := c.config.Store.ListVerification(ctx, c.task.ID)
	if err != nil {
		return "\n\n" + github.SummarizeDiagnostic(phase+": "+err.Error())
	}

	var observations []workerVerificationObservation
	for _, record := range records {
		worker, _, ok := strings.Cut(record.RequestID, ":")
		ev := record.Evidence
		if ev.Source != verification.SourceWorker || !ok || !workers[worker] {
			continue
		}
		observation := workerVerificationObservation{
			RecordID: record.ID, WorkerID: worker, Identifier: ev.Identifier,
			Command: ev.Command, Scopes: ev.Scopes, Result: ev.Result,
			Binding: ev.Binding, Artifact: ev.ArtifactIndex, RunID: runIDs[worker],
		}
		if resolution := resolveManagedArtifact(ctx, c.config.LogRoot, c.task, ev.ArtifactIndex, worker); resolution.Status != "" {
			observation.ArtifactStatus = resolution.Status
			observation.ArtifactCause = resolution.Cause
		}
		observations = append(observations, observation)
	}
	if len(observations) == 0 {
		return ""
	}

	ws := c.config.Workspace
	head, err := (&Worktrees{}).Head(ctx, ws)
	var cause string
	switch {
	case err != nil:
		cause = github.SummarizeDiagnostic(phase + ": read Lead HEAD: " + err.Error())
	case digest == "":
		cause = phase + ": Lead Issue snapshot unavailable"
	}
	candidate := verification.Candidate{Commit: head, IssueDigest: digest}
	for i := range observations {
		item := &observations[i]
		if cause != "" {
			item.Applicability = "unknown"
			continue
		}
		binding := evaluateLocalBinding(ctx, ws.Dir, candidate, verification.Evidence{
			Source: verification.SourceWorker, Identifier: item.Identifier, Command: item.Command,
			Scopes: item.Scopes, Binding: item.Binding, ArtifactIndex: item.Artifact,
		})
		if binding.Status == verification.ValidLocal {
			item.Applicability = "matches_current_head"
		} else {
			item.Applicability = "unproven_on_current_head"
			item.Cause = github.SummarizeDiagnostic(binding.Cause)
		}
	}
	data, err := json.Marshal(struct {
		LeadHEAD    string                          `json:"lead_head,omitempty"`
		IssueDigest string                          `json:"issue_digest,omitempty"`
		Cause       string                          `json:"cause,omitempty"`
		Records     []workerVerificationObservation `json:"records"`
	}{head, digest, cause, observations})
	if err != nil {
		return "\n\n" + phase + ": encode verification records failed"
	}
	return "\n\n" + phase + " (JSON data):\n" + string(data) +
		"\nApplicability describes the current Lead HEAD and Issue snapshot. Recheck the binding after cherry-pick before reusing an execution.\n"
}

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
	// A managed artifact reference must name this task, this Worker and
	// the exact recording turn; anything else is bound elsewhere and must
	// not be reusable as this record's evidence entry.
	if ref, managed := runlog.ParseArtifactRef(entry.ArtifactIndex); managed {
		if ref.TaskID != c.task.ID || ref.WorkerID != actor.ID || rt.turn == nil || ref.TurnID != rt.turn.ID {
			return 0, errors.New("verification artifact reference does not match this task, Worker and recording turn")
		}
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
