package intake

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	summaryTimeoutPhase             = "intake-summary-timeout"
	summarySnapshotRetryPhase       = "intake-summary-snapshot-retry"
	summaryProviderAuthRetryPhase   = "intake-summary-provider-auth-retry"
	summaryProviderServerRetryPhase = "intake-summary-provider-server-retry"
	summaryFailureIntent            = "intake-summary-failure"
	summaryFailurePrefix            = "summary-failure:"
	documentedScopeConfirmation     = "按刚才说的范围建 issue"
)

// scopeConfirmation matches the canonical and documented whole replies only.
// decisionText normalizes casing and trailing sentence punctuation; anything
// else (quotes, prefixes, negations, extra words) fails closed.
func scopeConfirmation(text string) bool {
	switch decisionText(text) {
	case confirmIssueText, "确认创建 issue", "就按这个范围建单", "按这个范围新建 issue",
		documentedScopeConfirmation, "confirm issue creation":
		return true
	}
	return false
}

func summaryTimedOut(err error) bool {
	if err == nil {
		return false
	}
	cause := strings.TrimPrefix(err.Error(), "pi: ")
	return errors.Is(err, context.DeadlineExceeded) || strings.HasPrefix(cause, "timeout after ")
}

func summaryScopeRecovery(pendingPreflight bool) string {
	if pendingPreflight {
		return "恢复后，请说明预检尚未覆盖的具体差异，等新的范围回复送达后由需求提出人确认。"
	}
	return "恢复后，请重新核对建单范围，等新的范围回复送达后由需求提出人确认。"
}

// Persist the rejected summary before advancing the batch or enqueueing
// feedback, so local delivery failures can resume without another model call.
func (s *Service) recordSummaryFailure(ctx context.Context, in *store.Intake, through, text string) {
	if _, err := s.be.AddMessage(ctx, store.Message{
		IntakeID: in.ID, MessageID: summaryFailurePrefix + through,
		Role: RoleAssistant, Intent: summaryFailureIntent, Text: text,
	}); err != nil {
		slog.Warn("could not record rejected intake summary", "intake", in.ID, "phase", "建单摘要", "error", ghDiagnostic(err.Error()))
		s.deferFailure(in.ID)
		return
	}
	s.deliverSummaryFailure(ctx, in, through, text)
}

func (s *Service) replaySummaryFailure(ctx context.Context, in *store.Intake, rows, batch []store.Message) bool {
	for _, row := range rows {
		if row.Role != RoleAssistant || row.Intent != summaryFailureIntent {
			continue
		}
		through, ok := strings.CutPrefix(row.MessageID, summaryFailurePrefix)
		if ok && slices.ContainsFunc(batch, func(user store.Message) bool { return user.MessageID == through }) {
			s.deliverSummaryFailure(ctx, in, through, row.Text)
			return true
		}
	}
	return false
}

func (s *Service) deliverSummaryFailure(ctx context.Context, in *store.Intake, through, text string) {
	err := s.enqueueIntakeCard(ctx, in, intakeAnalysisFailureKey(in.ID, through), text, store.IntakeCard{
		Anchor: intakeCardKey(in.ID, through), Finished: true, Phase: summaryFailureIntent,
	})
	if err == nil {
		err = s.be.MarkMessagesHandled(ctx, in.ID, through)
	}
	if err != nil {
		slog.Warn("could not finalize rejected intake summary", "intake", in.ID, "phase", "建单摘要", "error", ghDiagnostic(err.Error()))
		s.deferFailure(in.ID)
		return
	}
	s.clearFailure(in.ID)
}

// A retry only carries forward the preceding exact decision after a
// recorded pre-write timeout, snapshot failure, or provider failure. All pending user messages
// must be copies of that decision.
// The initial direct request may have files. A repeat cannot introduce any.
func (s *Service) repeatSummaryDecision(ctx context.Context, in store.Intake, req Request, rows, batch []store.Message) bool {
	if req.PendingPreflight || in.DuplicateIssueKey != "" || len(batch) < 2 {
		return false
	}
	last := batch[len(batch)-1]
	direct := directCreate(last.Text)
	if !direct && !scopeConfirmation(last.Text) {
		return false
	}
	for _, row := range batch {
		if row.SenderOpenID != in.RequesterOpenID || row.Text != last.Text {
			return false
		}
	}
	// A public reply or handled user message after the first decision
	// invalidates the retry, even when it is outside the pending batch.
	started := false
	for _, row := range rows {
		if row.MessageID == batch[0].MessageID {
			started = true
		}
		if row.MessageID == last.MessageID {
			break
		}
		if started && ((row.Role == RoleUser && row.Handled) ||
			(row.Role == RoleAssistant && row.Intent != store.IntakeScopeReceiptIntent && row.Intent != store.PreflightReceiptIntent)) {
			return false
		}
	}
	// All unhandled user turns in this request are the entries in batch.
	for _, turn := range req.Turns {
		if turn.Role == RoleUser && !turn.Handled && len(turn.Attachments) > 0 &&
			(!direct || turn.MessageID != batch[0].MessageID) {
			return false
		}
	}
	phase, _ := s.summaryFailureCardPhase(ctx, in, batch[len(batch)-2].MessageID)
	return phase == summaryTimeoutPhase || phase == summarySnapshotRetryPhase ||
		phase == summaryProviderAuthRetryPhase || phase == summaryProviderServerRetryPhase
}

func (s *Service) summaryFailureCardPhase(ctx context.Context, in store.Intake, through string) (string, error) {
	_, phase, err := s.intakeAnalysisOutcome(ctx, in, through, false)
	if err != nil && ctx.Err() == nil {
		slog.Warn("could not read summary retry outcome", "intake", in.ID,
			"phase", "建单摘要", "error", ghDiagnostic(err.Error()))
	}
	return phase, err
}

// Discussion has its own wire format so draft and duplicate fields are
// rejected even if Pi sends them as null or empty.
type discussionResult struct {
	Intent               string              `json:"intent"`
	Reply                string              `json:"reply"`
	ScopeRestatement     string              `json:"scope_restatement,omitempty"`
	DecisionMessageID    string              `json:"decision_message_id,omitempty"`
	DecisionSenderOpenID string              `json:"decision_sender_open_id,omitempty"`
	PreflightEvidence    []PreflightEvidence `json:"preflight_evidence,omitempty"`
}

func parseIntakePhaseResult(out []byte, phase intakePhase) (Result, error) {
	if phase == phaseSummary {
		var res Result
		err := parseBoundedJSON(out, &res)
		return res, err
	}
	var res discussionResult
	if err := parseBoundedJSON(out, &res); err != nil {
		return Result{}, err
	}
	return Result{
		Intent: res.Intent, Reply: res.Reply, ScopeRestatement: res.ScopeRestatement,
		DecisionMessageID: res.DecisionMessageID, DecisionSenderOpenID: res.DecisionSenderOpenID,
		PreflightEvidence: res.PreflightEvidence,
	}, nil
}

func validatePhaseResult(res Result, req Request) error {
	if !validIntent(res.Intent) {
		return errors.New("invalid intake intent")
	}
	if err := validatePreflightResult(res, req); err != nil {
		return err
	}
	if res.Intent == IntentAlreadySatisfied && !req.checkRepo {
		return errors.New("preflight evidence without a concrete requested change")
	}
	if req.phase != phaseSummary {
		if res.Intent == IntentComplete || res.Draft != nil || res.DuplicateChoice != "" || res.DuplicateIssue != 0 {
			return errors.New("discussion cannot draft or authorize issue creation")
		}
		var override string
		if req.explicitBranch {
			override = req.BaseBranch
		}
		if res.ScopeRestatement != "" && (res.Intent != IntentSupplement ||
			scopeProse(res.ScopeRestatement) == "" || scopeProse(res.Reply) == "" ||
			!feishu.FitsPlainOutgoingBudget(targetBranchScopePrefix(override)+scopeReplyText(res))) {
			return errors.New("invalid scope restatement")
		}
		if res.Intent == IntentCancel {
			return decisionEvidence(&res, req, IntentCancel)
		}
		if res.DecisionMessageID != "" || res.DecisionSenderOpenID != "" {
			return errors.New("unexpected discussion decision evidence")
		}
		return nil
	}

	if req.authority.messageID == "" || res.ScopeRestatement != "" {
		return errors.New("invalid summary authorization or scope restatement")
	}
	switch res.Intent {
	case IntentAlreadySatisfied:
		return nil
	case IntentUnclear:
		if res.Draft != nil || strings.TrimSpace(res.Reply) == "" ||
			res.DecisionMessageID != "" || res.DecisionSenderOpenID != "" ||
			res.DuplicateChoice != "" || res.DuplicateIssue != 0 {
			return errors.New("invalid blocking question")
		}
	case IntentComplete:
		if res.DecisionMessageID != req.authority.messageID || res.DecisionSenderOpenID != req.RequesterOpenID {
			return errors.New("summary decision does not match the authorized message")
		}
		// The business core (title/goal/non-goals/AC) must be present, but
		// the graded engineering guardrails (design anchors, invariants,
		// external I/O & failure contract, compatibility, verification) are
		// filled by the same read-only checkup when the architecture impact
		// is not "none" and stay optional here: a "none"-impact draft
		// renders light, and unverified facts degrade to None/unknown in the
		// body instead of being rejected or invented.
		if !validDraft(res.Draft) || strings.TrimSpace(res.Draft.ProblemEvidence+res.Draft.Background) == "" ||
			strings.TrimSpace(res.Draft.NonGoals) == "" ||
			utf8.RuneCountInString(strings.TrimSpace(res.Draft.Title)) > 50 ||
			strings.ContainsFunc(res.Draft.Title, unicode.IsControl) {
			return errors.New("summary requires a minimum business draft")
		}
		if res.DuplicateChoice != req.authority.choice || res.DuplicateIssue != req.authority.issueNumber {
			return errors.New("duplicate answer does not match the authorized choice")
		}
	default:
		return errors.New("invalid summary intent")
	}
	return validateIntakeResult(&res, req)
}

func scopeReplyText(res Result) string {
	return scopeProse(res.ScopeRestatement) + "\n\n" + scopeProse(res.Reply) +
		"\n请需求提出人核对以上范围，确认后回复「" + confirmIssueText + "」。"
}
