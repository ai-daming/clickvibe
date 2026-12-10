package runner

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Managed artifact references resolve only at consumption time, only for
// the evidence entry being surfaced, and never by reading content: the
// whole check is the entry's existence, file type and recorded size. A
// missing, unreadable, or identity-mismatched entry is reported as missing
// evidence with its concrete entry and binding so it can never act as
// eligible proof of an execution.

type managedArtifactResolution struct {
	// Status is runlog.ArtifactStatusOK/Missing/Invalid; empty means the
	// artifact_index is not a managed reference (legacy or opaque) and the
	// record keeps its historical semantics.
	Status string `json:"artifact_status,omitempty"`
	Cause  string `json:"artifact_cause,omitempty"`
}

// resolveManagedArtifact checks the managed entry of one evidence record.
// workerID is the authenticated worker the record belongs to; a reference
// naming another worker (or another task) is bound elsewhere and must not
// be reused as this record's proof.
func resolveManagedArtifact(ctx context.Context, logRoot string, task store.Task, reference, workerID string) managedArtifactResolution {
	ref, ok := runlog.ParseArtifactRef(reference)
	if !ok {
		return managedArtifactResolution{}
	}
	if ref.TaskID != task.ID {
		return managedArtifactResolution{Status: runlog.ArtifactStatusInvalid,
			Cause: summarizeArtifactCause("managed artifact reference belongs to another task: " + reference)}
	}
	if ref.WorkerID != workerID {
		return managedArtifactResolution{Status: runlog.ArtifactStatusInvalid,
			Cause: summarizeArtifactCause("managed artifact reference is bound to another worker and is not reusable for this record: " + reference)}
	}
	resolution := runlog.ResolveArtifact(logRoot, task, ref)
	switch resolution.Status {
	case runlog.ArtifactStatusOK:
		return managedArtifactResolution{Status: runlog.ArtifactStatusOK}
	case runlog.ArtifactStatusMissing:
		return managedArtifactResolution{Status: runlog.ArtifactStatusMissing,
			Cause: summarizeArtifactCause("managed artifact entry is missing: " + reference)}
	default:
		return managedArtifactResolution{Status: runlog.ArtifactStatusInvalid,
			Cause: summarizeArtifactCause(resolution.Cause + ": " + reference)}
	}
}

// summarizeArtifactCause keeps the failure cause a single redacted bounded
// line for Lead-visible advisories and reviewer prompts.
func summarizeArtifactCause(cause string) string {
	return github.SummarizeDiagnostic(cause)
}
