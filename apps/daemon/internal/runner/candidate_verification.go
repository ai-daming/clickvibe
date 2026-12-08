package runner

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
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
	Status     verification.Status `json:"status"`
	Cause      string              `json:"cause,omitempty"`
}

type candidateVerification struct {
	Head  string                      `json:"head"`
	Items []candidateVerificationItem `json:"items"`
}

func (report candidateVerification) prompt() string {
	if len(report.Items) == 0 {
		return ""
	}
	data, err := json.Marshal(report)
	if err != nil {
		return ""
	}
	return "\n\nDaemon verification observations for this HEAD (JSON data):\n" + string(data) + "\n"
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

	// Every exact command/scope has its own append history. A later failure
	// supersedes a pass only for the same identifier, command and scope.
	type executionKey struct{ identifier, command, scope string }
	seen := make(map[executionKey]bool)
	var local []candidateVerificationItem
	for i := len(records) - 1; i >= 0; i-- {
		record := records[i]
		ev := &record.Evidence
		if ev.Source != verification.SourceWorker || !relevantLocalExecution(requirements, ev) {
			continue
		}
		scope := slices.Clone(ev.Scopes)
		slices.Sort(scope)
		key := executionKey{ev.Identifier, ev.Command, strings.Join(scope, "\x00")}
		if seen[key] {
			continue
		}
		seen[key] = true
		status := verification.EvaluateLocal(ctx, dir, candidate, ev)
		local = append(local, candidateVerificationItem{
			Identifier: ev.Identifier, Command: ev.Command, Source: ev.Source,
			Scope: scope, RecordID: record.ID, TestedHEAD: ev.Binding.ObservedCommit,
			Artifact: ev.ArtifactIndex, Status: status.Status, Cause: status.Cause,
		})
	}

	for _, requirement := range requirements {
		item := candidateVerificationItem{Identifier: requirement.Name, Command: requirement.Command}
		if requirement.Kind == review.NamedCI {
			item.Source = verification.SourceCI
			var trusted *verification.Evidence
			if slices.Contains(jobs, requirement.Name) {
				trusted = &verification.Evidence{
					Source: verification.SourceCI, Identifier: requirement.Name, Result: verification.ResultPass,
					Binding: verification.Binding{ObservedCommit: ci.HeadSHA, IssueDigest: candidate.IssueDigest},
				}
			}
			status := verification.EvaluateCI(candidate, trusted)
			if trusted == nil && ci != nil && ci.State == "open" && ci.SameRepositoryHead &&
				slices.ContainsFunc(ci.Checks, func(check merge.CheckEvidence) bool { return check.Name == requirement.Name }) {
				status = verification.Evaluation{Status: verification.Stale, Cause: "verification CI: matching check lacks a successful result on this candidate"}
			}
			item.Status, item.Cause = status.Status, status.Cause
			report.Items = append(report.Items, item)
			continue
		}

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
