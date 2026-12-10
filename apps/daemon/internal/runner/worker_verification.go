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
	// RunID is present only when a managed artifact reference bound to
	// this task and Worker names the record's producing run; a record
	// naming another task's entry is likewise unlabeled. The ledger cannot
	// attribute an unbound record to any run, so it stays unlabeled on
	// every delivery — the advisory's delivered pairs are context, not
	// attribution. Zero (absent) also covers events predating the field.
	RunID int64 `json:"run_id,omitempty"`
	// ArtifactStatus resolves a managed artifact reference at wake time:
	// ok, missing or invalid. Legacy artifact_index strings stay opaque and
	// carry no status. A missing or invalid entry is never proof.
	ArtifactStatus string `json:"artifact_status,omitempty"`
	ArtifactCause  string `json:"artifact_cause,omitempty"`
}

// workerVerificationAdvisory is one delivery's collected verification
// observations. Collection stays separate from rendering so the dispatch can
// take the whole wake's recovery decision — including a classified root
// failure first encountered resolving a legacy event's bound record — before
// any prose is chosen.
type workerVerificationAdvisory struct {
	records       []workerVerificationObservation
	runs          []workerRunRef
	runsTruncated bool
	head          string
	digest        string
	cause         string
	// present reports whether this delivery carries Worker result events at
	// all: without them no records are read and no section renders.
	present bool
	// failure carries the bounded single-line ledger read cause when the
	// verification ledger itself could not be read; the wake renders it
	// instead of the observations.
	failure string
	// rootUnavailable reports that one of this delivery's applicable record
	// resolutions observed the classified root failure — including legacy
	// events without a run_id, whose records are the only evidence read.
	rootUnavailable bool
}

// workerVerificationWake is the self-contained rendering of one delivery's
// verification advisory: collection followed by rendering with the root
// decision those observations themselves carry.
func (c *TaskController) workerVerificationWake(messages []store.ActorMessage, digest string) string {
	advisory := c.collectWorkerVerificationWake(messages, digest)
	return advisory.render(advisory.rootUnavailable)
}

// collectWorkerVerificationWake provides execution history for completed,
// failed and stalled Workers in this delivery. Read it at dispatch so a
// pending event still has its evidence after controller adoption.
func (c *TaskController) collectWorkerVerificationWake(messages []store.ActorMessage, digest string) workerVerificationAdvisory {
	advisory := workerVerificationAdvisory{}
	runs, runsTruncated := deliveredWorkerRuns(messages)
	workers := make(map[string]bool, len(runs))
	for _, run := range runs {
		workers[run.WorkerID] = true
	}
	// A Worker result event without a run_id still surfaces that Worker's
	// records; the delivered pairs above stay the advisory's run context.
	for _, message := range messages {
		if message.FromActorID != "" {
			switch message.Kind {
			case "worker_finished", "worker_failed", "worker_stalled":
				workers[message.FromActorID] = true
			}
		}
	}
	if len(workers) == 0 {
		return advisory
	}
	advisory.present = true
	advisory.runs, advisory.runsTruncated = runs, runsTruncated
	// runLabel resolves the exact run a record belongs to. Only a managed
	// artifact reference bound to this task and Worker names its producing
	// run authoritatively — including a run that is not part of this
	// delivery. The ledger cannot attribute an unbound record to any run,
	// so it stays unlabeled even on a single-event delivery: the delivered
	// pairs above are advisory context, never a proof of association.
	runLabel := func(worker string, artifactIndex string) int64 {
		if ref, ok := runlog.ParseArtifactRef(artifactIndex); ok &&
			ref.TaskID == c.task.ID && ref.WorkerID == worker && ref.TurnID > 0 {
			return ref.TurnID
		}
		return 0
	}

	const phase = "Lead Worker verification advisory"
	ctx, cancel := context.WithTimeout(c.ctx, 3*time.Second)
	defer cancel()
	ctx = verification.WithGitDiagnostic(ctx, github.SummarizeDiagnostic)
	records, err := c.config.Store.ListVerification(ctx, c.task.ID)
	if err != nil {
		advisory.failure = github.SummarizeDiagnostic(phase + ": " + err.Error())
		return advisory
	}

	for _, record := range records {
		worker, _, ok := strings.Cut(record.RequestID, ":")
		ev := record.Evidence
		if ev.Source != verification.SourceWorker || !ok || !workers[worker] {
			continue
		}
		observation := workerVerificationObservation{
			RecordID: record.ID, WorkerID: worker, Identifier: ev.Identifier,
			Command: ev.Command, Scopes: ev.Scopes, Result: ev.Result,
			Binding: ev.Binding, Artifact: displayArtifactReference(ev.ArtifactIndex), RunID: runLabel(worker, ev.ArtifactIndex),
		}
		if resolution := resolveVerificationArtifact(ctx, c.config.LogRoot, c.task, ev.ArtifactIndex, worker); resolution.Status != "" {
			observation.ArtifactStatus = resolution.Status
			observation.ArtifactCause = resolution.Cause
			// A root failure encountered while resolving any applicable
			// record — including one delivered by a legacy event without a
			// run_id — joins the shared handoff decision.
			advisory.rootUnavailable = advisory.rootUnavailable || resolution.rootUnavailable
		}
		advisory.records = append(advisory.records, observation)
	}
	if len(advisory.records) == 0 {
		advisory.present = false
		return advisory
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
	advisory.head, advisory.digest, advisory.cause = head, digest, cause
	candidate := verification.Candidate{Commit: head, IssueDigest: digest}
	for i := range advisory.records {
		item := &advisory.records[i]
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
	return advisory
}

// render turns the collected observations into the wake section: machine-
// readable evidence and binding in one JSON payload, the binding/reuse
// contract in one prose tail. rootUnavailable is the shared handoff decision:
// while it stands, the reuse contract is qualified so no managed proof is
// blessed from this wake even where an observation above resolved ok — exact
// per-read metadata stays untouched, and the tail itself directs no reads and
// no reruns.
func (a workerVerificationAdvisory) render(rootUnavailable bool) string {
	if !a.present {
		return ""
	}
	if a.failure != "" {
		return "\n\n" + a.failure
	}
	const phase = "Lead Worker verification advisory"
	data, err := json.Marshal(struct {
		LeadHEAD    string `json:"lead_head,omitempty"`
		IssueDigest string `json:"issue_digest,omitempty"`
		Cause       string `json:"cause,omitempty"`
		// Runs lists this delivery's exact (worker, run) pairs so a record
		// without a per-record run label can still be paired with its run
		// evidence by the Lead.
		Runs          []workerRunRef                  `json:"runs,omitempty"`
		RunsTruncated bool                            `json:"runs_truncated,omitempty"`
		Records       []workerVerificationObservation `json:"records"`
	}{a.head, a.digest, a.cause, a.runs, a.runsTruncated, a.records})
	if err != nil {
		return "\n\n" + phase + ": encode verification records failed"
	}
	tail := "\nApplicability describes the current Lead HEAD and Issue snapshot. Recheck the binding after cherry-pick before reusing an execution. " +
		"An execution is reusable proof when applicability is matches_current_head and the recorded result is a pass: " +
		"a managed reference additionally needs artifact_status ok; a legacy or absent artifact_index keeps its recorded binding and pass result, " +
		"while a missing, invalid or malformed managed entry stays unproven even when bound to the current HEAD."
	if rootUnavailable {
		tail += " While the log root is unavailable, managed references resolve to evidence only once it is back: keep their proof unproven even " +
			"where an observation above resolved ok, and recheck after the root is restored."
	}
	return "\n\n" + phase + " (JSON data):\n" + string(data) + tail + "\n"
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

// malformedArtifactReference classifies an artifact_index value that
// carries the current managed reference prefix but does not parse as a
// well-formed managed reference — for example a truncated reference with
// its final filename omitted. Legacy opaque values and empty values are
// never malformed: they keep the historical opaque semantics.
func malformedArtifactReference(reference string) bool {
	if !strings.HasPrefix(reference, runlog.ArtifactRefPrefix) {
		return false
	}
	_, ok := runlog.ParseArtifactRef(reference)
	return !ok
}

// displayArtifactReference renders an artifact_index for Lead-visible
// surfaces. A malformed current-prefix reference may carry worker-supplied
// text, so it is shown redacted; a clean malformed reference keeps its
// exact shape for location, and legacy opaque values and well-formed
// references are displayed unchanged.
func displayArtifactReference(reference string) string {
	if malformedArtifactReference(reference) {
		return github.RedactDiagnostic(reference)
	}
	return reference
}

// resolveVerificationArtifact resolves one verification record's managed
// artifact entry for the Lead wake and candidate observation. A persisted
// current-prefix reference that does not parse is malformed evidence, never
// opaque: it resolves as invalid with a bounded single-line redacted cause
// so it can never act as proof. Legacy opaque and empty values keep the
// historical no-status semantics, and well-formed references resolve
// exactly as resolveManagedArtifact does.
func resolveVerificationArtifact(ctx context.Context, logRoot string, task store.Task, reference, workerID string) managedArtifactResolution {
	if resolution := resolveManagedArtifact(ctx, logRoot, task, reference, workerID); resolution.Status != "" {
		return resolution
	}
	if malformedArtifactReference(reference) {
		return managedArtifactResolution{Status: runlog.ArtifactStatusInvalid,
			Cause: summarizeArtifactCause("managed artifact reference is malformed and names no retained entry: " + reference)}
	}
	return managedArtifactResolution{}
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
	// A managed artifact reference must be well formed and name this
	// task, this Worker and the exact recording turn; a malformed
	// current-prefix reference is rejected input and must not be
	// persisted or replayed, and anything bound elsewhere must not be
	// reusable as this record's evidence entry.
	if ref, managed := runlog.ParseArtifactRef(entry.ArtifactIndex); managed {
		if ref.TaskID != c.task.ID || ref.WorkerID != actor.ID || rt.turn == nil || ref.TurnID != rt.turn.ID {
			return 0, errors.New("verification artifact reference does not match this task, Worker and recording turn")
		}
	} else if malformedArtifactReference(entry.ArtifactIndex) {
		return 0, errors.New("verification artifact reference is malformed and names no retained entry: retain the artifact in this turn with cv-worker artifact-put --path PATH --name NAME and record the exact managed reference it prints")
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
