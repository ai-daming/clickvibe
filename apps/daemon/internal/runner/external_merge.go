package runner

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// ObserveExternalMerge reads a recorded PR between two local lifecycle checks.
// The caller owns polling cadence, the read deadline and live execution tracking.
func (e *Engine) ObserveExternalMerge(ctx context.Context, task store.Task) error {
	repo, err := e.ResolveRepo(ctx, task.Repo)
	if err != nil {
		return err
	}
	if !repo.Enabled {
		return nil
	}
	switch {
	case task.EffectiveBaseBranch != "":
		repo.BaseBranch = task.EffectiveBaseBranch
	case task.BaseBranchError != "":
		return errors.New("recorded target base is invalid")
	default:
		repo.BaseBranch = targetBranch(task.BaseBranch, repo.BaseBranch)
	}
	if repo.BaseBranch == "" || !strings.EqualFold(task.Repo, repo.Repo) {
		return errors.New("recorded repository or target base is invalid")
	}
	if err := e.Store.ChangeExternalMerge(ctx, task, nil); err != nil {
		return err
	}
	pr, err := e.readRecordedPR(ctx, &task, repo)
	if err != nil {
		return err
	}
	if !pr.SameRepositoryHead || !externalPRURLMatches(pr.URL, repo.Repo, task.PRNumber) {
		return errors.New("recorded PR repository identity could not be verified")
	}
	switch pr.State {
	case "open":
		return nil
	case "closed":
		return errors.New("recorded PR is closed without merging")
	case "merged":
		if !validExternalCommit(pr.HeadSHA) || !validExternalCommit(pr.MergeCommitOID) {
			return errors.New("merged PR has invalid candidate or merge commit SHA")
		}
		return e.settleMergedTask(ctx, &task, pr, &repo)
	default:
		return errors.New("recorded PR has an unknown lifecycle state")
	}
}

func externalPRURLMatches(raw, repo string, number int) bool {
	parsed, err := url.Parse(raw)
	return err == nil && parsed.Scheme == "https" && strings.EqualFold(parsed.Host, "github.com") &&
		parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == "" &&
		strings.EqualFold(parsed.EscapedPath(), "/"+repo+"/pull/"+strconv.Itoa(number))
}

func validExternalCommit(sha string) bool {
	return merge.ValidCommitOID(sha) && sha != strings.Repeat("0", 40)
}

func settleExternalMergeEvidence(tx *store.Tx, task *store.Task, repo config.Repo, pr merge.PullRequest) error {
	detail := &store.ExternalMerge{
		Source: store.ExternalMergeSource, CandidateSHA: pr.HeadSHA, MergeCommitSHA: pr.MergeCommitOID,
		IndependentReview: store.MergeEvidenceMissing, AcceptanceEvidence: store.MergeEvidenceUnknown,
		Requirements: []review.RequirementStatus{},
	}
	reviewed := store.ReviewBinding{PRNumber: task.PRNumber, CandidateSHA: task.ReviewedSHA,
		BaseSHA: task.ReviewedBaseSHA, BaseBranch: repo.BaseBranch, IssueDigest: task.ReviewedIssueDigest}
	currentScope := reviewed
	var requirements []review.RequirementStatus
	attention, err := tx.OpenAttention(task.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	verification, takeover := attention.ReviewVerification(), attention.ReviewTakeover()
	snapshot := task.ReviewerVerification
	snapshotRecorded := snapshot != nil && snapshot.PRDigest != "" && task.ReviewReport != ""
	switch {
	case verification != nil:
		currentScope, requirements = verification.ReviewBinding, verification.Requirements
	case takeover != nil:
		currentScope, requirements = takeover.ReviewBinding, takeover.Requirements
	case snapshotRecorded && snapshot.ReviewBinding == reviewed && reviewed.BaseSHA != "" && reviewed.IssueDigest != "":
		requirements = snapshot.Requirements
	}
	// The lifecycle response's base ref can have advanced after landing. Use
	// the frozen base in the local binding, along with the verified base name.
	bound := currentScope.PRNumber == pr.Number && currentScope.CandidateSHA == pr.HeadSHA &&
		currentScope.BaseBranch == repo.BaseBranch && currentScope.BaseSHA != "" && currentScope.IssueDigest != ""

	human, err := tx.LatestHumanReview(task.ID)
	if err != nil {
		return err
	}
	exactRequirements := bound
	if human != nil && human.ReviewBinding == currentScope && bound {
		if requirements == nil {
			requirements = human.Requirements
		}
		if human.Accepted && human.Verdict == "pass" {
			detail.IndependentReview = store.MergeEvidenceSatisfied
		}
	}
	if requirements == nil && human != nil && human.PRNumber == pr.Number && human.BaseBranch == repo.BaseBranch &&
		(currentScope.IssueDigest != "" && human.IssueDigest == currentScope.IssueDigest ||
			currentScope.IssueDigest == "" && len(human.Requirements) > 0) {
		// A prior human review can name deficits. An empty declaration set
		// only establishes acceptance if its Issue contract is still applicable.
		requirements = human.Requirements
		exactRequirements = false
	}
	if bound && snapshotRecorded && snapshot.ReviewBinding == currentScope && (reviewed == currentScope || verification != nil) {
		// The snapshot is committed from the validated approval alongside the report.
		detail.IndependentReview = store.MergeEvidenceSatisfied
	} else if snapshot == nil {
		if verdict, parseErr := review.Parse(task.ReviewReport); parseErr == nil &&
			verdict.Decision == review.Approve && verdict.Baseline == pr.HeadSHA {
			switch {
			case bound && reviewed == currentScope:
				detail.IndependentReview = store.MergeEvidenceSatisfied
				// Before snapshots, a bound ReviewedSHA already proved that
				// the approval passed the original verification gate.
				detail.AcceptanceEvidence = store.MergeEvidenceSatisfied
			case bound && verification != nil &&
				task.ReviewedIssueDigest == currentScope.IssueDigest && task.ReviewedBaseSHA == currentScope.BaseSHA:
				detail.IndependentReview = store.MergeEvidenceSatisfied
			case verification == nil && takeover == nil && detail.IndependentReview == store.MergeEvidenceMissing &&
				task.ReviewedSHA == pr.HeadSHA && task.ReviewedIssueDigest == "":
				detail.IndependentReview = store.MergeEvidenceUnknown
			}
		}
	}
	if requirements != nil && (exactRequirements || detail.AcceptanceEvidence != store.MergeEvidenceSatisfied) {
		if !exactRequirements {
			requirements = missingMergeRequirements(requirements)
		}
		detail.Requirements = requirements
		switch {
		case !review.RequirementsComplete(requirements):
			detail.AcceptanceEvidence = store.MergeEvidenceMissing
		default:
			detail.AcceptanceEvidence = store.MergeEvidenceSatisfied
		}
	}
	if attention.ID != 0 {
		if err := tx.ResolveAttention(attention, store.ExternalMergeSource, ""); err != nil {
			return fmt.Errorf("resolve obsolete attention: %w", err)
		}
	}
	task.ExternalMerge = detail
	task.ResumeState = ""
	return nil
}

func missingMergeRequirements(previous []review.RequirementStatus) []review.RequirementStatus {
	requirements := make([]review.Requirement, 0, len(previous))
	for _, status := range previous {
		requirements = append(requirements, status.Requirement)
	}
	return review.EvaluateRequirements(requirements, "", "", nil, nil)
}
