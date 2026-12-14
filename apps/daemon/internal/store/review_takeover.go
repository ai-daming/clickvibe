package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
)

const (
	AttentionReviewTakeover = "review_takeover"
	ReviewTakeoverChannel   = "human_independent_review"
	reviewTakeoverRef       = "review_takeover_v1"
)

type ReviewBinding struct {
	PRNumber     int    `json:"pr_number"`
	CandidateSHA string `json:"candidate_sha"`
	BaseSHA      string `json:"base_sha"`
	BaseBranch   string `json:"base_branch"`
	IssueDigest  string `json:"issue_digest"`
}

type ReviewTakeover struct {
	ReviewBinding
	RunID        int64                      `json:"run_id"`
	Reason       string                     `json:"reason"`
	Requirements []review.RequirementStatus `json:"requirements"`
}

type HumanReview struct {
	ReviewBinding
	AttentionID      int64                      `json:"attention_id"`
	Revision         int64                      `json:"revision"`
	Verdict          string                     `json:"verdict"`
	Accepted         bool                       `json:"accepted"`
	SubmitterID      int64                      `json:"submitter_id"`
	Evidence         []review.ManualEvidence    `json:"manual_evidence"`
	Requirements     []review.RequirementStatus `json:"requirements"`
	Summary          string                     `json:"summary,omitempty"`
	RequestedVerdict string                     `json:"requested_verdict,omitempty"`
}

// ReviewRetryTakeover is the one-time exhaustion upgrade of the review
// model-wait episode (issue #516): the bounded wait budget ran out, so the
// task parks for the ordinary independent-review human takeover with an
// attention that names the attempted retries instead of a generic failure.
type ReviewRetryTakeover struct {
	ReviewBinding
	RunID        int64                      `json:"run_id"`
	Attempts     int                        `json:"attempts"`
	Reason       string                     `json:"reason"`
	Requirements []review.RequirementStatus `json:"requirements"`
}

// ReviewRetryExhaustedReason renders the bounded single-line upgrade cause:
// the redacted provider failure plus the exact attempted wait count, so the
// takeover notice never presents a temporary wait as a generic daemon
// failure and names the already-spent budget.
func ReviewRetryExhaustedReason(cause string, attempts int) string {
	return fmt.Sprintf("独立审查遭遇持续的临时模型限流，自动重审预算已用尽（已尝试 %d 次）。"+
		"请提交独立审查结论或稍后手动重试；最近一次原因：%s", attempts, cause)
}

// reviewRetryTakeoverRef is the attention external-ref key carrying the
// retry-upgrade evidence.
const reviewRetryTakeoverRef = "review_retry_takeover_v1"

// NewReviewRetryTakeover creates the exhaustion takeover attention in the
// caller's transaction. The task snapshot must be the parked
// needs_input/resume reviewing row the settle path committed.
func (tx *Tx) NewReviewRetryTakeover(task Task, detail ReviewRetryTakeover) error {
	if task.State != NeedsInput || task.ResumeState != Reviewing || task.PendingEffect != "" || detail.PRNumber != task.PRNumber {
		return ErrConflict
	}
	if detail.Requirements == nil {
		detail.Requirements = []review.RequirementStatus{}
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	return tx.newAttention(task, AttentionReviewTakeover, detail.Reason,
		map[string]string{reviewRetryTakeoverRef: string(raw)})
}

// ReviewRetryTakeoverDetail reads the retry-upgrade evidence from an open
// attention; nil when the attention is not a retry upgrade.
func (a Attention) ReviewRetryTakeoverDetail() *ReviewRetryTakeover {
	var detail ReviewRetryTakeover
	if a.Kind != AttentionReviewTakeover || json.Unmarshal([]byte(a.ExternalRefs[reviewRetryTakeoverRef]), &detail) != nil {
		return nil
	}
	return &detail
}

// CompleteReviewRetryEpisode ends the model-wait episode on the exhaustion
// upgrade, in the caller's transaction. The episode only completes when it
// still names the same reviewer cause and the recorded attempt count, so a
// concurrently moved episode is never silently dropped and the budget can
// never restart after the upgrade.
func (tx *Tx) CompleteReviewRetryEpisode(task Task, attempts int) error {
	current, err := tx.Task(task.ID)
	if err != nil {
		return err
	}
	episode := current.WaitEpisode
	if episode == nil {
		// A first-attempt exhaustion never opened an episode: nothing to
		// complete.
		return nil
	}
	if episode.CauseKey != "reviewer_rate_limit" || episode.Attempts != attempts {
		return ErrConflict
	}
	current.WaitEpisode = nil
	return tx.SaveTask(&current)
}

func (a Attention) ReviewTakeover() *ReviewTakeover {
	var detail ReviewTakeover
	if a.Kind != AttentionReviewTakeover || json.Unmarshal([]byte(a.ExternalRefs[reviewTakeoverRef]), &detail) != nil {
		return nil
	}
	return &detail
}

func (tx *Tx) NewReviewTakeover(task Task, detail ReviewTakeover) error {
	if task.State != NeedsInput || task.PendingEffect != "" || detail.PRNumber != task.PRNumber {
		return ErrConflict
	}
	if detail.Requirements == nil {
		detail.Requirements = []review.RequirementStatus{}
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	return tx.newAttention(task, AttentionReviewTakeover,
		detail.Reason+" Submit an independent verdict in the Web Console or reply to the Lead.",
		map[string]string{reviewTakeoverRef: string(raw)})
}

func (tx *Tx) RecordHumanReview(a Attention, verdict HumanReview) error {
	raw, err := json.Marshal(verdict)
	if err != nil {
		return err
	}
	return tx.ResolveAttention(a, ReviewTakeoverChannel, string(raw))
}

// LatestHumanReview reads the durable audit from resolved takeover attentions.
func (s *Store) LatestHumanReview(ctx context.Context, taskID string) (*HumanReview, error) {
	return readHumanReview(s.db.QueryRowContext(ctx, latestHumanReviewQuery, taskID, AttentionReviewTakeover, ReviewTakeoverChannel))
}

func (tx *Tx) LatestHumanReview(taskID string) (*HumanReview, error) {
	return readHumanReview(tx.QueryRow(latestHumanReviewQuery, taskID, AttentionReviewTakeover, ReviewTakeoverChannel))
}

const latestHumanReviewQuery = `SELECT response_text FROM attentions
	WHERE task_id=? AND kind=? AND resolved_by_channel=? ORDER BY id DESC LIMIT 1`

func readHumanReview(row rowScanner) (*HumanReview, error) {
	var raw string
	err := row.Scan(&raw)
	if err = ifMissing(err); errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var verdict HumanReview
	if err := json.Unmarshal([]byte(raw), &verdict); err != nil {
		return nil, err
	}
	return &verdict, nil
}

const ActionReviewTakeover = "review_takeover"

const MailboxIndependentReview = "independent_review_changes_requested"

var (
	ErrReviewForbidden = errors.New("sign in with a Web Console administrator account to submit an independent verdict")
	ErrReviewStale     = fmt.Errorf("%w: refresh task details and verify the live PR, target base and Issue before resubmitting", ErrConflict)
	ErrReviewPayload   = errors.New("provide the current attention ID, revision, candidate binding and a supported verdict")
	// ErrReviewChecksNotGreen rejects a human pass while required hosted checks
	// on the candidate are pending or failing; changes_requested stays accepted
	// so code feedback remains early. Wraps ErrConflict, mapping to the
	// existing 409 class without a wire-level change.
	ErrReviewChecksNotGreen = fmt.Errorf("%w: required hosted CI checks are pending or failing on this candidate; wait for checks to go green before submitting pass, or submit changes_requested", ErrConflict)
)

type ReviewSubmission struct {
	ReviewBinding
	AttentionID int64                   `json:"attention_id"`
	Revision    int64                   `json:"revision"`
	Verdict     string                  `json:"verdict"`
	Evidence    []review.ManualEvidence `json:"manual_evidence,omitempty"`
	Summary     string                  `json:"summary,omitempty"`
}

func ParseReviewSubmission(raw []byte) (ReviewSubmission, error) {
	var input ReviewSubmission
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil || dec.Decode(new(any)) != io.EOF ||
		input.AttentionID <= 0 || input.Revision <= 0 || input.PRNumber <= 0 ||
		input.CandidateSHA == "" || input.BaseSHA == "" || input.BaseBranch == "" ||
		input.IssueDigest == "" || len(input.Summary) > 2048 || len(input.Evidence) > 32 {
		return input, ErrReviewPayload
	}
	switch input.Verdict {
	case "pass", "changes_requested", "insufficient_evidence":
	default:
		return input, ErrReviewPayload
	}
	for _, evidence := range input.Evidence {
		for _, value := range []string{evidence.Name, evidence.CandidateSHA, evidence.Command, evidence.Result, evidence.EvidenceURL} {
			if len(value) > 2048 || strings.ContainsAny(value, "\r\n\x00") {
				return input, ErrReviewPayload
			}
		}
		if evidence.CandidateSHA != input.CandidateSHA {
			return input, ErrReviewStale
		}
	}
	return input, nil
}

func (input ReviewSubmission) Matches(task Task, attention Attention) bool {
	detail := attention.ReviewTakeover()
	return detail != nil && task.State == NeedsInput && task.ResumeState == Reviewing &&
		task.PendingEffect == "" && task.ReviewedSHA == "" && task.ApprovedSHA == "" && task.ReviewedBaseSHA == input.BaseSHA &&
		task.Revision == input.Revision && attention.ID == input.AttentionID &&
		attention.Revision == input.Revision && task.PRNumber == input.PRNumber &&
		input.ReviewBinding == detail.ReviewBinding &&
		(task.EffectiveBaseBranch == "" || task.EffectiveBaseBranch == input.BaseBranch)
}

type reviewObservationKey struct{}
type ReviewObservation struct {
	TaskID       string
	Binding      ReviewBinding
	Head         string
	Jobs         []string
	Requirements []review.Requirement
	// HostedChecksNotGreen reports pending or failing required hosted checks
	// on the live candidate (!ChecksGreen || ChecksPending). Only the
	// non-queue runner sets it; the native queue leaves it false.
	HostedChecksNotGreen bool
}

// WithReviewObservation carries a live read for this action into its write
// transaction, which independently verifies the attention and candidate.
func WithReviewObservation(ctx context.Context, observation ReviewObservation) context.Context {
	return context.WithValue(ctx, reviewObservationKey{}, observation)
}

func ReviewObservationFromContext(ctx context.Context) (ReviewObservation, bool) {
	value, ok := ctx.Value(reviewObservationKey{}).(ReviewObservation)
	return value, ok
}

const reviewVerificationRef = "review_verification_v1"

type ReviewVerification struct {
	ReviewBinding
	Requirements []review.RequirementStatus `json:"requirements"`
}

// ReviewerVerification records the Issue's evaluated requirements for an
// ordinary Reviewer verdict and the digest of the frozen PR title and body.
type ReviewerVerification struct {
	ReviewVerification
	PRDigest string `json:"pr_digest"`
}

func (a Attention) ReviewVerification() *ReviewVerification {
	var detail ReviewVerification
	if json.Unmarshal([]byte(a.ExternalRefs[reviewVerificationRef]), &detail) != nil {
		return nil
	}
	return &detail
}

func (tx *Tx) NewReviewVerificationAttention(task Task, reason string, detail ReviewVerification) error {
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	return tx.newAttention(task, NeedsInput, reason, map[string]string{reviewVerificationRef: string(raw)})
}

// PreviousReviewTakeover finds the interrupted run for this exact candidate
// so returning from Lead with an unchanged candidate does not rerun it.
func (s *Store) PreviousReviewTakeover(ctx context.Context, taskID string, binding ReviewBinding) (*ReviewTakeover, error) {
	a, err := readAttention(s.db.QueryRowContext(ctx, "SELECT "+attentionFields+`
		FROM attentions WHERE task_id=? AND kind=? AND
		json_extract(json_extract(external_refs_json, '$.review_takeover_v1'), '$.pr_number')=? AND
		json_extract(json_extract(external_refs_json, '$.review_takeover_v1'), '$.candidate_sha')=? AND
		json_extract(json_extract(external_refs_json, '$.review_takeover_v1'), '$.base_sha')=? AND
		json_extract(json_extract(external_refs_json, '$.review_takeover_v1'), '$.base_branch')=? AND
		json_extract(json_extract(external_refs_json, '$.review_takeover_v1'), '$.issue_digest')=?
		ORDER BY id DESC LIMIT 1`, taskID, AttentionReviewTakeover,
		binding.PRNumber, binding.CandidateSHA, binding.BaseSHA, binding.BaseBranch, binding.IssueDigest))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a.ReviewTakeover(), nil
}
