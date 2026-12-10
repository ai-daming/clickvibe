// Package intake implements the conversation intake core shared by the
// Feishu bridge and the daemon: wire types, session records, and the
// lifecycle state machine.
package intake

import (
	"context"
	"errors"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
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
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	DataBase64  string `json:"data_base64,omitempty"`
}

// Input is an inbound message from a connector.
type Input struct {
	ID          string       `json:"id"`
	Kind        string       `json:"kind"`
	Actor       string       `json:"actor"`
	Text        string       `json:"text"`
	DeliveryID  string       `json:"delivery_id"`
	Revision    int64        `json:"revision"`
	SentAt      int64        `json:"sent_at"`
	Attachments []Attachment `json:"attachments"`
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
}

// Service wires intake handling to persistent storage and repo resolution.
type Service struct {
	DB          *store.Store
	Resolve     func(context.Context, string) (config.Repo, error)
	LookupIssue IssueLookup
	Scan        func(string)
}

// New builds a Service over db using resolve to map repos.
func New(db *store.Store, resolve func(context.Context, string) (config.Repo, error)) *Service {
	return &Service{DB: db, Resolve: resolve}
}

// record is the private, persisted form of a session with bookkeeping state.
type record struct {
	Session `json:",inline"`

	Seen             map[string]string `json:"seen"`
	DeliveredAt      int64             `json:"delivered_at"`
	ApprovedID       string            `json:"approved_id"`
	ApprovedRevision int64             `json:"approved_revision"`
	Branch           string            `json:"branch"`
	ExplicitBranch   bool              `json:"explicit_branch"`
	Attempts         int               `json:"attempts"`
	Writing          bool              `json:"writing"`
	WritePhase       string            `json:"write_phase,omitempty"`
	UploadKey        string            `json:"upload_key,omitempty"`
	Assets           map[string]string `json:"assets,omitempty"`
	Bound            bool              `json:"bound"`
	BindingConflict  bool              `json:"binding_conflict"`
	DuplicateNumber  int               `json:"duplicate_number"`
	DuplicateChoice  string            `json:"duplicate_choice"`
	Pending          string            `json:"pending"`
	OfferAt          int64             `json:"offer_at"`
	Preflight        bool              `json:"preflight"`
	PreflightAt      int64             `json:"preflight_at"`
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
		out.Messages[i] = m
	}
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
