package intake

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Intake session status values.
const (
	statusProcessing     = "processing"
	statusWriteUnknown   = "write_unknown"
	statusCompleted      = "completed"
	statusCancelled      = "cancelled"
	maxTextBytes         = 16 << 10
	maxIDLen             = 256
	maxAttachmentNameLen = 255
)

// inputKinds are the recognized inbound input kinds.
var inputKinds = map[string]bool{
	"artifact_receipt":   true,
	"approve_issue_edit": true,
	"message":            true, "confirm": true, "pause": true, "cancel": true,
	"resume": true, "reuse": true, "new": true, "delivered": true, "bound": true,
	"binding_conflict": true,
}

// unpack decodes a stored intake row into a session record.
func unpack(row store.IntakeRow) (record, error) {
	var r record
	if len(row.Data) > 0 {
		if err := json.Unmarshal(row.Data, &r); err != nil {
			return record{}, fmt.Errorf("decode intake session %s: %w", row.ID, err)
		}
	}
	if r.Seen == nil {
		r.Seen = map[string]string{}
	}
	if r.Session.ID == "" {
		r.Session.ID = row.ID
	}
	r.PendingMaterials = pendingMaterials(r)
	assignSequences(&r)
	return r, nil
}

// pack encodes a session record into the row, keeping the indexed status
// column in sync with the record. Leaving the states where a backend call
// can be in flight settles any running attempt exactly once, right in the
// same persisted write.
func pack(row *store.IntakeRow, r record) error {
	if r.Session.Status != statusProcessing && r.Session.Status != statusRetrying {
		r.closeRunningRuns(runInterrupted, "会话已离开处理状态，未收到该尝试的完成结果")
	}
	// The parked snapshot only matters while a discussion round is open;
	// once the record settles anywhere else the leftover copy is stale.
	if r.Pending != pendingDiscussion {
		r.Proposal = proposalSnapshot{}
	}
	assignSequences(&r)
	data, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("encode intake session %s: %w", row.ID, err)
	}
	row.Data = data
	row.Status = r.Session.Status
	return nil
}

// digest returns a stable hash of an inbound request payload.
func digest(in Input) string {
	// Input has only JSON-compatible wire fields and cannot fail to encode.
	b, _ := json.Marshal(in)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// inputMessage converts an inbound input into a stored user message.
func inputMessage(in Input) Message {
	return Message{
		ID: in.ID, Role: "user", Text: in.Text, Actor: in.Actor, SentAt: in.SentAt,
		ParentMessageID: in.ParentMessageID, ReplacesMessageID: in.ReplacesMessageID,
		Attachments: in.Attachments,
	}
}

// newSessionID returns a random session identifier.
func newSessionID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate intake session id: %w", err)
	}
	return "in_" + hex.EncodeToString(buf), nil
}

// validAttachmentName rejects path separators and traversal names.
func validAttachmentName(name string) bool {
	if strings.TrimSpace(name) == "" || len(name) > maxAttachmentNameLen || strings.ContainsFunc(name, unicode.IsControl) {
		return false
	}
	if strings.ContainsRune(name, '/') || strings.ContainsRune(name, '\\') {
		return false
	}
	if name == "." || name == ".." {
		return false
	}
	return filepath.Base(name) == name
}

// validateMessage checks an inbound input: stable ID, non-empty content,
// bounded text, and attachment name/size limits.
func validateMessage(in Input) error {
	if len(in.PublishMaterialIDs) != 0 {
		return ErrInvalid
	}
	if in.ID == "" || len(in.ID) > maxIDLen || strings.ContainsAny(in.ID, " \t\r\n") {
		return fmt.Errorf("%w: input id", ErrInvalid)
	}
	if !inputKinds[in.Kind] {
		return fmt.Errorf("%w: input kind %q", ErrInvalid, in.Kind)
	}
	if strings.TrimSpace(in.Text) == "" && len(in.Attachments) == 0 {
		return fmt.Errorf("%w: empty input content", ErrInvalid)
	}
	if len(in.Text) > maxTextBytes {
		return fmt.Errorf("%w: input text too large", ErrInvalid)
	}
	var cumulativeRaw int
	for _, a := range in.Attachments {
		if a.DeliveryState != "" || a.DeliveredMessageID != "" {
			return fmt.Errorf("%w: unexpected outbound attachment metadata", ErrInvalid)
		}
		if a.ID != "" {
			if !validPlatformAnchor(a.ID) || a.DataBase64 != "" || (a.Name != "" && !validAttachmentName(a.Name)) {
				return fmt.Errorf("%w: invalid attachment reference", ErrInvalid)
			}
			continue
		}
		if !validAttachmentName(a.Name) {
			return fmt.Errorf("%w: attachment name %q", ErrInvalid, a.Name)
		}
		if a.DataBase64 == "" {
			return fmt.Errorf("%w: attachment %q has no data", ErrInvalid, a.Name)
		}
		decoded, err := base64.StdEncoding.DecodeString(a.DataBase64)
		if err != nil {
			return fmt.Errorf("%w: attachment %q base64 decode failed", ErrInvalid, a.Name)
		}
		cumulativeRaw += len(decoded)
		if cumulativeRaw > MaxDecodedBytes {
			return fmt.Errorf("%w: attachments exceed %d bytes", ErrInvalid, MaxDecodedBytes)
		}
	}
	return nil
}

// resolveOrigin determines the effective origin and actor for a create
// request. A non-empty owner is a verified web cookie identity; an empty
// owner is a trusted control-token adapter.
func resolveOrigin(owner, key string, req Create) (Origin, Input, error) {
	in := req.Input
	if owner != "" {
		if key == "" || len(key) > maxIDLen || strings.ContainsFunc(key, func(ch rune) bool { return unicode.IsControl(ch) || unicode.IsSpace(ch) }) {
			return Origin{}, in, fmt.Errorf("%w: missing web idempotency key", ErrInvalid)
		}
		derived := Origin{Connector: "web", Conversation: owner + "/" + key, Requester: owner}
		if req.Origin != nil {
			return Origin{}, in, fmt.Errorf("%w: foreign origin", ErrInvalid)
		}
		in.Actor = owner
		return derived, in, nil
	}
	if req.Origin == nil || req.Origin.Connector == "" || req.Origin.Conversation == "" || req.Origin.Requester == "" {
		return Origin{}, in, fmt.Errorf("%w: origin requires connector, conversation and requester", ErrInvalid)
	}
	for _, tok := range []string{req.Origin.Connector, req.Origin.Conversation, req.Origin.Requester} {
		if len(tok) > maxIDLen || strings.ContainsFunc(tok, func(ch rune) bool { return unicode.IsControl(ch) || unicode.IsSpace(ch) }) {
			return Origin{}, in, fmt.Errorf("%w: origin field too long", ErrInvalid)
		}
	}
	if strings.EqualFold(req.Origin.Connector, "web") {
		return Origin{}, in, fmt.Errorf("%w: connector %q is reserved", ErrInvalid, req.Origin.Connector)
	}
	if in.Actor != "" && in.Actor != req.Origin.Requester {
		return Origin{}, in, fmt.Errorf("%w: actor does not match origin requester", ErrInvalid)
	}
	in.Actor = req.Origin.Requester
	return *req.Origin, in, nil
}

// Start opens a new intake session, deduplicating the origin scope. A
// repeated create with the same initial input ID, payload digest, repo and
// owner returns the recorded state; any mismatch conflicts.
func (s *Service) Start(ctx context.Context, owner, key string, req Create) (Session, error) {
	if req.Repo == "" || s.Resolve == nil {
		return Session{}, fmt.Errorf("%w: repo required", ErrInvalid)
	}
	if err := validateMessage(req.Input); err != nil {
		return Session{}, err
	}
	if req.Input.Kind != "message" {
		return Session{}, fmt.Errorf("%w: initial input must be kind message", ErrInvalid)
	}
	origin, input, err := resolveOrigin(owner, key, req)
	if err != nil {
		return Session{}, err
	}
	if !validPlatformAnchor(input.ParentMessageID) || input.ReplacesMessageID != "" || len(input.Decisions) > 0 {
		return Session{}, fmt.Errorf("%w: message anchor", ErrInvalid)
	}
	inDigest := digest(input)
	replay := func(row store.IntakeRow) (Session, error) {
		r, err := unpack(row)
		if err != nil {
			return Session{}, err
		}
		if row.Owner == owner && strings.EqualFold(row.Repo, strings.TrimSpace(req.Repo)) &&
			len(r.Messages) > 0 && r.Messages[0].ID == input.ID && r.Seen[input.ID] == inDigest {
			return r.snapshot().Session, nil
		}
		return Session{}, store.ErrConflict
	}
	row, err := s.DB.ReadIntakeByOrigin(ctx, origin.Connector, origin.Conversation)
	if err == nil {
		return replay(row)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return Session{}, err
	}
	repo, err := s.Resolve(ctx, req.Repo)
	if err != nil {
		return Session{}, fmt.Errorf("resolve intake repository: %w", err)
	}
	if !repo.Enabled {
		return Session{}, fmt.Errorf("%w: repository is not enabled", ErrInvalid)
	}
	var sess Session
	err = s.DB.Change(ctx, func(tx *store.Tx) error {
		row, err := tx.IntakeByOrigin(origin.Connector, origin.Conversation)
		if err == nil {
			sess, err = replay(row)
			return err
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		id, err := newSessionID()
		if err != nil {
			return err
		}
		if owner != "" {
			input.SentAt = nowMilli()
		}
		r := record{
			Session: Session{
				ID:               id,
				Repo:             repo.Repo,
				Revision:         1,
				Status:           statusProcessing,
				Origin:           &origin,
				Messages:         []Message{inputMessage(input)},
				SpecRevision:     1,
				SpecEnabled:      repo.RequireSpec,
				UnanalyzedInputs: 1,
			},
			Seen:    map[string]string{input.ID: inDigest},
			Branch:  repo.BaseBranch,
			Pending: pendingDiscussion,
		}
		if input.CreateOnly && !repo.RequireSpec {
			return ErrInvalid
		}
		r.CreateOnly = input.CreateOnly
		r.markMaterialVersions(input)
		branch, selected, malformed := intakeagent.ParseTargetBranch(input.Text)
		if malformed {
			return ErrInvalid
		}
		if selected && branch != "" {
			r.Branch, r.ExplicitBranch = branch, true
		}
		if !selected && intakeagent.DirectCreate(input.Text) {
			r.ScopeRevision = 1
			r.ApprovedID, r.ApprovedRevision, r.Pending = input.ID, r.Revision, pendingSummary
			r.UnanalyzedInputs = 0
			r.authorizeScope(input.ID, input.Actor)
		}
		row = store.IntakeRow{
			ID:           id,
			Owner:        owner,
			Connector:    origin.Connector,
			Conversation: origin.Conversation,
			Repo:         repo.Repo,
			NextAt:       nowMilli(),
		}
		if err := pack(&row, r); err != nil {
			return err
		}
		if err := tx.InsertIntake(row); err != nil {
			return err
		}
		if err := bindMaterialRefs(tx, row, origin, &input); err != nil {
			return err
		}
		sess = r.snapshot().Session
		return nil
	})
	if err != nil {
		return Session{}, err
	}
	return sess, nil
}

// Get returns an intake session by ID. A non-empty owner is a cookie
// identity: foreign sessions are indistinguishable from missing ones.
func (s *Service) Get(ctx context.Context, owner, id string) (Session, error) {
	row, err := s.DB.ReadIntake(ctx, id)
	if err != nil {
		return Session{}, err
	}
	if row.Owner != owner {
		return Session{}, store.ErrNotFound
	}
	r, err := unpack(row)
	if err != nil {
		return Session{}, err
	}
	return s.specView(ctx, r)
}

// isTerminal reports whether a status ends a session lifecycle.
func isTerminal(status string) bool {
	return status == statusCompleted || status == statusCancelled
}

// List returns intake sessions scoped to a cookie owner, or, for trusted
// adapters, to a connector with an optional exact conversation. With active
// set, only live sessions plus completed-but-unbound sessions are returned;
// an exact conversation query may still return a terminal session.
func (s *Service) List(ctx context.Context, owner, connector, conversation string, active bool) ([]Session, error) {
	if owner == "" && (connector == "" || strings.EqualFold(connector, "web")) {
		return nil, ErrInvalid
	}
	rows, err := s.DB.IntakeRows(ctx, store.IntakeFilter{Owner: owner, Connector: connector, Conversation: conversation, Active: active})
	if err != nil {
		return nil, err
	}
	var out []Session
	for _, row := range rows {
		r, err := unpack(row)
		if err != nil {
			return nil, err
		}
		session, err := s.specView(ctx, r)
		if err != nil {
			return nil, err
		}
		out = append(out, session)
	}
	return out, nil
}

// canonicalIssueKey validates a `repo#number` issue key against a resolved
// repo and returns its canonical form.
func canonicalIssueKey(repo config.Repo, issueKey string) (string, error) {
	prefix, num, ok := strings.Cut(issueKey, "#")
	n, err := strconv.Atoi(num)
	if !ok || !strings.EqualFold(prefix, repo.Repo) || err != nil || n <= 0 || num != strconv.Itoa(n) {
		return "", fmt.Errorf("%w: issue key must identify an issue in the requested repository", ErrInvalid)
	}
	return repo.Repo + "#" + num, nil
}

// Pending reports whether an unbound Feishu intake session is currently
// creating or awaiting the result of the given issue: in-flight writes and
// unknown write outcomes count, as does a known result until binding is
// recorded. No remote GitHub read is performed.
func (s *Service) Pending(ctx context.Context, repoKey, issueKey string) (bool, error) {
	if repoKey == "" || s.Resolve == nil {
		return false, fmt.Errorf("%w: repo required", ErrInvalid)
	}
	repo, err := s.Resolve(ctx, repoKey)
	if err != nil {
		return false, fmt.Errorf("resolve repo %s: %w", repoKey, err)
	}
	canonical, err := canonicalIssueKey(repo, issueKey)
	if err != nil {
		return false, err
	}
	return s.DB.IntakeWritesPending(ctx, repo.Repo, canonical)
}

// nowMilli returns the current wall clock in Unix milliseconds.
func nowMilli() int64 { return time.Now().UnixMilli() }
