package intakeapi

import (
	"context"
	"encoding/json"
	"net/url"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// IssueEvidence is the narrow read-only delivery/runtime projection the
// Server may attach to one authenticated per-round item read (#952). It is
// optional: an older Server or a deployment without the projection returns
// the item alone, and Intake reports the missing fields as unknown rather
// than inferring them.
type IssueEvidence struct {
	Issue            string             `json:"issue,omitempty"`
	ConfiguredChecks int                `json:"configured_checks"`
	Delivery         *DeliveryEvidence  `json:"delivery,omitempty"`
	Models           []ModelObservation `json:"models,omitempty"`
	Gaps             []p.LogGap         `json:"gaps,omitempty"`
}

// DeliveryEvidence projects an existing delivery record. Missing facts
// stay absent; Pending names the step the Server still owes.
type DeliveryEvidence struct {
	Pending    string          `json:"pending,omitempty"`
	Summary    string          `json:"summary,omitempty"`
	Evidence   string          `json:"evidence,omitempty"`
	GatePassed bool            `json:"gate_passed,omitempty"`
	Manual     bool            `json:"manual,omitempty"`
	Review     *ReviewEvidence `json:"review,omitempty"`
	// #958 version anchor: the delivered round's own PR identity recorded on
	// the delivery (never the issue's later, moved PR). A follow-up compares
	// these against the issue's current PR/evidence to tell whether the
	// current record still describes the delivered version.
	PRURL    string `json:"pr_url,omitempty"`
	PRHead   string `json:"pr_head,omitempty"`
	PRBase   string `json:"pr_base,omitempty"`
	PRMerged bool   `json:"pr_merged,omitempty"`
}

// ReviewEvidence is the delivered formal review's display-redacted
// conclusion: its judgment and verification basis, never the implementation
// plan, raw tool output or internal dialogue.
type ReviewEvidence struct {
	Decision             string      `json:"decision,omitempty"`
	Message              string      `json:"message,omitempty"`
	Round                int         `json:"round,omitempty"`
	Reviewer             string      `json:"reviewer,omitempty"`
	Member               string      `json:"member,omitempty"`
	Kind                 string      `json:"kind,omitempty"`
	Scope                string      `json:"scope,omitempty"`
	Head                 string      `json:"head,omitempty"`
	Base                 string      `json:"base,omitempty"`
	Digest               string      `json:"digest,omitempty"`
	Acceptance           string      `json:"acceptance,omitempty"`
	Evidence             string      `json:"evidence,omitempty"`
	Architecture         string      `json:"architecture,omitempty"`
	Findings             []p.Finding `json:"findings,omitempty"`
	ChecksFingerprint    string      `json:"checks_fingerprint,omitempty"`
	PendingEvidenceKnown bool        `json:"pending_evidence_known,omitempty"`
	PendingEvidenceItems int         `json:"pending_evidence_items,omitempty"`
}

// ModelObservation is one actual model observation with the evidence source
// that proves it: "snapshot" is the live observation of the active run and
// "last-reported" is the newest archived provider-request report. Neither
// is a configured default.
type ModelObservation struct {
	Model      string `json:"model"`
	Provider   string `json:"provider,omitempty"`
	Source     string `json:"source"`
	Role       string `json:"role,omitempty"`
	Agent      string `json:"agent,omitempty"`
	CLI        string `json:"cli,omitempty"`
	Session    string `json:"session,omitempty"`
	Instance   string `json:"instance,omitempty"`
	OccurredAt string `json:"occurred_at,omitempty"`
}

// issueEvidenceReader is the optional Server capability consumed through the
// registered per-round session. Its result is already validated and
// redacted by the Server; the API layer only bounds and carries it.
type issueEvidenceReader interface {
	IntakeIssueEvidence(context.Context, string, string) (json.RawMessage, error)
}

// itemResponse keeps every existing Item field at the top level and adds the
// optional evidence sidecar. Older clients ignore the extra field.
type itemResponse struct {
	p.Item
	Evidence json.RawMessage `json:"evidence,omitempty"`
}

// evidenceUnavailableGap is the fixed, secret-free gap returned when the
// Server's optional evidence projection fails; the item itself still reads.
var evidenceUnavailableGap = json.RawMessage(`{"gaps":[{"scope":"evidence","reason":"交付与运行证据暂时无法读取；只能按工单字段回答，缺失字段按未知处理。"}]}`)

// ItemWithEvidence reads one issue plus the optional production evidence
// sidecar through the same authenticated, fixed-project item path.
func (c *Client) ItemWithEvidence(ctx context.Context, project, issue string) (p.Item, *IssueEvidence, error) {
	var out itemResponse
	q := "project=" + url.QueryEscape(project) + "&issue=" + url.QueryEscape(issue)
	if err := c.call(ctx, Prefix+"item", q, nil, &out); err != nil {
		return p.Item{}, nil, err
	}
	if out.Issue.ID == "" {
		return p.Item{}, nil, &Failure{"item", "missing issue ID"}
	}
	if len(out.Evidence) == 0 || string(out.Evidence) == "null" {
		return out.Item, nil, nil
	}
	var ev IssueEvidence
	if err := json.Unmarshal(out.Evidence, &ev); err != nil {
		// Partial data: keep the readable Item and state the evidence gap
		// instead of failing or silently treating it as complete.
		ev = IssueEvidence{Gaps: []p.LogGap{{Scope: "evidence", Reason: "交付与运行证据格式无效，按未知处理。"}}}
	}
	return out.Item, &ev, nil
}
