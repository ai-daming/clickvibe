package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// Private intake archive contract (#641) --------------------------------
//
// Everything a pre-issue private conversation produced — original Web or
// Feishu messages, every draft version, confirmations/refusals and the
// resulting Issue binding, and every Intake model call with its raw input
// and output, tool results, materials read, native session evidence,
// judgment and usage — is archived under the Server, keyed by the
// conversation it belongs to.
//
// Visibility follows the original conversation exactly: only a read with
// the same scope can return the records or attachment bytes. Binding the
// history to an Issue is provenance only and never widens that scope;
// there is no Issue-facing read of private bodies. The contract is shared
// so Connector (conversation, draft, decision and attachment capture) and
// Intake (model-call capture) can wire independently against the same
// Server persistence.

// Intake channels. A scope names exactly one of them.
const (
	IntakeChannelWeb    = "web"
	IntakeChannelFeishu = "feishu"
)

// Intake record kinds. Message is one original conversation message, draft
// one draft version, call one actual Intake model invocation, decision one
// confirmation/refusal or actual Issue outcome, and attachment one archived
// original referenced by digest.
const (
	IntakeKindMessage    = "message"
	IntakeKindDraft      = "draft"
	IntakeKindCall       = "call"
	IntakeKindDecision   = "decision"
	IntakeKindAttachment = "attachment"
)

// IntakeScope is the private-visibility identity of one pre-issue
// conversation. It mirrors the connector conversation identity: channel,
// conversation ID, user, project and, for Feishu, the chat plus the app
// (Bot) and topic root when present. Two scopes are the same conversation
// only when every field matches; there is no cross-conversation lookup.
type IntakeScope struct {
	Channel      string `json:"channel"`
	Conversation string `json:"conversation"`
	User         string `json:"user,omitempty"`
	Project      string `json:"project,omitempty"`
	Chat         string `json:"chat,omitempty"`
	Bot          string `json:"bot,omitempty"`
	Root         string `json:"root,omitempty"`
}

// IntakeRecord is one archived private fact. Key is client-supplied and
// unique within the conversation (for example a message ID, a draft
// version or a call sequence); re-submitting the same key with the same
// content is a no-op and with different content is a conflict — archival
// retries never duplicate facts or rewrite the original. Facts are kept
// under one kind only: original messages, drafts, model judgments,
// confirmations/Issue results and attachment references stay separate.
// Missing honestly marks a fact whose original no longer exists anywhere
// ("only history that is still there is kept"); it may stand alone as a
// gap marker or accompany the surviving part of the fact.
type IntakeRecord struct {
	Scope      IntakeScope       `json:"scope"`
	Key        string            `json:"key"`
	Kind       string            `json:"kind"`
	Time       string            `json:"time,omitempty"` // when the fact happened, client clock
	Seq        int64             `json:"seq"`            // client-side conversation order; readers sort by it
	Missing    string            `json:"missing,omitempty"`
	Message    *IntakeMessage    `json:"message,omitempty"`
	Draft      *IntakeDraft      `json:"draft,omitempty"`
	Call       *IntakeCall       `json:"call,omitempty"`
	Decision   *IntakeDecision   `json:"decision,omitempty"`
	Attachment *IntakeAttachment `json:"attachment,omitempty"`
}

// IntakeMessage is one original conversation message. Direction is "in"
// for user input and "out" for assistant/server replies. Attachments lists
// the attachment record keys of this same conversation. Raw is the native
// session reference (session id or the captured original reference) when
// one exists, absent otherwise — never fabricated.
type IntakeMessage struct {
	Direction   string   `json:"direction"`
	Sender      string   `json:"sender,omitempty"`
	Text        string   `json:"text"`
	Attachments []string `json:"attachments,omitempty"`
	Raw         string   `json:"raw,omitempty"`
}

// IntakeDuplicate is one similar open Issue listed at draft time.
type IntakeDuplicate struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
}

// IntakeDraft is one immutable draft version snapshot. Confirmation,
// refusal or reuse is recorded separately as an IntakeDecision so the
// original draft content never has to be rewritten.
type IntakeDraft struct {
	Version    int               `json:"version"`
	RequestID  string            `json:"request_id,omitempty"`
	Title      string            `json:"title"`
	Body       string            `json:"body"`
	Duplicates []IntakeDuplicate `json:"duplicates,omitempty"`
}

// IntakeCall is one actual Intake model call, archived as built-in
// evidence: every call is recorded with its raw input and output, tool
// results, materials read and their versions, native session evidence,
// judgment, outcome and usage — with no opt-out, sampling or bypass.
//
// Session, Launch, Attempt, CLI, Model and Native follow the #637 launch
// journal shape so an Intake call is correlated the same way as a Team
// launch: the launch identity leads to the native session file(s), whose
// exact bytes are archived through the attachment byte store — each Native
// digest belongs to an attachment record of the same conversation so it can
// be read back only inside the original scope. NativeSession carries the
// CLI's session identifier when the native record exposes one.
type IntakeCall struct {
	Kind          string           `json:"kind"` // discussion, draft confirm, ready verify, duplicate recheck, ...
	Session       string           `json:"session,omitempty"`
	Launch        int              `json:"launch,omitempty"`
	Attempt       int              `json:"attempt,omitempty"`
	CLI           string           `json:"cli,omitempty"`
	Model         string           `json:"model,omitempty"`
	NativeSession string           `json:"native_session,omitempty"`
	Native        []JournalEntry   `json:"native,omitempty"`
	Input         string           `json:"input"`
	Output        string           `json:"output,omitempty"`
	Tools         []IntakeToolCall `json:"tools,omitempty"`
	Material      []IntakeMaterial `json:"material,omitempty"`
	Decision      string           `json:"decision,omitempty"`
	Outcome       string           `json:"outcome,omitempty"` // ok, error, timeout, ...
	Cause         string           `json:"cause,omitempty"`   // bounded, redacted failure cause
	Usage         IntakeUsage      `json:"usage"`
	// Facts is the per-request usage accounting (#645), one usage.Fact per
	// native provider request observed in the archived session evidence.
	// Each fact cites the archived original (File, Line) it was read from
	// and carries the usage JSON verbatim, so aggregates stay drillable and
	// unknown, missing and true-zero reports stay distinct. Older records
	// without facts stay valid: the aggregate Usage remains authoritative
	// for compatibility and Facts are additive detail.
	Facts []usage.Fact `json:"facts,omitempty"`
	// CredentialSelection (#1194, additive): the redacted record of which
	// credential THIS call actually used, recognized from the launch's real
	// private CLI state (the per-call copy or the conversation's durable
	// generation) right before the CLI started — never from the ambient
	// configuration-credential report. A call without recognized credential
	// evidence carries no selection at all: an unprovable attribution is
	// omitted, never guessed. Old records without the field stay valid.
	CredentialSelection *CredentialSelection `json:"credential_selection,omitempty"`
	// DraftVersion and Issue tie the judgment to the draft version it
	// produced and the Issue it led to (empty when none). They are
	// provenance only: they never widen read access.
	DraftVersion int    `json:"draft_version,omitempty"`
	Issue        string `json:"issue,omitempty"`
}

// IntakeToolCall is one tool invocation and result inside a model call.
type IntakeToolCall struct {
	Name   string `json:"name"`
	Input  string `json:"input,omitempty"`
	Output string `json:"output"`
}

// IntakeMaterial is one material read during a call, by reference and
// version with the digest of the exact bytes read when known.
type IntakeMaterial struct {
	Ref     string `json:"ref"`
	Version int    `json:"version,omitempty"`
	Digest  string `json:"digest,omitempty"`
}

// IntakeUsage is the usage accounting of one call. Unknown counters stay
// zero rather than being guessed.
type IntakeUsage struct {
	Requests     int   `json:"requests,omitempty"`
	InputTokens  int64 `json:"input_tokens,omitempty"`
	OutputTokens int64 `json:"output_tokens,omitempty"`
}

// IntakeDecision is a confirmation, refusal/reuse/start action or the
// actual Issue creation outcome, kept separate from model judgment.
// Action names what was decided (confirm, refuse, reuse, start, create);
// Outcome records what actually took effect (created, reused, refused,
// pending, write_unknown, ...); Issue is set only when an Issue is known.
type IntakeDecision struct {
	Action       string `json:"action"`
	Actor        string `json:"actor,omitempty"`
	DraftVersion int    `json:"draft_version,omitempty"`
	Issue        string `json:"issue,omitempty"`
	RequestID    string `json:"request_id,omitempty"`
	Outcome      string `json:"outcome,omitempty"`
	Text         string `json:"text,omitempty"`
}

// IntakeAttachmentMeta is caller-supplied metadata for an archived
// attachment. The digest and exact byte count are computed by the Server
// from the stored bytes, never self-reported.
type IntakeAttachmentMeta struct {
	Name        string `json:"name,omitempty"`
	ContentType string `json:"content_type,omitempty"`
}

// IntakeAttachment points at stored attachment or native-session bytes by
// their lowercase SHA-256 digest, plus original metadata when known.
type IntakeAttachment struct {
	Digest      string `json:"digest"`
	Name        string `json:"name,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size,omitempty"`
}

// Contract errors ---------------------------------------------------------

// ErrIntakeScope marks an invalid IntakeScope or read filter: unknown
// channel or kind, missing conversation identity, unsafe cursor or limit.
var ErrIntakeScope = errors.New("invalid intake archive scope or filter")

// ErrIntakeRecord marks a malformed IntakeRecord or an unsupported direct
// write (attachment references are created only by the byte store).
var ErrIntakeRecord = errors.New("invalid intake archive record")

// ErrIntakeKeyConflict marks a re-submission of an already archived key
// with different content. The original stays authoritative.
var ErrIntakeKeyConflict = errors.New("intake archive key conflict")

// ErrIntakeForbidden marks a read outside the record's original
// conversation scope — a different conversation, user, project reader or
// an Issue binding — which can never fetch private bodies or attachments.
var ErrIntakeForbidden = errors.New("intake archive outside original conversation scope")

// ErrIntakeAttachmentMissing marks an attachment referenced by this
// conversation's archive whose bytes are no longer present on disk.
var ErrIntakeAttachmentMissing = errors.New("intake archive attachment missing")

// IntakeArchiver is the write capability Connector and Intake wire
// against. Archiving is idempotent per (scope, key): see IntakeRecord.
type IntakeArchiver interface {
	ArchiveIntake(ctx context.Context, r IntakeRecord) error
}

// IntakeAttachmentStore archives original bytes once by digest together
// with their attachment record, and reads them back only inside their
// original conversation scope.
type IntakeAttachmentStore interface {
	ArchiveIntakeAttachment(ctx context.Context, scope IntakeScope, key string, meta IntakeAttachmentMeta, r io.Reader) (IntakeAttachment, error)
	IntakeAttachment(ctx context.Context, scope IntakeScope, digest string) ([]byte, error)
}

// IntakeArchiveFilter selects archived facts of exactly one conversation
// scope; every identity field must match, there is no cross-conversation
// or cross-project query by design. Kind narrows to one record kind;
// FromSeq is a turn bound (#949): only records with Seq >= FromSeq are
// returned, so a round can read back the history and evidence scoped to
// its own turn (the triggering ArchiveSeq base) without pulling earlier
// turns. After is an opaque cursor (a record Key) excluding itself; Limit
// bounds the page. Readers sort by Seq then Key, oldest first.
type IntakeArchiveFilter struct {
	Scope   IntakeScope `json:"scope"`
	Kind    string      `json:"kind,omitempty"`
	Key     string      `json:"key,omitempty"` // exact record key within the same scope
	Limit   int         `json:"limit,omitempty"`
	After   string      `json:"after,omitempty"`
	FromSeq int64       `json:"from_seq,omitempty"`
}

// IntakeArchiveReader is the additive read capability over archived
// private facts. Like BoardReadReader it is optional: a Server without it
// simply offers no read-back, and nothing in the execution path depends
// on it.
type IntakeArchiveReader interface {
	IntakeRecords(ctx context.Context, f IntakeArchiveFilter) ([]IntakeRecord, error)
}

// IntakeArchive is the complete shared capability Connector and Intake
// can wire against. The Server implements it; a remote Intake client may
// implement the same interface over authenticated callbacks.
type IntakeArchive interface {
	IntakeArchiver
	IntakeAttachmentStore
	IntakeArchiveReader
}

// Valid checks the scope identity.
func (s IntakeScope) Valid() error {
	if s.Channel != IntakeChannelWeb && s.Channel != IntakeChannelFeishu {
		return ErrIntakeScope
	}
	if s.Conversation == "" {
		return ErrIntakeScope
	}
	return nil
}

// ValidIntakeDigest reports whether s is a lowercase 64-hex SHA-256
// digest as used by archived attachments and native-session originals.
func ValidIntakeDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func validIntakeKind(kind string) bool {
	switch kind {
	case IntakeKindMessage, IntakeKindDraft, IntakeKindCall, IntakeKindDecision, IntakeKindAttachment:
		return true
	}
	return false
}

// Validate checks the record envelope, kind/payload separation and the
// payload constraints that readers and the idempotency check rely on.
func (r IntakeRecord) Validate() error {
	if err := r.Scope.Valid(); err != nil {
		return err
	}
	if r.Key == "" || r.Seq < 0 || !validIntakeKind(r.Kind) {
		return ErrIntakeRecord
	}
	filled := 0
	if r.Message != nil {
		filled++
	}
	if r.Draft != nil {
		filled++
	}
	if r.Call != nil {
		filled++
	}
	if r.Decision != nil {
		filled++
	}
	if r.Attachment != nil {
		filled++
	}
	if filled > 1 {
		return ErrIntakeRecord
	}
	switch r.Kind {
	case IntakeKindMessage:
		if r.Message != nil {
			if r.Message.Direction != "in" && r.Message.Direction != "out" {
				return ErrIntakeRecord
			}
		} else if r.Missing == "" {
			return ErrIntakeRecord
		}
	case IntakeKindDraft:
		if r.Draft != nil {
			if r.Draft.Version < 1 {
				return ErrIntakeRecord
			}
		} else if r.Missing == "" {
			return ErrIntakeRecord
		}
	case IntakeKindCall:
		if r.Call != nil {
			if r.Call.Kind == "" || r.Call.Usage.Requests < 0 ||
				r.Call.Usage.InputTokens < 0 || r.Call.Usage.OutputTokens < 0 {
				return ErrIntakeRecord
			}
		} else if r.Missing == "" {
			return ErrIntakeRecord
		}
	case IntakeKindDecision:
		if r.Decision != nil {
			if r.Decision.Action == "" {
				return ErrIntakeRecord
			}
		} else if r.Missing == "" {
			return ErrIntakeRecord
		}
	case IntakeKindAttachment:
		if r.Attachment != nil {
			if !ValidIntakeDigest(r.Attachment.Digest) || r.Attachment.Size < 0 {
				return ErrIntakeRecord
			}
		} else if r.Missing == "" {
			return ErrIntakeRecord
		}
	}
	if filled == 0 && r.Missing == "" {
		return ErrIntakeRecord
	}
	return nil
}

// SameContent reports whether two records carry the same fact, judged on
// everything the sender supplied. Canonical JSON normalises omitted empty
// slices the same way the stored archive does, so an identical retry after
// a JSON round trip never looks like a conflict while any changed field
// does.
func (r IntakeRecord) SameContent(o IntakeRecord) bool {
	a, err := json.Marshal(r)
	if err != nil {
		return false
	}
	b, err := json.Marshal(o)
	if err != nil {
		return false
	}
	return bytes.Equal(a, b)
}

// Validate checks the read filter. An empty Kind selects every kind.
func (f IntakeArchiveFilter) Validate() error {
	if err := f.Scope.Valid(); err != nil {
		return err
	}
	if f.Limit < 0 || f.FromSeq < 0 {
		return ErrIntakeScope
	}
	if f.Kind != "" && !validIntakeKind(f.Kind) {
		return ErrIntakeScope
	}
	return nil
}
