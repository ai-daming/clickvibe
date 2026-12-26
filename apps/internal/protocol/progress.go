package protocol

import "strings"

// ProgressSummary contains only business-facing display facts. No raw
// platform, member, command, review or discussion text belongs here.
type ProgressSummary struct {
	Stage       string `json:"stage"`
	Pulse       string `json:"pulse"`
	NeedsAction bool   `json:"needs_action"`
	// Terminal marks the closed end state, so channel connectors render the
	// final status card as an explicit completion instead of a live stage.
	// Optional: readers written before the field treat its absence as false.
	Terminal bool `json:"terminal,omitempty"`
	// ActiveAt is the compact, server-rendered recent-activity time
	// ("15:04" within the observed day, "01-02 15:04" across midnight).
	// It is the single authoritative activity-time rendering for every
	// consumer; empty means no usable evidence. Pulse never repeats it.
	ActiveAt string           `json:"active_at,omitempty"`
	IssueURL string           `json:"issue_url,omitempty"`
	PRURL    string           `json:"pr_url,omitempty"`
	Members  []MemberProgress `json:"members,omitempty"`
	// Milestones is the bounded recent milestone stream: at most
	// MaxProgressMilestones entries, newest first. Every entry carries only
	// a server-rendered time, a whitelisted role and a fixed display
	// phrase — never an event body, command, message or model text.
	Milestones []ProgressMilestone `json:"milestones,omitempty"`
	// Proposal is the bounded display brief of the open body proposal: the
	// exact version token a decision must name plus the same excerpt bounds
	// the standalone proposal card shows. Nil means no proposal is open, so
	// a progress card carries no decision buttons.
	Proposal *ProgressProposal `json:"proposal,omitempty"`
}

// Bounded excerpt budgets for the progress-card proposal brief. They match
// the standalone proposal card's clip bounds so both entries show the same
// verifiable content of one proposal.
const (
	ProgressProposalIDRunes     = 64
	ProgressProposalStatusRunes = 32
	ProgressProposalTitleRunes  = 150
	ProgressProposalBodyRunes   = 1200
	ProgressProposalReasonRunes = 600
)

// ProgressProposal is the display brief of one open body proposal on a
// progress summary. It carries only business-facing facts: the proposal's
// own version token (the digest every decision binds to), the item status
// the decision buttons bind, and the bounded title/body/reason excerpt.
type ProgressProposal struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	Reason string `json:"reason,omitempty"`
}

// equal compares two briefs field by field; both nil is the same content.
func (p *ProgressProposal) equal(o *ProgressProposal) bool {
	if p == nil || o == nil {
		return p == o
	}
	return *p == *o
}

// EqualProposal is the exported proposal-brief comparison for consumers
// outside this package: both nil, or field-by-field equality otherwise.
func EqualProposal(a, b *ProgressProposal) bool { return a.equal(b) }

// MaxProgressMilestones bounds the milestone stream a card renders.
const MaxProgressMilestones = 8

// ProgressMilestone is one collaboration milestone's display facts: the
// compact server-rendered time (same rendering as ActiveAt), a bounded
// whitelisted role label and the fixed display phrase for the milestone
// kind. It carries nothing else about the event — the original text, IDs
// and kind stay in the archive.
type ProgressMilestone struct {
	At      string `json:"at"`
	Actor   string `json:"actor"`
	Summary string `json:"summary"`
}

// Equal is the deterministic content equivalence: a summary with slices can
// no longer use ==, so both the Server tests and the connector's change
// comparison use this one authoritative comparison. An absent and an empty
// list are the same content for the member and milestone slices alike.
func (s ProgressSummary) Equal(o ProgressSummary) bool {
	if s.Stage != o.Stage || s.Pulse != o.Pulse || s.NeedsAction != o.NeedsAction || s.Terminal != o.Terminal ||
		s.ActiveAt != o.ActiveAt || s.IssueURL != o.IssueURL || s.PRURL != o.PRURL ||
		len(s.Members) != len(o.Members) || len(s.Milestones) != len(o.Milestones) ||
		!s.Proposal.equal(o.Proposal) {
		return false
	}
	for i := range s.Members {
		if s.Members[i] != o.Members[i] {
			return false
		}
	}
	for i := range s.Milestones {
		if s.Milestones[i] != o.Milestones[i] {
			return false
		}
	}
	return true
}

// SafeLink validates one display link without ever rewriting it: the exact
// destination must already be an https URL free of whitespace, control
// characters, markdown link delimiters and userinfo credentials, or no
// link renders at all. The trusted producers — GitHub html_url issue and PR
// links — never carry userinfo, so an authority containing "@" is rejected
// whole: a URL like https://user:token@host/... would embed a credential in
// the card. A valid link passes through verbatim — the destination is never
// stripped, truncated or otherwise silently altered.
func SafeLink(u string) string {
	if u == "" || len(u) > 2048 || !strings.HasPrefix(u, "https://") {
		return ""
	}
	if strings.ContainsAny(u, " \t\n\r()[]<>\"`\\") {
		return ""
	}
	for _, r := range u {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	rest := strings.TrimPrefix(u, "https://")
	if strings.Contains(rest, "://") {
		return ""
	}
	// No userinfo credentials: the trusted producers (GitHub issue/PR
	// html_url values) never carry them, and an authority with "@" would
	// embed a secret in the card.
	if authority, _, _ := strings.Cut(rest, "/"); strings.Contains(authority, "@") {
		return ""
	}
	return u
}

// MemberProgress is one team member's sanitized display facts: the safe
// whitelist activity label, a clipped identifier and a bounded elapsed
// time. It carries nothing else about the member.
type MemberProgress struct {
	Role           string `json:"role"`
	ID             string `json:"id"`
	State          string `json:"state"` // queued, running, idle, stopped
	Activity       string `json:"activity,omitempty"`
	ElapsedSeconds int    `json:"elapsed_seconds,omitempty"`
}
