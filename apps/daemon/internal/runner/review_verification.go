package runner

import (
	"context"
	"fmt"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const reviewVerificationPrompt = "Independent review: candidate verification evidence is incomplete. Review the outstanding items and reply to the Lead to arrange verification."

type reviewVerificationPause struct{ detail store.ReviewVerification }

func (p reviewVerificationPause) Error() string { return reviewVerificationPrompt }

func redactReviewRequirements(requirements []review.Requirement) []review.Requirement {
	for i, requirement := range requirements {
		name := github.SummarizeDiagnostic(requirement.Name)
		command := github.RedactDiagnostic(requirement.Command)
		if name != requirement.Name || command != requirement.Command || len(command) > 2048 {
			requirements[i].Name, requirements[i].Command = "", ""
		}
		requirements[i].Description = github.SummarizeDiagnostic(requirement.Description)
	}
	return requirements
}

func (e *Engine) verifyLandingEvidence(ctx context.Context, task *store.Task, repo config.Repo,
	pr merge.PullRequest, requirements []review.Requirement, queueBase string, queueReplay bool,
) (bool, error) {
	binding := store.ReviewBinding{PRNumber: task.PRNumber, CandidateSHA: task.ReviewedSHA,
		BaseSHA: task.ReviewedBaseSHA, BaseBranch: repo.BaseBranch, IssueDigest: task.ReviewedIssueDigest}
	var evidence []review.ManualEvidence
	human := task.ReviewReport == "" && task.ReviewedIssueDigest != ""
	if human {
		result, err := e.Store.LatestHumanReview(ctx, task.ID)
		if err != nil {
			return false, err
		}
		if result == nil || !result.Accepted || result.ReviewBinding != binding {
			return false, fmt.Errorf("merge review evidence: current candidate requires a recorded independent verdict")
		}
		evidence = result.Evidence
	} else if len(requirements) != 0 {
		if verdict, err := review.Parse(task.ReviewReport); err == nil && verdict.Decision == review.Approve &&
			verdict.Baseline == task.ReviewedSHA {
			evidence = verdict.ManualEvidence
		}
	}
	if len(requirements) == 0 && !human {
		return true, nil
	}
	// The locked merge guard already pins the reviewed head. When evidence
	// was read separately for approval or queue verification, a stale open
	// snapshot can converge against the same proved remote candidate.
	if pr.HeadSHA != task.ReviewedSHA && pr.State == "open" && pr.SameRepositoryHead &&
		matchesTaskPRBranches(task, repo, pr) && pr.BaseSHA == task.ReviewedBaseSHA {
		var err error
		pr, err = e.convergeOpenPR(ctx, task, repo, pr, task.ReviewedSHA, false, e.GitHub.GetPR)
		if err != nil {
			return false, fmt.Errorf("merge review evidence: %w", err)
		}
	}
	status := review.EvaluateRequirements(redactReviewRequirements(requirements), task.ReviewedSHA, pr.HeadSHA,
		pr.SuccessfulJobs(), evidence)
	detail := store.ReviewVerification{ReviewBinding: binding, Requirements: status}
	if !matchesTaskPR(task, repo, pr, task.ReviewedSHA) || pr.State != "open" {
		return e.pauseLandingVerification(ctx, task, detail,
			"Merge review evidence: the live PR changed. Reply to the Lead to verify the current candidate.", queueReplay)
	}
	if (queueBase != "" && queueBase != task.ReviewedBaseSHA) || pr.BaseSHA != task.ReviewedBaseSHA {
		return e.pauseLandingVerification(ctx, task, detail,
			"Merge review evidence: the snapshot base differs from the reviewed baseline. Reply to the Lead to verify the target base and candidate.", queueReplay)
	}
	if review.RequirementsComplete(status) {
		return true, nil
	}
	return e.pauseLandingVerification(ctx, task, detail,
		"Merge review evidence: candidate verification evidence is incomplete. Reply to the Lead to arrange verification.", queueReplay)
}

func (e *Engine) pauseLandingVerification(ctx context.Context, task *store.Task, detail store.ReviewVerification, reason string, queueReplay bool) (bool, error) {
	if queueReplay || task.PendingEffect != "" {
		return false, fmt.Errorf("merge review evidence: verification is incomplete for the recorded merge intent")
	}

	var current store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		var err error
		current, err = tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.Revision != task.Revision || current.PendingEffect != "" {
			return store.ErrConflict
		}
		current.State, current.ResumeState = store.NeedsInput, store.Reviewing
		current.ReviewedSHA, current.ApprovedSHA = "", ""
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		return tx.NewReviewVerificationAttention(current, reason, detail)
	})
	if err == nil {
		*task = current
	}
	return false, err
}
