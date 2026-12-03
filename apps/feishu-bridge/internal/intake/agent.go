// Package intake implements the Feishu -> GitHub issue intake pipeline:
// per-thread serial debounce, multi-turn collection with a read-only coding
// agent, duplicate-issue detection and idempotent issue creation as
// specified in docs/design/feishu-bridge.md sections 2.3, 3, 5.2, 6 and 9.
package intake

import (
	"context"
	"time"
)

// Intent values produced by the agent's structured result.
const (
	IntentComplete   = "complete"
	IntentCancel     = "cancel"
	IntentHold       = "hold"
	IntentSupplement = "supplement"
	IntentUnclear    = "unclear"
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
	MessageID    string
	SenderOpenID string
	Text         string
	CreatedAt    time.Time
	Attachments  []AttachmentRef
	// Role marks the sender's role in this intake: "requester" for the
	// person the request belongs to, anything else (or empty) for other
	// group members. Set by the service, never by the model.
	Role string
	// Handled marks turns already acknowledged in a previous agent round.
	// Only unhandled turns of the current batch may justify decisions.
	Handled bool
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
	Repo       string
	BaseBranch string
	Turns      []Turn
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
	reportProgress  func(agentProgress)
}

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
}

// Result is the strictly typed JSON the agent must emit on stdout.
type Result struct {
	Intent string `json:"intent"`
	Reply  string `json:"reply"`
	// DecisionMessageID / DecisionSenderOpenID point at the specific unhandled
	// batch message that justifies a complete/cancel decision. The service
	// enforces that the row exists, is unhandled and was sent by the requester.
	DecisionMessageID    string `json:"decision_message_id,omitempty"`
	DecisionSenderOpenID string `json:"decision_sender_open_id,omitempty"`
	Draft                *Draft `json:"issue_draft,omitempty"`
	// DuplicateChoice is required when an existing candidate is pending:
	// "reuse" (with DuplicateIssue) or "new".
	DuplicateChoice string `json:"duplicate_choice,omitempty"`
	DuplicateIssue  int    `json:"duplicate_issue,omitempty"`
}

// DedupeRequest asks the agent to match a draft against known open issues.
type DedupeRequest struct {
	Repo       string
	Draft      Draft
	Candidates []IssueRef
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
	case IntentComplete, IntentCancel, IntentHold, IntentSupplement, IntentUnclear:
		return true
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
