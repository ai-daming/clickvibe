package hitl

import (
	"context"
	"errors"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webauth"
)

func applyReviewTakeover(ctx context.Context, tx *store.Tx, id, channel string, raw []byte) (store.Task, error) {
	userID, verified := webauth.VerifiedAdmin(ctx)
	if !verified || userID <= 0 || channel != ChannelControlAPI {
		return store.Task{}, store.ErrReviewForbidden
	}
	allowed, err := tx.IsWebAdmin(userID)
	if err != nil {
		return store.Task{}, err
	}
	if !allowed {
		return store.Task{}, store.ErrReviewForbidden
	}
	input, err := store.ParseReviewSubmission(raw)
	if err != nil {
		return store.Task{}, err
	}
	for _, evidence := range input.Evidence {
		for _, value := range []string{evidence.Name, evidence.Command, evidence.Result, evidence.EvidenceURL} {
			if github.RedactDiagnostic(value) != value {
				return store.Task{}, store.ErrReviewPayload
			}
		}
	}
	task, err := tx.Task(id)
	if err != nil {
		return store.Task{}, err
	}
	attention, err := tx.OpenAttention(id)
	if errors.Is(err, store.ErrNotFound) {
		return store.Task{}, store.ErrReviewStale
	}
	if err != nil {
		return store.Task{}, err
	}
	observation, ok := store.ReviewObservationFromContext(ctx)
	if !ok || observation.TaskID != id || observation.Binding != input.ReviewBinding ||
		observation.Head != input.CandidateSHA || !input.Matches(task, attention) {
		return store.Task{}, store.ErrReviewStale
	}
	runs, err := tx.ActiveRuns(id)
	if err != nil {
		return store.Task{}, err
	}
	if len(runs) != 0 {
		return store.Task{}, store.ErrReviewStale
	}
	// A human pass must not accept a candidate whose required hosted checks
	// are pending or failing; changes_requested stays accepted so code
	// feedback remains early.
	if input.Verdict == "pass" && observation.HostedChecksNotGreen {
		return store.Task{}, store.ErrReviewChecksNotGreen
	}

	detail := attention.ReviewTakeover()
	// The read verified the Issue digest. Derive requirements from that
	// verified body even when an older continuation omitted the list.
	detail.Requirements = review.EvaluateRequirements(observation.Requirements, input.CandidateSHA, observation.Head, observation.Jobs, input.Evidence)
	summary := github.SummarizeDiagnostic(input.Summary)
	accepted := input.Verdict == "pass" && review.RequirementsComplete(detail.Requirements)
	effectiveVerdict := input.Verdict
	if input.Verdict == "pass" && !accepted {
		effectiveVerdict = "insufficient_evidence"
	}
	if err := tx.RecordHumanReview(attention, store.HumanReview{
		ReviewBinding: input.ReviewBinding, AttentionID: input.AttentionID, Revision: input.Revision,
		Verdict: effectiveVerdict, RequestedVerdict: input.Verdict, SubmitterID: userID, Accepted: accepted, Evidence: input.Evidence, Requirements: detail.Requirements, Summary: summary,
	}); err != nil {
		return store.Task{}, err
	}
	switch {
	case accepted:
		task.State, task.ResumeState = store.Queued, store.Merging
		task.ReviewedSHA, task.ReviewedBaseSHA, task.ReviewedIssueDigest = input.CandidateSHA, input.BaseSHA, input.IssueDigest
		task.ReviewReport, task.ApprovedSHA = "", ""
	case input.Verdict == "changes_requested":
		task.State, task.ResumeState = store.Queued, store.Running
		if err := mailLeadReply(tx, id, store.MailboxIndependentReview, store.LeadReply{
			Message: "The authorized independent takeover reviewer requested changes on candidate " + input.CandidateSHA + ". " + summary,
			Phase:   store.NeedsInput, ResumePhase: store.Running, AttentionID: &attention.ID,
		}); err != nil {
			return store.Task{}, err
		}
	}
	if err := tx.SaveTask(&task); err != nil {
		return store.Task{}, err
	}
	if task.State == store.NeedsInput {
		if err := tx.NewReviewTakeover(task, *detail); err != nil {
			return store.Task{}, err
		}
	}
	return task, nil
}
