package dialog

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// message is one turn of a shared intake conversation.
type Message struct {
	// ID is the connector's stable identity for this original message; Intake
	// uses it to key each model call record to the message it came from.
	ID                string       `json:"id,omitempty"`
	Seq               int64        `json:"seq,omitempty"`
	DraftVersion      int          `json:"draft_version,omitempty"`
	At                time.Time    `json:"at"`
	Role              string       `json:"role"` // user, assistant or private Server notification
	Text              string       `json:"text"`
	RequestID         string       `json:"request_id,omitempty"` // links a local attachment to its desk comment round or identifies its Lead question
	QuestionID        string       `json:"question_id,omitempty"`
	Options           []string     `json:"options,omitempty"`
	RecommendedOption string       `json:"recommended_option,omitempty"` // the one option the question recommends (#1065); empty means no recommendation
	Attachments       []Attachment `json:"attachments,omitempty"`
	// Record is the exact ticket-record identity this message quoted
	// (#953), validated by the connector against the desk before the
	// message was accepted. The quoted content itself travels inside Text;
	// the echo lets a reader render the reference as a chip and keeps the
	// exact identity readable back after a restart. Nil for ordinary
	// messages.
	Record *protocol.TicketRecordRef `json:"record,omitempty"`
	// SpokenFrom is the trusted boundary the Connector recorded when it
	// accepted this message (#953): Text[:*SpokenFrom] is the quote block the
	// Connector itself rendered from the validated record, and
	// Text[*SpokenFrom:] is exactly what the user typed this round. It is set
	// by the single trusted construction site in the Connector and never
	// derived from the text's shape, so downstream authorization never parses
	// display markers. A boundary without a Record is the Connector-
	// rendered Feishu quote context (#956), which carries no ticket-record
	// identity. Zero means the whole text is the sender's own words — the
	// Connector stamps it on every freshly accepted plain Feishu discussion
	// message so it stays eligible for authorization. Nil means no verified
	// boundary — a legacy persisted message. On a Feishu round such a
	// message keeps its historical full text for discussion only, and
	// nothing in it may authorize a write; a fresh explicit message
	// re-establishes the boundary. Off the Feishu channel nil is the
	// ordinary shape: the whole text is the sender's words. Downstream
	// consumers must treat a Record-bearing message without a boundary
	// conservatively (discussion context only, no authorization from its
	// quoted content).
	SpokenFrom *int `json:"spoken_from,omitempty"`
}

// Duplicate is one similar existing issue surfaced at draft time.
type Duplicate struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// draft is a versioned issue proposal; the original proposer owns it.
type Draft struct {
	RequestID  string      `json:"request_id,omitempty"`
	Version    int         `json:"version"`
	Title      string      `json:"title"`
	Body       string      `json:"body"`
	At         time.Time   `json:"at"`
	Duplicates []Duplicate `json:"duplicates,omitempty"`
	// IssueDigest is the sha256 of the project's open issues (id, title,
	// body, sorted by id) at draft time; it is internal bookkeeping and is
	// never exposed in ConvView.
	IssueDigest string `json:"issue_digest,omitempty"`
}

// DraftView is what the Web/Feishu channels show for one draft version.
type DraftView struct {
	Version    int         `json:"version"`
	Title      string      `json:"title"`
	Body       string      `json:"body"`
	Duplicates []Duplicate `json:"duplicates,omitempty"`
}

// Same file limits as the main Web composer and Feishu remote intake.
const (
	WebMaterialBytes = 50 << 20
	FsMaterialBytes  = 20 << 20
)

// Keep external references as references. Only server-created IDs resolve
// to bytes. The HTTP request type deliberately accepts no ID or local path.
type Attachment struct {
	Name        string `json:"name"`
	Ref         string `json:"ref"`
	ID          string `json:"id,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Size        int    `json:"size,omitempty"`
	Description string `json:"description,omitempty"`
	Data        []byte `json:"-"`
}

// Adapted from the former daemon internal/intake/service.go.
func ValidAttachmentName(name string) bool {
	return strings.TrimSpace(name) != "" && len(name) <= 255 && utf8.ValidString(name) &&
		!strings.ContainsFunc(name, unicode.IsControl) && !strings.ContainsAny(name, "/\\") &&
		name != "." && name != ".." && filepath.Base(name) == name
}

func PreviewImage(ct string) bool {
	switch ct {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

// PreviewInline reports whether a non-image material can be shown in place
// in the Web console: playable audio or video, readable plain text or
// Markdown, and sandboxed interactive HTML. Parameters such as a charset
// are ignored; anything else (archives, binaries, unknown types) stays a
// download-only attachment.
func PreviewInline(ct string) bool {
	base := ct
	if i := strings.IndexByte(base, ';'); i >= 0 {
		base = strings.TrimSpace(base[:i])
	}
	base = strings.ToLower(base)
	switch {
	case strings.HasPrefix(base, "audio/"), strings.HasPrefix(base, "video/"):
		return true
	case base == "text/html", base == "text/markdown", base == "text/plain":
		return true
	}
	return false
}

func ValidateIssueDraft(title, body string) error {
	title = strings.TrimSpace(title)
	body = strings.TrimSpace(body)
	if title == "" {
		return errors.New("标题为空")
	}
	if len([]rune(title)) > maxTitleRunes {
		return fmt.Errorf("标题超过 %d 字上限", maxTitleRunes)
	}
	if body == "" {
		return errors.New("正文为空")
	}
	if len([]rune(body)) > maxBodyRunes {
		return fmt.Errorf("正文超过 %d 字上限", maxBodyRunes)
	}
	return nil
}
func StatusText(s string) string {
	switch s {
	case "available":
		return "待领取"
	case "starting":
		return "启动中"
	case "running":
		return "进行中"
	case "blocked":
		return "受阻"
	case "needs_input":
		return "等待输入"
	case "approval":
		return "待批准"
	case "closed":
		return "已关闭"
	case "cancelled":
		return "已取消"
	case "paused":
		return "已暂停"
	default:
		return s
	}
}

// ClipRunes clips text to n runes with an ellipsis, for chat previews.
func ClipRunes(text string, n int) string {
	r := []rune(text)
	if len(r) <= n {
		return text
	}
	return string(r[:n]) + "…"
}

const (
	MaxAttachments = 10
	maxTitleRunes  = 300
	maxBodyRunes   = 64000
)

// TriggerKind names the current event that opened one round. The values
// are part of the shared transport contract between Connector and Intake.
const (
	// TriggerMessage is an ordinary triggering user message: the message it
	// identifies is the user's current utterance for this round.
	TriggerMessage = "message"
	// TriggerStart is an explicit authorized「开始开发」operation event. No
	// message in the request is the user's current speech; the last message
	// may be an assistant reply or an older user message and must never be
	// treated as a fresh requirement.
	TriggerStart = "start"
)

// Trigger is the explicit identity of the current event that opened one
// round (issue #949). Without it, Intake inferred the event from the shape
// of the request and mistook the last conversation message for the user's
// current utterance — including on a Start round, where the last message
// can be the assistant's own suggestion.
type Trigger struct {
	// Kind is one of TriggerMessage or TriggerStart.
	Kind string `json:"kind,omitempty"`
	// MessageID is the Message.ID of the triggering user message when Kind
	// is TriggerMessage; empty for TriggerStart. Older messages may have no
	// ID, in which case the last user message remains the current utterance.
	MessageID string `json:"message_id,omitempty"`
}

// valid reports whether an explicit Trigger names a known current event.
func (t Trigger) valid() bool {
	switch t.Kind {
	case TriggerMessage:
		return true
	case TriggerStart:
		return t.MessageID == ""
	}
	return false
}

type Request struct {
	Scope string
	// IntakeScope is the stable private visibility identity of this
	// conversation, supplied by the Connector alongside the temporary
	// callback Scope. Intake uses it to key durable call evidence by the
	// original conversation; archival writes are still authenticated and
	// resolved to the Connector's bound scope server-side.
	IntakeScope *protocol.IntakeScope `json:"intake_scope,omitempty"`
	// ArchiveToken is the Connector-persisted conversation archive
	// credential: it stays valid across restarts so captured call evidence
	// can be handed off without waiting for another user round.
	ArchiveToken string `json:"archive_token,omitempty"`
	// ArchiveSeq is the sequence base of the message or decision that
	// triggered this round; each actual model call takes ArchiveSeq+n.
	ArchiveSeq  int64 `json:"archive_seq,omitempty"`
	Project     string
	Feishu      bool
	Messages    []Message
	Pending     *Draft
	NextVersion int
	Confirm     bool
	// Start marks an explicit "开始开发" button click by the original
	// proposer on the current round; it replaces the natural-language
	// authorization re-check for this one create request.
	Start bool `json:"start,omitempty"`
	// Trigger is the explicit current-event identity of this round. A zero
	// Trigger keeps the legacy inference for requests that predate the field:
	// Start marks a start operation, any other request is a user message.
	// New senders set it explicitly and read the resolved identity from
	// Event instead of re-deriving it.
	Trigger Trigger `json:"trigger,omitempty"`
	// ClientRef is a connector-generated opaque correlation token for this
	// round, carried unchanged with the request (including the NDJSON
	// negotiated one) so the caller can match results to its own rounds.
	ClientRef string `json:"client_ref,omitempty"`
	// Issues lists the issue IDs this conversation is associated with for
	// this round (issue #952 wave-1 contract). The Connector supplies them
	// from its persisted associations; Intake may read these issues' Desk
	// evidence within the conversation's own visibility. Older single-issue
	// callers send the one bound ID; empty means the round carries no
	// association (pre-#952 callers keep the legacy create/reuse flow).
	// The Connector stays the single source of the association; the model
	// can neither add nor widen it.
	Issues []string `json:"issues,omitempty"`
	Ack    []string
	// Capabilities names the additive transport capabilities the caller can
	// interpret (see CapabilityProposalScope). An empty list is the legacy
	// single-draft caller; Intake must fail closed instead of returning a
	// multi-item scope or executing only its first item.
	Capabilities []string `json:"capabilities,omitempty"`
	// ProposalScope carries the current multi-item scope context into a
	// follow-up, confirm or start round. It is the versioned snapshot from a
	// previous response's ProposalScope (callers treat it as immutable); the
	// existing single-item Pending/Confirm representation is unchanged.
	ProposalScope *ProposalScope `json:"proposal_scope,omitempty"`

	// SessionKey (#999) opts this round into a shared native-session
	// boundary instead of the caller conversation's own scope: a Feishu
	// group topic (bot, chat, topic root) shares one durable discussion
	// memory across its members. The Connector derives it only from the
	// persisted, bot-attributed group-topic conversation; p2p and Web
	// rounds never set it. It keys session reuse and per-scope round
	// serialization only — never archive reads, which stay bound to the
	// caller's own IntakeScope below.
	SessionKey string `json:"session_key,omitempty"`
	// SharedMemory (#999) is the Connector-rendered, provably disclosable
	// transcript of the shared SessionKey boundary: same-topic member
	// messages and group-visible assistant replies only, each labelled with
	// a bounded speaker tail and text-clipped, no attachments and never any
	// member's private archive, drafts or materials. It is the bootstrap
	// source for a newly created or rebuilt shared session; a member's
	// private archive never enters the shared session through it.
	SharedMemory []Message `json:"shared_memory,omitempty"`
	// SharedRebuild (#999) asks Intake to discard the shared session's
	// current generation and re-bootstrap from SharedMemory on this round:
	// the Connector keeps its pending-disclosure flag until a round's
	// explicit raw model output is confirmed delivered exactly, durably
	// recorded as that same public text, and free of truncation/replacement.
	// Any failed, unconfirmed, replaced, truncated or old/ambiguous-source
	// round therefore asks the next member's round to discard the generated
	// native memory instead of resuming undisclosed output.
	// It is a one-shot flag: the Connector clears it after attaching it to
	// exactly one request. Per-conversation rounds never set it.
	SharedRebuild bool `json:"shared_rebuild,omitempty"`
	// SharedIssues (#999) lists the issue IDs the Connector itself confirmed
	// disclosed to this exact shared topic: each one is backed by a
	// confirmed-delivered ledger entry carrying the structured issue id (an
	// issue-bound card, or an assistant reply sent as that issue's system
	// receipt), never by chat text. It is the structured trust basis for
	// a shared round's association section and controlled relay targets;
	// an issue a member merely mentions in chat — or one privately
	// associated but never carded into the topic — never appears here.
	SharedIssues []string `json:"shared_issues,omitempty"`
	// DeliverySnapshots (#958) carries the Connector's own settled start-
	// group delivery-fact snapshots: the confirmed per-item evidence payload
	// (test basis, model identity, PR version anchor), bound to the exact
	// delivered version (group, project, issue, version are on every
	// evidence entry). It lets a later follow-up answer about an earlier
	// delivered version even after the history window was trimmed. The
	// Connector is the single source: only groups it durably settled may
	// appear, the payload carries only the round's authorized issues' facts
	// (on a shared round, only the topic-disclosed intersection), and Intake
	// re-filters every entry against its own authorization, so a forged
	// field can never widen what this round sees. No other item's title,
	// diagnostic or summary text travels: the payload is the minimal fact
	// set the version read-back needs. Entries carry no attachments and no
	// private conversation material.
	DeliverySnapshots []SettledDelivery `json:"delivery_snapshots,omitempty"`
}

// SettledDelivery is one settled start group's snapshot (#958): the
// minimal group binding (group ID, settle time) plus the confirmed
// per-item evidence of only the round's authorized issues. Every evidence
// entry itself re-states the group/version/project binding, so the read-
// back never depends on a summary that could carry other members' facts.
type SettledDelivery struct {
	GroupID  string                          `json:"group_id"`
	At       time.Time                       `json:"at"`
	Evidence []protocol.DeliveryItemEvidence `json:"evidence,omitempty"`
}

// AssociatedIssues returns the round's associated issue IDs, deduplicated
// and without empty entries, in first-seen order. Empty for a round with
// no association.
func (q Request) AssociatedIssues() []string {
	seen := map[string]bool{}
	var ids []string
	for _, id := range q.Issues {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// Event resolves the current-event identity of this round. An explicit
// Trigger wins; a zero Trigger falls back to the legacy Start flag so old
// callers keep their behaviour unchanged.
func (q Request) Event() string {
	if q.Trigger.valid() {
		return q.Trigger.Kind
	}
	if q.Start {
		return TriggerStart
	}
	return TriggerMessage
}

// TriggerMessageID is the Message.ID of the triggering user message for a
// TriggerMessage round; empty for a start round or an unidentified legacy
// message.
func (q Request) TriggerMessageID() string {
	if q.Event() == TriggerMessage {
		return q.Trigger.MessageID
	}
	return ""
}

type Response struct {
	Question string
	// ModelReply reports that Question is the complete raw output of this
	// round's model invocation, returned verbatim with no system
	// replacement (guard message, scope refusal, relay clarification, stale
	// or gap notice, draft receipt, etc.). It is the native shared-session
	// output provenance (#999): only a round carrying this explicit marker
	// may prove that confirming the delivered reply disclosed the model
	// output. Absent or false — including an older Intake that does not
	// know the field — is ambiguous and never clears the shared-topic
	// pending-disclosure flag; Intake must rebuild the generation from
	// confirmed public ledger content instead.
	ModelReply bool `json:"model_reply,omitempty"`
	Draft      *Draft
	Reuse      string
	Files      []Attachment
	Content    [][]byte
	Conflict   string
	// Ready marks a converged discussion only: the scope is clear with no
	// blocking ambiguity and no draft was produced, so the channel may
	// offer the current round's "开始开发" button. It does not mean the
	// proposer's start intent was independently verified (that is the next
	// phase's separate start-handoff gate) and it is never proof that any
	// issue was created.
	Ready bool `json:"ready,omitempty"`
	// ProposalScope is the complete multi-item proposal for a capable
	// caller (Request.SupportsProposalScope): a confirmable preview when
	// Version >= 1 and Ready is false, or the converged scope context behind
	// the Start entry when Ready is true. Neither state is a creation receipt
	// or an execution-handoff authorization. The legacy single-item
	// Draft/Reuse fields stay intact.
	ProposalScope *ProposalScope `json:"proposal_scope,omitempty"`
	// Scope is the typed scope disposition of this round for a capable
	// caller (#957): keep vs replace vs paused vs invalidated, carrying the
	// authoritative complete scope and — on an authorized start round — the
	// execution handoff to the trusted Connector. It is nil for legacy or
	// incapable callers, whose single-item Draft/Confirm behaviour is
	// unchanged. Never a creation receipt.
	Scope *ScopeOutcome `json:"scope_outcome,omitempty"`
	// Note is the round's controlled handoff request (#999). Nonempty only
	// when the user explicitly asked to relay specified content to one
	// associated issue; the Connector performs the single guarded comment
	// write and reports its verified result.
	Note *RelayNote `json:"note,omitempty"`
}

// RelayNote is one controlled natural-language handoff (#999): the user
// explicitly asked to relay specified content to the team, the target issue
// is one of the round's own associations and both target and content were
// clear, so Intake recorded exactly that content for the Connector to write
// as one desk comment. It carries no identity, credential or draft: the
// Connector re-verifies the association and the content bounds at write
// time, and ordinary questions never produce one.
type RelayNote struct {
	Issue string `json:"issue"`
	Text  string `json:"text"`
}

func ValidURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && (u.Path == "" || u.Path == "/")
}
func DraftHint(d *DraftView) string {
	if len(d.Duplicates) == 0 {
		return "\n可以继续讨论，确定后直接告诉我是否开工。"
	}
	var ids []string
	for _, dup := range d.Duplicates {
		ids = append(ids, "#"+dup.ID+" "+ClipRunes(dup.Title, 40))
	}
	return "\n相似 Issue：" + strings.Join(ids, "、") + "。是沿用已有工单，还是单独新建？"
}

func DraftReplyText(d *DraftView) string {
	return fmt.Sprintf("【草稿 v%d】\n标题：%s\n正文：\n%s%s", d.Version, d.Title, d.Body, DraftHint(d))
}
