// Package intake implements the conversation intake core shared by the
// Feishu bridge and the daemon: wire types, session records, and the
// lifecycle state machine.
package intake

import (
	"context"
	"errors"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/leadsession"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Errors returned for malformed intake requests.
var ErrInvalid = errors.New("intake: invalid request")

// Limits for inbound intake payloads.
const (
	// MaxDecodedBytes bounds a single decoded attachment payload.
	MaxDecodedBytes = 20 << 20
	// MaxJSONBytes bounds the raw intake JSON body.
	MaxJSONBytes = 30 << 20
)

// Origin identifies where an intake conversation came from.
type Origin struct {
	Connector    string `json:"connector"`
	Conversation string `json:"conversation"`
	Requester    string `json:"requester"`
}

// Attachment is a single inbound file carried alongside an input.
type Attachment struct {
	DeliveryState      string `json:"delivery_state,omitempty"`
	DeliveredMessageID string `json:"delivered_message_id,omitempty"`
	Name               string `json:"name"`
	ContentType        string `json:"content_type"`
	DataBase64         string `json:"data_base64,omitempty"`
	ID                 string `json:"id,omitempty"`
}

// Input is an inbound message from a connector.
type Input struct {
	PublishMaterialIDs []string `json:"publish_material_ids,omitempty"`
	ArtifactID         string   `json:"artifact_id,omitempty"`
	DeliveryState      string   `json:"delivery_state,omitempty"`
	CreateOnly         bool     `json:"create_only,omitempty"`
	MentionsOthers     bool     `json:"mentions_others,omitempty"`

	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Actor      string `json:"actor"`
	Text       string `json:"text"`
	DeliveryID string `json:"delivery_id"`
	Revision   int64  `json:"revision"`
	SentAt     int64  `json:"sent_at"`
	// ParentMessageID is the Feishu message the inbound reply explicitly
	// quotes or answers; it stays empty for an ordinary same-thread reply.
	// The Feishu bridge supplies it from the verified platform event.
	ParentMessageID string `json:"parent_message_id,omitempty"`
	// DeliveredMessageID is the platform message ID of the prompt that a
	// delivered callback confirms, reported by the Feishu bridge from its
	// own send receipt. Both anchor fields are optional and omitted when
	// empty so digests of legacy bridge payloads stay stable.
	DeliveredMessageID string `json:"delivered_message_id,omitempty"`
	// ReplacesMessageID names an earlier message of the same requester that
	// this input explicitly corrects or supersedes.
	ReplacesMessageID string `json:"replaces_message_id,omitempty"`
	// Decisions carries optional part-level choices or revocations attached
	// to this message; they only record evidence and never authorize.
	Decisions   []DecisionInput `json:"decisions,omitempty"`
	Attachments []Attachment    `json:"attachments"`
}

// Create is the intake request envelope.
type Create struct {
	Repo   string  `json:"repo"`
	Origin *Origin `json:"origin"`
	Input  Input   `json:"input"`
}

// Message is a stored conversation turn.
type Message struct {
	ID          string       `json:"id"`
	Role        string       `json:"role"`
	Text        string       `json:"text"`
	Actor       string       `json:"actor"`
	SentAt      int64        `json:"sent_at"`
	Attachments []Attachment `json:"attachments"`
	// Sequence numbers transcript turns from 1 in accounting order,
	// assistant messages included; it is derived for records stored
	// before this field existed.
	Sequence int64 `json:"sequence"`
	// ParentMessageID is the message this turn explicitly quotes or
	// answers; ReplacesMessageID is the earlier message it corrects.
	ParentMessageID   string `json:"parent_message_id,omitempty"`
	ReplacesMessageID string `json:"replaces_message_id,omitempty"`
	MentionsOthers    bool   `json:"mentions_others,omitempty"`
}

// Run is one persisted backend attempt of a lifecycle phase. Configured
// identity (backend/provider/model) is recorded at start; the actually used
// model and terminal token counts are filled only when the backend reports
// them, staying nil/empty when unknown. Cause is a bounded, secret-redacted
// diagnostic; raw provider output is never persisted.
type Run struct {
	Phase       string `json:"phase"`
	Status      string `json:"status"`
	StartedAt   int64  `json:"started_at"`
	FinishedAt  int64  `json:"finished_at,omitempty"`
	Backend     string `json:"backend,omitempty"`
	Provider    string `json:"provider,omitempty"`
	Model       string `json:"model,omitempty"`
	ActualModel string `json:"actual_model,omitempty"`
	TokensIn    *int   `json:"tokens_in,omitempty"`
	TokensOut   *int   `json:"tokens_out,omitempty"`
	Cause       string `json:"cause,omitempty"`
}

// Session is the public view of an intake conversation.
type Session struct {
	SpecEnabled  bool   `json:"spec_enabled,omitempty"`
	SpecStatus   string `json:"spec_status,omitempty"`
	SpecSummary  string `json:"spec_summary,omitempty"`
	SpecQuestion string `json:"spec_question,omitempty"`
	CreateOnly   bool   `json:"create_only,omitempty"`

	ID          string    `json:"id"`
	Repo        string    `json:"repo"`
	Status      string    `json:"status"`
	DeliveryID  string    `json:"delivery_id"`
	IssueKey    string    `json:"issue_key"`
	IssueURL    string    `json:"issue_url"`
	IssueReused bool      `json:"issue_reused,omitempty"`
	Error       string    `json:"error"`
	Origin      *Origin   `json:"origin"`
	Revision    int64     `json:"revision"`
	Messages    []Message `json:"messages"`
	Actions     []string  `json:"actions"`
	// Runs records per-attempt backend telemetry, newest last. Sessions
	// persisted before this field decode with a nil value.
	Runs []Run `json:"runs,omitempty"`
	// ScopeRevision versions the last confirmed business scope and moves
	// only on a new authorization; SpecRevision versions the effective
	// spec input. Both move independently of Revision.
	ScopeRevision int64 `json:"scope_revision"`
	SpecRevision  int64 `json:"spec_revision"`
	// UnanalyzedInputs counts inputs parked for analysis and
	// PendingMaterials counts unverified material versions; both block a
	// stale result from passing SpecInputCurrent.
	UnanalyzedInputs int              `json:"unanalyzed_inputs,omitempty"`
	PendingMaterials int              `json:"pending_materials,omitempty"`
	Decisions        []DecisionRecord `json:"decisions,omitempty"`
	Materials        []MaterialEntry  `json:"materials,omitempty"`
}

// Service wires intake handling to persistent storage and repo resolution.
type Service struct {
	renderPreview   func(context.Context, []byte) ([]byte, error)
	DB              *store.Store
	Resolve         func(context.Context, string) (config.Repo, error)
	LookupIssue     IssueLookup
	ApplyTaskAction func(context.Context, *store.Tx, string, string, string, []byte) (store.Task, error)
	Scan            func(string)
}

// New builds a Service over db using resolve to map repos.
func New(db *store.Store, resolve func(context.Context, string) (config.Repo, error)) *Service {
	return &Service{DB: db, Resolve: resolve}
}

// record is the private, persisted form of a session with bookkeeping state.
type record struct {
	// Keep only the displayed business scope, without private chat or delivery instructions.
	ProposedScope           string `json:"proposed_scope,omitempty"`
	ConfirmedOfferID        string `json:"confirmed_offer_id,omitempty"`
	DiscussionControlStatus string `json:"discussion_control_status,omitempty"`
	Session                 `json:",inline"`
	PublishMaterialIDs      []string        `json:"publish_material_ids,omitempty"`
	Buffered                []bufferedInput `json:"buffered_inputs,omitempty"`
	IssueEdit               *issueEdit      `json:"issue_edit,omitempty"`

	Seen        map[string]string `json:"seen"`
	DeliveredAt int64             `json:"delivered_at"`
	// DeliveredMessageID is the platform anchor of the prompt currently
	// offered, as reported on its delivered callback. It lets an explicit
	// reply be tied to that prompt; superseded or unknown anchors cannot
	// authorize.
	DeliveredMessageID string            `json:"delivered_message_id,omitempty"`
	ApprovedID         string            `json:"approved_id"`
	ApprovedRevision   int64             `json:"approved_revision"`
	Branch             string            `json:"branch"`
	ExplicitBranch     bool              `json:"explicit_branch"`
	Attempts           int               `json:"attempts"`
	Writing            bool              `json:"writing"`
	WritePhase         string            `json:"write_phase,omitempty"`
	UploadKey          string            `json:"upload_key,omitempty"`
	Assets             map[string]string `json:"assets,omitempty"`
	Bound              bool              `json:"bound"`
	BindingConflict    bool              `json:"binding_conflict"`
	// Pending Issue-create journal. Every field below is persisted before
	// the create POST and kept until the outcome is durably settled, so a
	// resume can never regenerate a changed draft and an unknown outcome can
	// be reconciled with the exact recorded evidence. CreateApprovedID and
	// CreateApprovedRevision bind the dispatchable payload to the exact
	// originating approval: a later approval (scope change) can never send
	// the old body under its authority.
	CreateMarker       string `json:"create_marker,omitempty"`
	CreateTitle        string `json:"create_title,omitempty"`
	CreateBody         string `json:"create_body,omitempty"`
	CreateRepo         string `json:"create_repo,omitempty"`
	CreateBranch       string `json:"create_branch,omitempty"`
	CreateDispatchedAt int64  `json:"create_dispatched_at,omitempty"`
	CreateApprovedID   string `json:"create_approved_id,omitempty"`
	// CreateApprovedRevision pairs with CreateApprovedID; the administrator
	// verified same-scope reopen carries both forward atomically.
	CreateApprovedRevision int64 `json:"create_approved_revision,omitempty"`
	// CreateAttempts counts automatic dispatch attempts consumed by this
	// operation. CreateUnsent is the nothing-has-been-sent guard: it is set
	// only when a dispatch positively never began — the adapter's typed
	// pre-send failure, or an admission stop before the POST — and a journal
	// with a recorded dispatch time but no unsent proof can never dispatch
	// again; it must reconcile as unknown. LookedUp records that the
	// automated bounded marker reconciliation read already completed for
	// this unknown outcome, so restarts never loop the read.
	CreateAttempts  int    `json:"create_attempts,omitempty"`
	CreateUnsent    bool   `json:"create_unsent,omitempty"`
	LookedUp        bool   `json:"create_looked_up,omitempty"`
	DuplicateNumber int    `json:"duplicate_number"`
	DuplicateChoice string `json:"duplicate_choice"`
	Pending         string `json:"pending"`
	OfferAt         int64  `json:"offer_at"`
	Preflight       bool   `json:"preflight"`
	PreflightAt     int64  `json:"preflight_at"`
	// Requirement record bookkeeping: the parked proposal snapshot from the
	// last usable offer or approval, the append-only decision evidence and
	// the per-version material references. Session-level versions and the
	// unanalyzed count live on the embedded Session; missing fields decode
	// as unknown.
	Proposal proposalSnapshot `json:"proposal,omitempty"`
	// LeadDraft is the structured issue proposal produced by lead analysis;
	// absent in records persisted before it existed.
	LeadDraft *intakeagent.Draft `json:"lead_draft,omitempty"`
	// NativeLead is the recoverable native lead session reference; private
	// bookkeeping that is never part of the public Session view.
	NativeLead *leadsession.Ref `json:"native_lead,omitempty"`
}

// Pending kind values.
const (
	pendingDiscussion = "discussion"
	pendingSummary    = "summary"
	pendingReuse      = "reuse"
)

// snapshot returns a deep copy of the record safe to expose externally:
// attachment payloads are erased.
func (r *record) snapshot() *record {
	out := *r
	out.Origin = deepCopyOrigin(r.Origin)
	out.Actions = viewActions(*r)
	out.Runs = viewRuns(*r)
	if r.DeliveredAt > 0 {
		out.DeliveryID = ""
	}
	out.Messages = make([]Message, len(r.Messages))
	for i, m := range r.Messages {
		m.Attachments = sanitizeAttachments(m.Attachments)
		for index := range m.Attachments {
			if m.Attachments[index].ID == "" && r.Messages[i].Attachments[index].DataBase64 != "" {
				m.Attachments[index].ID = legacyMaterialID(r.ID, m.ID, index)
			}
		}
		out.Messages[i] = m
	}
	out.UnanalyzedInputs = r.UnanalyzedInputs
	out.Materials = copyMaterials(r.Materials)
	out.PendingMaterials = pendingMaterials(out)
	out.Decisions = copyDecisions(r.Decisions)
	assignSequences(&out)
	return &out
}

func deepCopyOrigin(o *Origin) *Origin {
	if o == nil {
		return nil
	}
	c := *o
	return &c
}

// viewRuns returns an owned copy of the attempt history for external
// projection. Interruption is persisted exactly once by the state machine
// (pack and superseding inputs), never fabricated in the view.
func viewRuns(r record) []Run {
	if len(r.Runs) == 0 {
		return nil
	}
	out := make([]Run, len(r.Runs))
	copy(out, r.Runs)
	return out
}

func sanitizeAttachments(in []Attachment) []Attachment {
	if in == nil {
		return nil
	}
	out := make([]Attachment, len(in))
	for i, a := range in {
		a.DataBase64 = ""
		out[i] = a
	}
	return out
}
