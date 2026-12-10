package runner

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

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

	// rootUnavailable mirrors runlog's classified root failure
	// (runlog.ErrArtifactRootUnavailable) for this resolution: the log root
	// was not configured or could not be opened at all, so the entry stays
	// missing and no listing of the same root can help. It never serializes;
	// it feeds the shared handoff recovery decision so no wake section can
	// direct a read, listing or rerun against the same unreachable root.
	rootUnavailable bool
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
		if resolution.RootUnavailable {
			// A root that is not configured or cannot be opened keeps the
			// evidence missing but stays distinguishable from an ordinary
			// missing entry: the advisory carries the actual bounded redacted
			// root cause with the exact reference so no consumer is sent to
			// list or retry against the same unavailable root. The typed
			// classification rides along for the shared handoff decision.
			return managedArtifactResolution{Status: runlog.ArtifactStatusMissing, rootUnavailable: true,
				Cause: summarizeArtifactCause(resolution.Cause + "; evidence stays missing until the log root is available: " + reference)}
		}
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

// The wake enumerates retained artifacts per delivered exact run so a
// successfully retained artifact with no verification record — an
// interrupted Worker, a dirty worktree, a raw diagnostic — stays discoverable
// from the completion/failure handoff. Discovery is directory metadata only:
// never content, never other turns than the delivered (worker, run) pairs,
// and never a path supplied by a model. Entries beyond the bounded first
// page stay reachable through the exact-run, task-authenticated listing.
const (
	// maxWorkerArtifactWakeRuns bounds how many delivered runs get an
	// artifact page in one wake.
	maxWorkerArtifactWakeRuns = 8
	// workerArtifactWakePage bounds each run's first artifact page.
	workerArtifactWakePage = 4
)

type workerArtifactEntry struct {
	Reference string `json:"reference"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	// Status is ok, missing or invalid. A missing, unreadable or
	// size-mismatched entry is unproven evidence, never proof.
	Status string `json:"status,omitempty"`
	Cause  string `json:"cause,omitempty"`
}

type workerRunArtifacts struct {
	WorkerID  string                `json:"worker_id"`
	RunID     int64                 `json:"run_id"`
	Artifacts []workerArtifactEntry `json:"artifacts,omitempty"`
	// Truncated reports entries beyond the bounded first page; list them
	// exactly with cv-worker artifacts WORKER_ID --run-id RUN_ID.
	Truncated bool   `json:"truncated,omitempty"`
	Cause     string `json:"cause,omitempty"`

	// rootUnavailable reports that this run's discovery or one of its entry
	// resolutions failed with the classified unavailable-root condition; it
	// never serializes and only steers the wake guidance toward the recovery
	// for the root itself.
	rootUnavailable bool
}

type workerArtifactWakeData struct {
	// Cause names a discovery failure once, bounded and redacted; the
	// exact references from the result payloads and verification records
	// stay readable without discovery.
	Cause         string               `json:"cause,omitempty"`
	RunsTruncated bool                 `json:"runs_truncated,omitempty"`
	RunArtifacts  []workerRunArtifacts `json:"run_artifacts,omitempty"`
}

const workerArtifactWakeGuidance = "Retained artifacts are advisory references, not verification results: an artifact never proves an execution by itself. " +
	"Read evidence by exact reference with cv-worker artifact-get --ref REF --offset BYTES --length BYTES (bounded reads, at most 64 KiB per request). " +
	"List entries beyond a truncated page with cv-worker artifacts WORKER_ID --run-id RUN_ID. " +
	"A missing, unreadable or size-mismatched entry stays unproven: rerun the execution in a fresh Worker turn on the current candidate to re-retain it, " +
	"or keep the evidence missing when a rerun is blocked."

// workerArtifactWakeRootUnavailableGuidance replaces the read, paging and
// rerun guidance whenever the classified root failure was encountered: a
// read, listing or rerun against the same unreachable root cannot succeed,
// so the wake renders only the recovery for the root itself — restoring it
// along its configuration or access path — or keeping the evidence missing
// until then.
const workerArtifactWakeRootUnavailableGuidance = "The task log root is unreachable: no artifact read, listing or rerun against it can succeed. " +
	"Retained references in the result payloads and verification records stay readable as text but resolve to evidence only once the root is back. " +
	"Restore the log root along its configuration or access path with the daemon owner, or keep the evidence missing until it is available."

// workerArtifactWakeGuidanceFor selects the advisory tail: the normal
// read/page/rerun guidance while the log root is reachable, and only the
// recovery for the root itself once the classified root failure appeared.
func workerArtifactWakeGuidanceFor(rootUnavailable bool) string {
	if rootUnavailable {
		return workerArtifactWakeRootUnavailableGuidance
	}
	return workerArtifactWakeGuidance
}

// workerArtifactObservations is one delivery's collected retained-artifact
// observations. Collection stays separate from rendering so the dispatch can
// take the whole wake's recovery decision from every applicable sub-read
// before any prose is chosen.
type workerArtifactObservations struct {
	workerArtifactWakeData
	// present reports whether this delivery carries exact (worker, run)
	// pairs at all: without them no discovery runs and no section renders.
	present bool
	// rootUnavailable reports that this delivery's applicable discovery or
	// entry resolution observed the classified root failure.
	rootUnavailable bool
}

// workerArtifactWake is the self-contained rendering of one delivery's
// retained-artifact observations: collection followed by rendering with the
// root decision those observations themselves carry.
func (c *TaskController) workerArtifactWake(messages []store.ActorMessage) string {
	observations := c.collectWorkerArtifactWake(messages)
	return observations.render(observations.rootUnavailable)
}

// collectWorkerArtifactWake lists, for each delivered exact run of this
// batch, the bounded first page of its retained managed artifacts together
// with their consumption-time status. Collection only: the classification
// rides the typed page and resolution results, and the caller renders once
// the whole wake's recovery decision is taken.
func (c *TaskController) collectWorkerArtifactWake(messages []store.ActorMessage) workerArtifactObservations {
	observations := workerArtifactObservations{}
	runs, truncated := deliveredWorkerRuns(messages)
	if len(runs) == 0 {
		return observations
	}
	observations.present = true
	if len(runs) > maxWorkerArtifactWakeRuns {
		runs, truncated = runs[:maxWorkerArtifactWakeRuns], true
	}
	observations.RunsTruncated = truncated
	if c.config.LogRoot == "" {
		// A log root that is not configured cannot serve any read: the wake
		// offers only the recovery along its configuration path and keeping
		// the evidence missing, never a read of the same missing root.
		observations.rootUnavailable = true
		observations.Cause = summarizeArtifactCause("managed artifact discovery is unavailable: log root is not configured; " +
			"restore the log root configuration with the daemon owner, or keep the evidence missing until it is available")
		return observations
	}
	ctx, cancel := context.WithTimeout(c.ctx, 3*time.Second)
	defer cancel()
	for _, run := range runs {
		page := c.runArtifactPage(ctx, run)
		observations.rootUnavailable = observations.rootUnavailable || page.rootUnavailable
		observations.RunArtifacts = append(observations.RunArtifacts, page)
	}
	return observations
}

// render turns the collected observations into the wake section. The
// guidance tail follows the shared handoff decision, so the section can never
// reintroduce a read, listing or rerun that another sub-read already ruled
// out.
func (o workerArtifactObservations) render(rootUnavailable bool) string {
	if !o.present {
		return ""
	}
	data, err := json.Marshal(o.workerArtifactWakeData)
	if err != nil {
		return "\n\nLead Worker retained artifacts: encode retained artifact references failed"
	}
	return "\n\nLead Worker retained artifacts (JSON data):\n" + string(data) + "\n" + workerArtifactWakeGuidanceFor(rootUnavailable)
}

// runArtifactPage resolves one delivered run's bounded artifact page. A
// listing failure degrades to a bounded redacted cause for that run only:
// the other delivered runs keep their pages.
func (c *TaskController) runArtifactPage(ctx context.Context, run workerRunRef) workerRunArtifacts {
	refs, more, err := runlog.ListArtifacts(c.config.LogRoot, c.task, run.WorkerID, run.RunID, 0, workerArtifactWakePage)
	if err != nil {
		failure := "managed artifact discovery failed: " + err.Error() +
			"; list exactly with cv-worker artifacts " + run.WorkerID + " --run-id " + strconv.FormatInt(run.RunID, 10)
		page := workerRunArtifacts{WorkerID: run.WorkerID, RunID: run.RunID}
		var rootErr *runlog.ArtifactRootError
		if errors.As(err, &rootErr) {
			// The same classified root failure as the direct reads: the wake
			// names the actual bounded redacted root cause and never directs
			// the Lead to list the same unavailable root — only restoring
			// access can still help, until then the evidence stays missing.
			page.rootUnavailable = true
			failure = "managed artifact discovery failed: " + rootErr.Detail +
				"; restore the log root with its owner, or keep the evidence missing until it is available"
		}
		page.Cause = summarizeArtifactCause(failure)
		return page
	}
	page := workerRunArtifacts{WorkerID: run.WorkerID, RunID: run.RunID, Truncated: more}
	for _, ref := range refs {
		reference := ref.String()
		status := resolveManagedArtifact(ctx, c.config.LogRoot, c.task, reference, run.WorkerID)
		// A root that closed between listing and an entry resolution carries
		// the same classified root failure as the listing itself: the page
		// stays part of the shared wake decision either way.
		page.rootUnavailable = page.rootUnavailable || status.rootUnavailable
		page.Artifacts = append(page.Artifacts, workerArtifactEntry{
			Reference: reference, Name: ref.Name, Size: ref.Size,
			Status: status.Status, Cause: status.Cause,
		})
	}
	return page
}
