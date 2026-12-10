package runner

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
)

type candidateVerificationItem struct {
	Identifier string              `json:"identifier"`
	Command    string              `json:"command,omitempty"`
	Source     verification.Source `json:"source,omitempty"`
	Scope      []string            `json:"scope,omitempty"`
	RecordID   int64               `json:"record_id,omitempty"`
	TestedHEAD string              `json:"tested_head,omitempty"`
	Artifact   string              `json:"artifact_index,omitempty"`
	// ArtifactStatus resolves the managed entry of this record at
	// consumption: ok, missing or invalid. Legacy artifact_index values
	// stay opaque and carry no status. A missing or invalid entry keeps
	// the record from acting as eligible proof.
	ArtifactStatus string `json:"artifact_status,omitempty"`
	ArtifactCause  string `json:"artifact_cause,omitempty"`
	// ArtifactRootUnavailable mirrors runlog's classified root failure for
	// this record's managed entry: the resolution could not reach the log
	// scope at all, so the entry stays missing until the root is restored
	// and no listing of the same root can help. Absent for ordinary entry
	// failures, which stay recoverable by exact-run listing.
	ArtifactRootUnavailable bool                `json:"artifact_root_unavailable,omitempty"`
	Status                  verification.Status `json:"status"`
	Cause                   string              `json:"cause,omitempty"`
}

type candidateVerification struct {
	Head  string                      `json:"head"`
	Items []candidateVerificationItem `json:"items"`
}

// workerArtifactRootRecovery is the one shared managed-evidence recovery
// sentence, reused wherever a delivered message must act on the typed
// root-unavailable condition (Lead handoff guidance, Reviewer observations).
// It never conflicts with the unrelated authorized frozen Git or CI gate
// instructions: those keep their own prompt sections.
const workerArtifactRootRecovery = "The log root was unreachable while resolving the managed evidence above: restore the log root along its configuration or access path " +
	"with the daemon owner, or keep that evidence missing until it is available."

func (report candidateVerification) prompt() string {
	if len(report.Items) == 0 {
		return ""
	}
	data, err := json.Marshal(report)
	if err != nil {
		return ""
	}
	prompt := "\n\nDaemon verification observations for this HEAD (JSON data):\n" + string(data) + "\n"
	for _, item := range report.Items {
		if item.ArtifactRootUnavailable {
			// The typed root condition was observed while composing this
			// dispatch: name the explicit recovery once, beside the exact
			// per-item metadata that stays untouched.
			return prompt + workerArtifactRootRecovery + "\n"
		}
	}
	return prompt
}

// A recorded failure can still be applicable to a candidate. Evaluate the
// binding separately so the caller can decide which run supersedes another.
func evaluateLocalBinding(ctx context.Context, dir string, candidate verification.Candidate, evidence verification.Evidence) verification.Evaluation {
	evidence.Result = verification.ResultPass
	return verification.EvaluateLocal(ctx, dir, candidate, &evidence)
}

// observeCandidateVerification uses the Issue and PR observations the caller
// already owns. A nil CI snapshot leaves named CI requirements unproven.
func (e *Engine) observeCandidateVerification(ctx context.Context, taskID, dir string,
	candidate verification.Candidate, requirements []review.Requirement, ci *merge.PullRequest,
) candidateVerification {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ctx = verification.WithGitDiagnostic(ctx, github.SummarizeDiagnostic)
	report := candidateVerification{Head: candidate.Commit}
	records, err := e.Store.ListVerification(ctx, taskID)
	if err != nil {
		report.Items = append(report.Items, candidateVerificationItem{
			Source: verification.SourceWorker, Status: verification.Missing,
			Cause: "verification freeze: " + err.Error(),
		})
	}
	var jobs []string
	if ci != nil && ci.State == "open" && ci.SameRepositoryHead && ci.HeadSHA == candidate.Commit {
		jobs = ci.SuccessfulJobs()
	}

	// Keep the newest run bound to this candidate for each execution. If
	// none is bound, retain the newest record to explain why the execution
	// is stale. Supersession follows the matching execution and candidate
	// binding alone and never artifact availability: a lost artifact is
	// reported as missing evidence on the newest bound record and can
	// never resurrect an older proof.
	type executionKey struct{ identifier, command, scope string }
	type selection struct {
		index int
		bound bool
	}
	selected := make(map[executionKey]selection)
	var local []candidateVerificationItem
	artifactTask, artifactTaskErr := e.Store.Task(ctx, taskID)
	for i := len(records) - 1; i >= 0; i-- {
		record := records[i]
		ev := &record.Evidence
		if ev.Source != verification.SourceWorker || !relevantLocalExecution(requirements, ev) {
			continue
		}
		scope := slices.Clone(ev.Scopes)
		slices.Sort(scope)
		key := executionKey{ev.Identifier, ev.Command, strings.Join(scope, "\x00")}
		previous, seen := selected[key]
		if previous.bound {
			continue
		}
		status := evaluateLocalBinding(ctx, dir, candidate, *ev)
		bound := status.Status == verification.ValidLocal
		workerID, _, _ := strings.Cut(record.RequestID, ":")
		item := candidateVerificationItem{
			Identifier: ev.Identifier, Command: ev.Command, Source: ev.Source,
			Scope: scope, RecordID: record.ID, TestedHEAD: ev.Binding.ObservedCommit,
			Artifact: displayArtifactReference(ev.ArtifactIndex), Status: status.Status, Cause: status.Cause,
		}
		if bound {
			// Resolve only the bound managed entry: a missing, unreadable or
			// identity-mismatched artifact entry degrades the reported proof
			// to MISSING with the concrete entry and binding, but never
			// demotes the record from superseding older runs. A recorded
			// failure keeps the failed result semantics; the entry status
			// stays alongside it.
			var resolution managedArtifactResolution
			if artifactTaskErr != nil {
				resolution = managedArtifactResolution{Status: runlog.ArtifactStatusMissing,
					Cause: summarizeArtifactCause("managed artifact log scope is unavailable: " + artifactTaskErr.Error())}
			} else {
				// A persisted current-prefix reference that does not parse is
				// malformed evidence: it degrades exactly like a lost entry
				// instead of acting as opaque proof.
				resolution = resolveVerificationArtifact(ctx, e.LogRoot, artifactTask, ev.ArtifactIndex, workerID)
			}
			if resolution.Status != "" {
				item.ArtifactStatus, item.ArtifactCause = resolution.Status, resolution.Cause
				item.ArtifactRootUnavailable = resolution.rootUnavailable
				if resolution.Status != runlog.ArtifactStatusOK {
					item.Status, item.Cause = verification.Missing, resolution.Cause
				}
			}
			if ev.Result == verification.ResultFail {
				item.Status, item.Cause = verification.Stale, "verification local: recorded execution failed"
			}
			// A candidate-bound record supersedes every older run of this
			// execution regardless of its artifact availability.
			if seen {
				local[previous.index] = item
				selected[key] = selection{previous.index, true}
			} else {
				selected[key] = selection{len(local), true}
				local = append(local, item)
			}
			continue
		}
		// A record bound elsewhere only explains staleness until a bound
		// record of the same execution appears.
		if seen {
			continue
		}
		selected[key] = selection{len(local), false}
		local = append(local, item)
	}
	slices.SortFunc(local, func(a, b candidateVerificationItem) int { return cmp.Compare(b.RecordID, a.RecordID) })

	for _, requirement := range requirements {
		if requirement.Kind == review.NamedCI {
			report.Items = append(report.Items, e.observeNamedCI(ctx, taskID, candidate, requirement.Name, ci, jobs))
			continue
		}

		item := candidateVerificationItem{Identifier: requirement.Name, Command: requirement.Command}
		matched := false
		for _, execution := range local {
			if requirement.Name == execution.Identifier && requirement.Command != "" && requirement.Command == execution.Command {
				report.Items = append(report.Items, execution)
				matched = true
			}
		}
		if matched {
			continue
		}
		item.Status, item.Cause = verification.Missing, "verification local: no execution matches the requirement name and command"
		if requirement.CommandFromEvidence {
			item.Cause = "verification local: free-text requirement needs independent confirmation of the command and coverage"
		}
		report.Items = append(report.Items, item)
	}
	// Legacy Issues and free-text checks can still use exact reported
	// executions as context. Free-text requirements themselves need review.
	for _, execution := range local {
		if len(requirements) == 0 || slices.ContainsFunc(requirements, func(requirement review.Requirement) bool {
			return requirement.CommandFromEvidence && requirement.Name == execution.Identifier
		}) {
			report.Items = append(report.Items, execution)
		}
	}
	return report
}

func relevantLocalExecution(requirements []review.Requirement, evidence *verification.Evidence) bool {
	return len(requirements) == 0 || slices.ContainsFunc(requirements, func(requirement review.Requirement) bool {
		return requirement.Kind == review.Manual && requirement.Name == evidence.Identifier &&
			(requirement.CommandFromEvidence || requirement.Command == evidence.Command)
	})
}

// observeNamedCI records only terminal observations from the already validated
// PR context. The current snapshot supplies the result on every evaluation.
func (e *Engine) observeNamedCI(ctx context.Context, taskID string, candidate verification.Candidate, name string,
	pr *merge.PullRequest, successfulJobs []string,
) candidateVerificationItem {
	item := candidateVerificationItem{Source: verification.SourceCI, Identifier: name,
		Status: verification.Missing, Cause: "verification CI: no CI evidence"}
	if pr == nil || pr.State != "open" || !pr.SameRepositoryHead || name == "" {
		return item
	}
	var checks []merge.CheckEvidence
	for _, check := range pr.Checks {
		if check.Name == name {
			checks = append(checks, check)
		}
	}
	if len(checks) == 0 {
		return item
	}
	item.Status, item.Cause = verification.Stale, "verification CI: matching check lacks a successful result on this candidate"
	if pr.HeadSHA != candidate.Commit {
		return item
	}

	result := verification.ResultPass
	if !slices.Contains(successfulJobs, name) {
		for _, check := range checks {
			if check.Conclusion == "" || (check.Status != "" && check.Status != "COMPLETED") {
				return item
			}
		}
		result = verification.ResultFail
	}
	evidence := verification.Evidence{Source: verification.SourceCI, Identifier: name, Result: result,
		Binding: verification.Binding{ObservedCommit: pr.HeadSHA, IssueDigest: candidate.IssueDigest}}
	if err := evidence.Validate(); err != nil {
		item.Cause = "verification CI: " + err.Error()
		return item
	}
	// GitHub's existing check projection has no run ID. Deduplicate
	// identical named observations, even if the snapshot reorders checks.
	slices.SortFunc(checks, func(a, b merge.CheckEvidence) int {
		return cmp.Or(cmp.Compare(a.Context, b.Context), cmp.Compare(a.Status, b.Status),
			cmp.Compare(a.State, b.State), cmp.Compare(a.Conclusion, b.Conclusion))
	})
	identity := struct {
		PRNumber int
		Evidence verification.Evidence
		Checks   []merge.CheckEvidence
	}{pr.Number, evidence, checks}
	payload, err := json.Marshal(identity)
	if err != nil {
		item.Status, item.Cause = verification.Missing, "verification CI ledger: observation encoding failed"
		return item
	}
	writeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	record, _, err := e.Store.AddVerification(writeCtx, taskID, fmt.Sprintf("ci:v1:%x", sha256.Sum256(payload)), evidence)
	if err != nil {
		item.Status = verification.Missing
		item.Cause = github.SummarizeDiagnostic("verification CI ledger: " + err.Error())
		return item
	}
	if record.Evidence.Binding.ObservedCommit != pr.HeadSHA || record.Evidence.Binding.IssueDigest != candidate.IssueDigest {
		item.Cause = "verification CI ledger: recorded candidate or Issue binding differs"
		return item
	}

	status := verification.EvaluateCI(candidate, &evidence)
	item.Status, item.Cause, item.RecordID, item.TestedHEAD = status.Status, status.Cause, record.ID, pr.HeadSHA
	return item
}
