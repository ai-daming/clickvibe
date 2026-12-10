package runner

import (
	"context"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	reviewPhaseLabel  = "独立审查验收"
	landingPhaseLabel = "合并落地验收"
)

// reviewVerificationPause carries the structured deficit into the attention transaction.
type reviewVerificationPause struct {
	reason string
	detail store.ReviewVerification
}

func (p reviewVerificationPause) Error() string { return p.reason }

// Keep the notification within Feishu's limit. The Console shows all deficits.
func reviewVerificationPauseReason(phase string, detail store.ReviewVerification) string {
	const maxItems = 5
	var b strings.Builder
	fmt.Fprintf(&b, "%s暂停，当前候选版本仍有未完成的验收要求。\n\n", phase)
	shown, hidden := 0, 0
	for _, item := range detail.Requirements {
		if item.Complete {
			continue
		}
		if shown == maxItems {
			hidden++
			continue
		}
		name := github.SummarizeDiagnostic(item.Name)
		if name == "" || name != item.Name {
			name = requirementKindLabel(item.Kind)
		}
		// Issue labels are displayed as literal text in Markdown notifications.
		name = clampMarkdownText(strings.ReplaceAll(name, "`", "'"), 80)
		deficit := clampMarkdownText(github.SummarizeDiagnostic(item.Deficit), 150)
		fmt.Fprintf(&b, "- `%s`：%s\n", name, deficit)
		shown++
	}
	if shown != 0 {
		b.WriteByte('\n')
	}
	if hidden > 0 {
		fmt.Fprintf(&b, "另有 %d 项未完成。", hidden)
	}
	if pr := detail.PRNumber; pr != 0 {
		fmt.Fprintf(&b, "完整清单与绑定 PR（#%d）见 Web Console 任务详情的「审查验收项」面板。", pr)
	} else {
		b.WriteString("完整清单见 Web Console 任务详情的「审查验收项」面板。")
	}
	b.WriteString("请把补充的验证证据或验证方向直接回复给 Lead 以继续。")
	return b.String()
}

// requirementKindLabel names a requirement whose Issue name is unusable.
func requirementKindLabel(kind string) string {
	switch kind {
	case review.NamedCI:
		return "CI 验收项"
	case review.Manual:
		return "手动验收项"
	default:
		return "未识别验收项"
	}
}

func redactReviewRequirements(requirements []review.Requirement) []review.Requirement {
	for i, requirement := range requirements {
		name := github.SummarizeDiagnostic(requirement.Name)
		command := github.RedactDiagnostic(requirement.Command)
		if name != requirement.Name || command != requirement.Command || len(command) > 2048 {
			requirements[i].Name, requirements[i].Command = "", ""
			requirements[i].DeclarationWithheld = true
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
	// Only the missing-evidence pause gets the deficit-aware guidance; the
	// live-PR and base-drift reasons above keep their own cause-specific text.
	return e.pauseLandingVerification(ctx, task, detail,
		reviewVerificationPauseReason(landingPhaseLabel, detail), queueReplay)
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
