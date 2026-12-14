// Package intakeagent runs read-only model calls for Daemon Intake.
package intakeagent

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// Intent values produced by the agent's structured result. IntentAlreadySatisfied
// reports a preflight hit: the read-only technical checkup verified the
// request is already supported or the problem already fixed. It never
// authorizes issue creation; the runner replies with the structured evidence
// and waits for the requester to confirm closure or specify the uncovered
// difference.
const (
	IntentComplete         = "complete"
	IntentCancel           = "cancel"
	IntentHold             = "hold"
	IntentSupplement       = "supplement"
	IntentUnclear          = "unclear"
	IntentAlreadySatisfied = "already_satisfied"
)

// DuplicateChoice values on Result.
const (
	DupChoiceReuse = "reuse"
	DupChoiceNew   = "new"
)

// AttachmentKindImage / AttachmentKindFile are the only supported resource
// kinds; everything else triggers a single human-readable notice.
const (
	AttachmentKindImage = "image"
	AttachmentKindFile  = "file"
)

// Turn is one inbound user message in a debounced batch.
type Turn struct {
	MaterialReads []MaterialRead
	MessageID     string
	SenderOpenID  string
	Text          string
	CreatedAt     time.Time
	Attachments   []AttachmentRef
	// Role marks the sender's role in this intake: "requester" for the
	// person the request belongs to, anything else (or empty) for other
	// group members. Set by the service, never by the model.
	Role string
	// Handled marks turns already acknowledged in a previous agent round.
	// Only unhandled turns of the current batch may justify decisions.
	Handled bool
	// AfterPreflight is the authoritative runner annotation marking
	// user turns both sent and admitted strictly after the matching durable
	// delivery receipt. Validation also checks requester authorship.
	AfterPreflight bool
}

type MaterialRead struct {
	Index      int
	Locator    string
	Partial    bool
	Unread     bool
	Transcript string
}

// AttachmentRef points at a local, already-downloaded file.
type AttachmentRef struct {
	Path string
	Name string
	Kind string
	Size int64
}

// Request is the input of one agent invocation for one intake batch.
type Request struct {
	Repo           string
	BaseBranch     string
	ExplicitBranch bool
	Turns          []Turn
	// GHConfigDir routes per-conversation GitHub credentials; passed through
	// to git/gh subprocesses and never inherited from ambient env.
	GHConfigDir string
	// RequesterOpenID is the Feishu open_id of the person making the
	// request; the authoritative requester identity (do not infer from
	// turn order).
	RequesterOpenID string
	// PendingQuestion is the previously asked duplicate question text, if
	// the last batch ended with a "reuse or create new?" prompt.
	PendingQuestion string
	// PendingPreflight is Go-only context: true while a persisted preflight
	// (already_satisfied) notice is awaiting the requester's closure or the
	// uncovered difference. It gates the stricter pending validation rules.
	PendingPreflight  bool
	MaterialDirectory []string
	RecordEvidence    []string
	phase             intakePhase
	checkRepo         bool
	// explicitBranch requires a fresh remote ref before using the snapshot.
	explicitBranch bool
	authority      summaryAuthority
	reportProgress func(agentProgress)
	// Observe optionally receives backend observations; failures inside
	// Observe never affect the agent result.
	Observe func(Observation)
}

type intakePhase uint8

const (
	phaseDiscussion intakePhase = iota + 1
	phaseSummary
)

type agentProgress string

const (
	progressPreparing    agentProgress = "正在准备需求上下文"
	progressAnalyzing    agentProgress = "正在分析这条需求"
	progressReadingRepo  agentProgress = "正在只读查看仓库"
	progressWritingReply agentProgress = "正在整理回复"
)

// Draft is the structured issue proposal.
type Draft struct {
	Title              string   `json:"title"`
	Goal               string   `json:"goal"`
	Background         string   `json:"background,omitempty"` // Older drafts stored their evidence here.
	ProblemEvidence    string   `json:"problem_evidence,omitempty"`
	NonGoals           string   `json:"non_goals,omitempty"`
	AcceptanceCriteria string   `json:"acceptance_criteria"`
	Dependencies       []string `json:"dependencies,omitempty"`
	ArchitectureImpact string   `json:"architecture_impact,omitempty"`
	// DesignModuleAnchors / TechnicalConstraints carry read-only checkup
	// findings: verified module/doc anchors and verified technical
	// constraints. Both optional; rendered inside the Architecture &
	// Technical Constraints section, absent for legacy drafts.
	DesignModuleAnchors  []string `json:"design_module_anchors,omitempty"`
	TechnicalConstraints []string `json:"technical_constraints,omitempty"`
}

// PreflightEvidence is one observed fact backing an already_satisfied
// preflight conclusion: a repo-relative path plus the specific fact
// verified against the read-only snapshot.
type PreflightEvidence struct {
	Path string `json:"path"`
	Fact string `json:"fact"`
}

// Result is the strictly typed JSON the agent must emit on stdout.
type Result struct {
	Intent string `json:"intent"`
	Reply  string `json:"reply"`
	// ScopeRestatement is optional chat text for a scope-ready confirmation reply.
	ScopeRestatement string `json:"scope_restatement,omitempty"`
	// DecisionMessageID / DecisionSenderOpenID point at the specific unhandled
	// batch message that justifies a complete/cancel decision. The service
	// checks the decision against the latest user turn. For a summary, it
	// must match the authority that Go verified before invoking Pi.
	DecisionMessageID    string `json:"decision_message_id,omitempty"`
	DecisionSenderOpenID string `json:"decision_sender_open_id,omitempty"`
	Draft                *Draft `json:"issue_draft,omitempty"`
	// DuplicateChoice is required when an existing candidate is pending:
	// "reuse" (with DuplicateIssue) or "new".
	DuplicateChoice string `json:"duplicate_choice,omitempty"`
	DuplicateIssue  int    `json:"duplicate_issue,omitempty"`
	// PreflightEvidence backs an already_satisfied preflight conclusion;
	// forbidden for every other intent.
	PreflightEvidence []PreflightEvidence `json:"preflight_evidence,omitempty"`
	// PreflightDifferenceMessageID / PreflightDifference carry the business
	// difference left uncovered by the prior preflight evidence, cited by a
	// requester turn the runner annotated AfterPreflight. Required for a
	// pending complete; forbidden everywhere else.
	PreflightDifferenceMessageID string `json:"preflight_difference_message_id,omitempty"`
	PreflightDifference          string `json:"preflight_difference,omitempty"`
	// Investigate asks the runner for a read-only snapshot round; discussion
	// only, forbidden on the summary result.
	Investigate bool `json:"investigate,omitempty"`
	// ScopeUnchanged marks a discussion reply that only explains or repeats
	// existing material with no substantive scope impact; it never carries a
	// scope restatement and can never authorize issue creation.
	ScopeUnchanged bool       `json:"scope_unchanged,omitempty"`
	MaterialIDs    []string   `json:"material_ids,omitempty"`
	Artifacts      []Artifact `json:"artifacts,omitempty"`
}

type Observation struct {
	// Stage names the lifecycle phase the observation belongs to
	// ("clarification", "summary", "dedupe").
	Stage string
	// Model is the model the backend actually used.
	Model string
	// TokensIn / TokensOut are terminal usage counts; nil when the
	// backend did not report them.
	TokensIn  *int
	TokensOut *int
}

// DedupeRequest asks the agent to match a draft against known open issues.
type DedupeRequest struct {
	Repo       string
	Draft      Draft
	Candidates []IssueRef
	// Observe optionally receives backend observations; failures inside
	// Observe never affect the agent result.
	Observe func(Observation)
}

// DedupeResult names one existing issue (0 = none of them is a duplicate).
type DedupeResult struct {
	DuplicateIssue int `json:"duplicate_issue"`
}

// Agent is the narrow coding-agent interface consumed by the service.
// Implementations must be offline-testable (fakes allowed).
type Agent interface {
	Intake(ctx context.Context, req Request) (Result, error)
	Dedupe(ctx context.Context, req DedupeRequest) (DedupeResult, error)
}

func validIntent(s string) bool {
	switch s {
	case IntentComplete, IntentCancel, IntentHold, IntentSupplement, IntentUnclear, IntentAlreadySatisfied:
		return true
	}
	return false
}

// validatePreflightResult enforces the shared preflight contract on top of a
// parsed Result. Both the Pi intake validation and the runner guard call it.
// Errors are static: raw model-supplied values are never echoed.
//
// Contract:
//   - already_satisfied requires a nonblank reply and at least one evidence
//     entry pairing a meaningful repo-relative path with a nonblank observed
//     fact (trim whitespace; control characters, absolute paths and root
//     escape are rejected); it must not carry conflicting draft, decision or
//     duplicate instructions.
//   - Every other intent must not carry preflight evidence.
//   - While a preflight notice is pending, complete requires a nonblank
//     business difference paraphrased from a requester turn annotated
//     AfterPreflight positioned at or before the decision turn;
//     straightforward generic authorization-only phrases — single
//     go-ahead formulas or punctuation-joined combinations of them — are
//     refused (narrow static matching, no broad NLP), while the semantic
//     sufficiency of the difference stays the model's judgment. The
//     citation may be an earlier handled clarification. Both terminal
//     decisions' turns must themselves be AfterPreflight — complete and
//     cancel alike — on top of the existing decision authorization, which
//     still applies unchanged.
//   - Citation fields are only allowed for a pending complete.
func validatePreflightResult(res Result, req Request) error {
	if res.Intent == IntentAlreadySatisfied {
		if strings.TrimSpace(res.Reply) == "" {
			return errors.New("already_satisfied requires a nonblank reply")
		}
		if len(res.PreflightEvidence) == 0 {
			return errors.New("already_satisfied requires at least one preflight evidence entry")
		}
		for _, ev := range res.PreflightEvidence {
			if !validPreflightPath(ev.Path) {
				return errors.New("already_satisfied evidence path is not a meaningful repo-relative path")
			}
			if strings.TrimSpace(ev.Fact) == "" {
				return errors.New("already_satisfied evidence fact is blank")
			}
		}
		if res.Draft != nil {
			return errors.New("already_satisfied must not carry an issue draft")
		}
		if res.DecisionMessageID != "" || res.DecisionSenderOpenID != "" {
			return errors.New("already_satisfied must not carry decision evidence")
		}
		if res.DuplicateChoice != "" || res.DuplicateIssue != 0 {
			return errors.New("already_satisfied must not carry a duplicate answer")
		}
	} else if len(res.PreflightEvidence) > 0 {
		return errors.New("preflight evidence is only allowed with intent already_satisfied")
	}
	pendingComplete := req.PendingPreflight && res.Intent == IntentComplete
	if !pendingComplete && (res.PreflightDifference != "" || res.PreflightDifferenceMessageID != "") {
		return errors.New("preflight difference citation is only allowed for a pending complete")
	}
	if pendingComplete {
		if strings.TrimSpace(res.PreflightDifference) == "" {
			return errors.New("pending complete requires a nonblank preflight difference")
		}
		// The decision turn itself must be post-delivery too, exactly like
		// the pending cancel; the citation's own tag is checked below.
		if !preflightAfterTurn(req.Turns, res.DecisionMessageID, res.DecisionSenderOpenID, req.RequesterOpenID) {
			return errPreflightDecisionTiming
		}
		if err := preflightCitation(res, req); err != nil {
			return err
		}
	}
	if req.PendingPreflight && res.Intent == IntentCancel &&
		!preflightAfterTurn(req.Turns, res.DecisionMessageID, res.DecisionSenderOpenID, req.RequesterOpenID) {
		return errPreflightDecisionTiming
	}
	return nil
}

// validPreflightPath reports whether p is a meaningful repo-relative path:
// nonblank after trimming, free of control characters, not absolute (POSIX
// or Windows drive form), and unable to escape the repository root.
func validPreflightPath(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	if filepath.IsAbs(p) || isWindowsDrivePath(p) {
		return false
	}
	// Repo-relative evidence paths are POSIX snapshot paths; any backslash
	// (Windows separators, UNC prefixes) is rejected outright.
	if strings.ContainsRune(p, '\\') {
		return false
	}
	cleaned := filepath.Clean(p)
	if cleaned == "." || cleaned == ".." || cleaned == ".."+string(filepath.Separator) ||
		strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// isWindowsDrivePath rejects drive-prefixed paths ("C:/x"), which are
// absolute on their native platform even though POSIX reports them relative.
func isWindowsDrivePath(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// preflightCitation verifies the pending-complete difference citation: it
// must point at a requester turn annotated AfterPreflight positioned at or
// before the decision turn (the cited turn may be an earlier handled
// clarification while the decision turn carries the current authorization
// to create). When the cited turn is a target branch directive, only its
// business body past the directive line can ground a difference: an empty
// body, a generic go-ahead body or a scope-confirmation body backs no
// difference at all, however the model paraphrases it. Whether the
// difference truly leaves the preflight conclusion uncovered remains the
// model's judgment.
func preflightCitation(res Result, req Request) error {
	cited, err := locatePreflightCitation(res, req)
	if err != nil {
		return err
	}
	diff := strings.TrimSpace(res.PreflightDifference)
	source := strings.TrimSpace(cited.Text)
	if _, selected, _ := parseTargetBranch(source); selected {
		line, _, _ := strings.Cut(source, "\n")
		if strings.Contains(line, diff) {
			return errors.New("target branch selection is only an Intake instruction")
		}
		_, body, _ := strings.Cut(source, "\n")
		body = strings.TrimSpace(body)
		if body == "" || isGenericAuthorizationExcerpt(body) || scopeConfirmation(body) {
			return errors.New("a target branch directive without business content backs no difference")
		}
	}
	if scopeConfirmation(cited.Text) || isGenericAuthorizationExcerpt(cited.Text) || isGenericAuthorizationExcerpt(diff) {
		return errors.New("pending complete difference is only a generic authorization phrase, not a business difference")
	}
	return nil
}

var (
	errPreflightDecisionTiming = errors.New("pending decision must cite a requester turn sent after the preflight notice")
	errPreflightCitationTiming = errors.New("pending complete difference citation does not match a requester turn sent after the preflight notice")
)

// locatePreflightCitation finds the cited difference turn (requester,
// AfterPreflight) and the decision turn, enforcing cited <= decision.
func locatePreflightCitation(res Result, req Request) (Turn, error) {
	cited := -1
	for i, t := range req.Turns {
		if t.MessageID == res.PreflightDifferenceMessageID &&
			isRequesterTurn(t, req.RequesterOpenID) && t.AfterPreflight {
			cited = i
			break
		}
	}
	if cited < 0 {
		return Turn{}, errPreflightCitationTiming
	}
	decision := -1
	for i, t := range req.Turns {
		if t.MessageID == res.DecisionMessageID && t.SenderOpenID == res.DecisionSenderOpenID {
			decision = i
			break
		}
	}
	if decision < 0 {
		return Turn{}, errors.New("pending complete decision evidence does not match a batch turn")
	}
	if cited > decision {
		return Turn{}, errors.New("pending complete difference citation must not be later than the decision turn")
	}
	return req.Turns[cited], nil
}

// authorizationOnlyPhrases lists common go-aheads and acknowledgments
// that carry no business content when matched as whole phrases.
var authorizationOnlyPhrases = map[string]bool{
	"开始": true, "开始吧": true, "好的": true, "好": true,
	"可以": true, "可以了": true, "说完了": true, "同意": true,
	"继续": true, "继续吧": true, "新建": true, "新建吧": true,
	"按差异新建": true, "同意新建": true, "开工": true,
	confirmIssueText: true,
	"ok":             true, "okk": true, "okay": true, "ｏｋ": true, "go": true, "yes": true, "yeah": true, "yep": true,
	// Short acks and interjections: as whole tokens these carry no
	// business content and must never rescue a generic go-ahead excerpt.
	"嗯": true, "嗯嗯": true, "嗯嗯嗯": true, "嗯呢": true, "嗯呐": true,
	"哦": true, "哦哦": true, "哦好的": true, "喔": true, "噢": true,
	"啊": true, "呀": true,
	"行": true, "行吧": true, "行了": true, "行行": true,
	"收到": true, "收到收到": true, "收到了": true,
	"好嘞": true, "好滴": true, "好呀": true, "好啦": true, "好了": true,
	"好的好的": true, "了解": true, "明白": true,
}

// isGenericAuthorizationExcerpt reports whether the trimmed difference is
// only a plain authorization formula without any business content: either
// a single go-ahead phrase, or a punctuation/whitespace-joined combination
// of them ("好的，可以了，开始吧"). Every field must be a known go-ahead
// formula for the excerpt to be rejected by this check.
func isGenericAuthorizationExcerpt(diff string) bool {
	// Keep the documented confirmation together across its internal space.
	diff = strings.ReplaceAll(strings.ToLower(diff), documentedScopeConfirmation, confirmIssueText)
	// Punctuation and whitespace are protocol noise (separators and
	// decorations such as 「」 or ！); FieldsFunc drops the empty fields the
	// separators would produce. The normalization is deliberately shallow
	// and deterministic — no broad NLP — so a difference with any business
	// wording keeps its original content and fails the generic-phrase match.
	phrases := strings.FieldsFunc(diff, func(r rune) bool {
		return unicode.IsPunct(r) || unicode.IsSpace(r) || strings.ContainsRune("`>~～👍👌✅\ufe0f", r)
	})
	if len(phrases) == 0 {
		return true
	}
	for _, phrase := range phrases {
		if !authorizationOnlyPhrases[phrase] {
			return false
		}
	}
	return true
}

// preflightAfterTurn reports whether a turn with the given id and sender
// exists, is authored by the requester, and is annotated AfterPreflight.
func preflightAfterTurn(turns []Turn, messageID, senderOpenID, requesterOpenID string) bool {
	for _, t := range turns {
		if t.MessageID != messageID || t.SenderOpenID != senderOpenID {
			continue
		}
		return isRequesterTurn(t, requesterOpenID) && t.AfterPreflight
	}
	return false
}

// isRequesterTurn reports whether turn t was sent by the requester.
func isRequesterTurn(t Turn, requesterOpenID string) bool {
	if t.Role == "requester" {
		return true
	}
	return requesterOpenID != "" && t.SenderOpenID == requesterOpenID
}
