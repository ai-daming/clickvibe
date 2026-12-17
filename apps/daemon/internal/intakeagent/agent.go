// Package intakeagent runs read-only model calls for Daemon Intake.
package intakeagent

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/leadsession"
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
	// ConversationID scopes the native Lead session and read-only checkout.
	ConversationID string `json:"-"`
	// LoadMaterials loads the requested material IDs for a Lead
	// discussion round.
	LoadMaterials func(context.Context, []string) (string, error) `json:"-"`
	// Design carries the structured design request for a Lead
	// discussion round.
	Design *SpecRequest `json:"-"`
	// DesignPrompt is the prompt associated with Design.
	DesignPrompt      string `json:"-"`
	LoadOpenIssues    func(context.Context) ([]IssueRef, error)
	Actions           []string
	CreateOnlyAllowed bool
	Repo              string
	BaseBranch        string
	ExplicitBranch    bool
	Turns             []Turn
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
	// Legacy sessions retain the offer message but not its separate business scope.
	ConfirmedScope   string
	ConfirmedOfferID string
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
	reportProgress func(agentProgress)
	// Observe optionally receives backend observations; failures inside
	// Observe never affect the agent result.
	Observe func(Observation)
	// ArtifactFeedback is the system's single correction note about the
	// previous round's artifacts. It is Go-only context for the discussion
	// prompt and tool gate, never a user message, and never serialized.
	ArtifactFeedback string `json:"-"`
}

type intakePhase uint8

const (
	phaseDiscussion intakePhase = iota + 1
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

// Result is assembled from the final reply, native tools and server-owned facts.
type Result struct {
	// IssueCandidates and Design expose structured Lead conversation
	// results to the caller without changing JSON output.
	IssueCandidates []IssueRef       `json:"-"`
	Design          *SpecResult      `json:"-"`
	NativeLead      *leadsession.Ref `json:"-"`
	// TargetBranch only changes the displayed proposal. Empty selects the repository default.
	TargetBranch *string
	SearchIssues bool
	Action       string
	CreateOnly   bool
	Intent       string `json:"intent"`
	Reply        string `json:"reply"`
	// ScopeRestatement is optional chat text for a scope-ready confirmation reply.
	ScopeRestatement string `json:"scope_restatement,omitempty"`
	// DecisionMessageID / DecisionSenderOpenID point at the specific unhandled
	// batch message that justifies a complete/cancel decision. The service
	// checks the decision against the latest user turn.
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
	// Investigate is a legacy read marker. Live tools return results inline.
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
	// (including historical "summary" and "dedupe" records).
	Stage string
	// Model is the model the backend actually used.
	Model string
	// TokensIn / TokensOut are terminal usage counts; nil when the
	// backend did not report them.
	TokensIn  *int
	TokensOut *int
}

// DedupeRequest and DedupeResult describe the legacy duplicate-check payloads.
// New Lead turns consult LoadOpenIssues directly.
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
//     the agent judges the business meaning in context.
//     Both terminal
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

// A branch selection is server metadata. The agent judges the business
// difference in context. The service verifies who supplied it and when.
func preflightCitation(res Result, req Request) error {
	cited, err := locatePreflightCitation(res, req)
	if err != nil {
		return err
	}
	source := strings.TrimSpace(cited.Text)
	if _, selected, _ := parseTargetBranch(source); selected {
		line, body, _ := strings.Cut(source, "\n")
		if strings.Contains(line, strings.TrimSpace(res.PreflightDifference)) {
			return errors.New("target branch selection is only an Intake instruction")
		}
		source = strings.TrimSpace(body)
	}
	if source == "" && len(cited.Attachments) == 0 {
		return errors.New("missing business content after preflight")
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
		if !t.Handled && t.MessageID == res.DecisionMessageID && t.SenderOpenID == res.DecisionSenderOpenID {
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
