package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Outbox is one idempotent Feishu send: replies, notifications, root topic
// messages and CLI-encoded operations such as discovery scans.
type Outbox struct {
	ID             int       `json:"-"`
	Key            string    `json:"key"`
	Bot            string    `json:"bot"`
	ChatID         string    `json:"chat_id"`
	ThreadID       string    `json:"thread_id"`
	RootMessageID  string    `json:"root_message_id"`
	IssueKey       string    `json:"issue_key"`
	MessageID      string    `json:"message_id"`
	Payload        []byte    `json:"payload"`
	Root           bool      `json:"root"`
	FirstAttemptAt time.Time `json:"first_attempt_at"`
	Status         string    `json:"status"`
}

// OutboundPayload is the JSON body carried by an outbox row. The Feishu
// sender layer interprets it to post a text reply with optional mentions,
// an emoji reaction on ReplyTo, or both.
type OutboundPayload struct {
	Text              string            `json:"text,omitempty"`
	MentionOpenIDs    []string          `json:"mention_open_ids,omitempty"`
	Reaction          string            `json:"reaction,omitempty"`
	ReplyTo           string            `json:"reply_to,omitempty"`
	IntakeCard        *IntakeCard       `json:"intake_card,omitempty"`
	AttentionCard     *AttentionCard    `json:"attention_card,omitempty"`
	AttentionDelivery AttentionDelivery `json:"attention_delivery,omitempty"`
	// AttentionNotBeforeMS also identifies the attempt that follows a confirmed throttle.
	AttentionNotBeforeMS int64 `json:"attention_not_before_ms,omitempty"`
	// ScanRepo marks a discovery-scan operation item for the named repo.
	ScanRepo string `json:"scan_repo,omitempty"`
	// ExecutionCardPatchMessageID is the dispatch checkpoint written only by
	// BeginExecutionCardPatch: the Feishu message id a progress-card update
	// row (execution-card or Intake) claimed to PATCH before any network
	// call. Producers never set it; a restarted sender re-verifies it through
	// the same method. The JSON key stays fixed for journaled rows and
	// archived repros.
	ExecutionCardPatchMessageID string `json:"execution_card_patch_message_id,omitempty"`
}

// ErrOutboxSuperseded reports that a newer snapshot of the same anchored
// card already reached the same recipient, topic root and target message (a
// newer scoped confirmed receipt or a newer journaled dispatch checkpoint),
// so an older recovered snapshot must never PATCH over it. It is distinct
// from a storage error and from "already claimed" so callers can resolve a
// superseded row locally — never by replaying a write.
var ErrOutboxSuperseded = errors.New("outbox card patch superseded by a newer delivered snapshot")

// Evidence kinds reported with ErrOutboxSuperseded. Both are bounded,
// secret-free diagnostics.
const (
	supersededByReceipt = "newer confirmed receipt"
	supersededByJournal = "newer journaled dispatch checkpoint"
)

// EffectiveCardPatchRoot mirrors the card sender's topic rule: an ordinary
// row's topic is its payload reply; an execution row falls back to its root
// message id — raw, else the binding root when the raw root is blank.
func EffectiveCardPatchRoot(p OutboundPayload, rawRoot, bindRoot string) string {
	if p.ReplyTo != "" {
		return p.ReplyTo
	}
	if p.IntakeCard != nil && strings.HasPrefix(p.IntakeCard.Anchor, executionCardAnchorPrefix) {
		if rawRoot != "" {
			return rawRoot
		}
		return bindRoot
	}
	return ""
}

// CardPatchRootEligible reports whether a row with effective topic root may
// act on an anchor row: the anchor's durable raw root must equal it, with
// the execution exception for an explicitly blank anchor root on the same
// issue (the root lands with the topic creation receipt).
func CardPatchRootEligible(anchor Outbox, root string, execution bool, issueKey string) bool {
	if anchor.RootMessageID == root {
		return true
	}
	return execution && anchor.RootMessageID == "" && anchor.IssueKey == issueKey
}

// Execution-card dispatch markers: anchors carry executionCardAnchorPrefix
// and their update rows key as <anchor>/update/<event id>.
const (
	executionCardAnchorPrefix = "execution-card:"
	executionCardUpdateInfix  = "/update/"

	// executionCardPatchMarker is the OutboundPayload JSON key of
	// ExecutionCardPatchMessageID; keep it in sync with the struct tag.
	executionCardPatchMarker = "execution_card_patch_message_id"

	// intakeCardMarker is the OutboundPayload JSON key of IntakeCard; keep
	// it in sync with the struct tag.
	intakeCardMarker = "intake_card"
)

// IntakeCard references the first message for a single batch of chat turns.
// Progress updates carry a small cumulative timeline. Final replies reuse
// their existing outbox keys, and can still fall back to a text reply.
type IntakeCard struct {
	Anchor string `json:"anchor"`
	// Phase carries the producer's lifecycle stage inside the payload:
	// "intake" for Intake progress snapshots, or the Daemon task state for
	// execution snapshots (final snapshots included). Intake completion
	// cards leave it empty.
	Phase              string            `json:"phase,omitempty"`
	Timeline           []string          `json:"timeline,omitempty"`
	Workers            []ExecutionWorker `json:"workers,omitempty"`
	ExecutionSteps     []ExecutionStep   `json:"execution_steps,omitempty"`
	OmittedSteps       int               `json:"omitted_steps,omitempty"`
	LastExecutionEvent int64             `json:"last_execution_event,omitempty"`
	WaitingForInput    bool              `json:"waiting_for_input,omitempty"`
	Finished           bool              `json:"finished,omitempty"`
	CardOnly           bool              `json:"card_only,omitempty"`
	// Merged compact-summary inputs (issue #240). Both stay optional so
	// legacy persisted payloads decode unchanged. PRURL is the delivered
	// PR's web URL, empty when the merge landed without one; MergedTitle is
	// the bounded single-line issue title for the compact summary. The
	// sender falls back to the row's Issue URL and label when they are
	// absent.
	PRURL       string `json:"pr_url,omitempty"`
	MergedTitle string `json:"merged_title,omitempty"`
}

type ExecutionStep struct {
	Text  string    `json:"text"`
	At    time.Time `json:"at,omitzero"`
	Since time.Time `json:"since,omitzero"`
	Count int       `json:"count,omitempty"`
	// Notice carries the normalized task/actor identity behind a
	// transport-notice step so accepted consecutive identical notices
	// share one durable group. Ordinary activity and older rows keep the
	// zero value; identity is never guessed.
	Notice ExecutionNotice `json:"notice,omitzero"`
}

// ExecutionNotice identifies the producer of a transport-notice timeline
// step: the persistent worker actor when known, the legacy role/run pair
// otherwise. Actor identity deliberately ignores the run id so one actor
// keeps its group across attempt runs.
type ExecutionNotice struct {
	TaskID  string `json:"task,omitempty"`
	ActorID string `json:"actor,omitempty"`
	Role    string `json:"role,omitempty"`
	RunID   int64  `json:"run,omitempty"`
}

const ExecutionHistoryLimit = 16

type ExecutionWorker struct {
	RunID int64 `json:"run_id"`
	// ActorID/Turn identify the persistent worker actor and its 1-based
	// turn; both are optional so legacy persisted rows decode unchanged and
	// legacy daemon frames keep matching by exact run id. Turn is only
	// recorded when ActorID is known: a legacy attempt never claims an
	// actor turn. Label keeps the known run label so labelless updates can
	// preserve it.
	ActorID   string    `json:"actor_id,omitempty"`
	Turn      int       `json:"turn,omitempty"`
	Label     string    `json:"label,omitempty"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	Activity  string    `json:"activity,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

const outboxColumns = "id,key,bot,chat_id,thread_id,root_message_id,issue_key,message_id,payload,root," +
	"first_attempt_at,status,created_at"

func scanOutbox(row rowScanner) (Outbox, error) {
	return scanOutboxExtra(row)
}

func scanOutboxExtra(row rowScanner, extra ...any) (Outbox, error) {
	var o Outbox
	var root int
	var firstAttempt, created int64
	bindNulls := make([]any, len(extra))
	for i := range bindNulls {
		bindNulls[i] = new(sql.NullString)
	}
	dest := []any{&o.ID, &o.Key, &o.Bot, &o.ChatID, &o.ThreadID, &o.RootMessageID, &o.IssueKey,
		&o.MessageID, &o.Payload, &root, &firstAttempt, &o.Status, &created}
	dest = append(dest, bindNulls...)
	if err := row.Scan(dest...); err != nil {
		return Outbox{}, ifMissing(err)
	}
	for i, ns := range bindNulls {
		if ns.(*sql.NullString).Valid {
			*(extra[i].(*string)) = ns.(*sql.NullString).String
		}
	}
	o.Root = root != 0
	o.FirstAttemptAt = fromMS(firstAttempt)
	return o, nil
}

// OutboxItem looks up a durable receipt by its semantic key.
func (s *Store) OutboxItem(ctx context.Context, key string) (Outbox, error) {
	return scanOutbox(s.db.QueryRowContext(ctx, "SELECT "+outboxColumns+" FROM outbox WHERE key=?", key))
}

// LatestIntakeCardProgress includes unsent snapshots so a final card can
// recover its timeline even when an intermediate update was unavailable.
func (s *Store) LatestIntakeCardProgress(ctx context.Context, anchor string, before int) (Outbox, error) {
	prefix := anchor + "/update/"
	return scanOutbox(s.db.QueryRowContext(ctx, "SELECT "+outboxColumns+" FROM outbox "+
		"WHERE id < ? AND (key=? OR (key >= ? AND key < ?)) ORDER BY id DESC LIMIT 1",
		before, anchor, prefix, anchor+"/update0"))
}

// LatestExecutionCardProgress finds the current snapshot across the first
// card and any cards opened when the task resumed.
func (s *Store) LatestExecutionCardProgress(ctx context.Context, firstAnchor string) (Outbox, error) {
	return scanOutbox(s.db.QueryRowContext(ctx, "SELECT "+outboxColumns+" FROM outbox "+
		"WHERE key=? OR (key >= ? AND key < ?) ORDER BY id DESC LIMIT 1",
		firstAnchor, firstAnchor+"/", firstAnchor+"0"))
}

// effectiveOutboxScopeTx resolves a row's effective recipient and binding
// root inside the transaction. The recipient follows the PendingOutbox rule
// (a non-empty binding for the row's issue wins over the raw columns);
// storage errors propagate.
func effectiveOutboxScopeTx(tx *Tx, item Outbox) (bot, chat, bindRoot string, err error) {
	bot, chat = item.Bot, item.ChatID
	if item.IssueKey != "" {
		binding, err := readBindingTx(tx, item.IssueKey)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return "", "", "", err
		}
		if binding.Bot != "" {
			return binding.Bot, binding.ChatID, binding.RootMessageID, nil
		}
	}
	return bot, chat, "", nil
}

const newerOutboxInRecipient = " FROM outbox o LEFT JOIN thread_bindings b ON b.issue_key = o.issue_key" +
	" WHERE o.id > ? AND COALESCE(NULLIF(b.bot,''),o.bot) = ?" +
	" AND (CASE WHEN COALESCE(b.bot,'') != '' THEN b.chat_id ELSE o.chat_id END) = ?"

// These queries use the same binding root and admission rules as PendingOutbox.
const cardCandidateTopic = ", o.root_message_id, o.issue_key" +
	", CASE WHEN b.bot != '' THEN COALESCE(b.root_message_id,'') ELSE '' END"
const pendingOutboxSelectable = "(o.root = 1 OR o.issue_key = ''" +
	" OR ((o.root_message_id != '' OR b.root_message_id != '')" +
	" AND ((o.bot = '' AND o.chat_id = '') OR (b.bot != '' AND b.chat_id != ''))))"

// HasNewerExecutionCardUpdate checks for a newer snapshot eligible for
// coalescing. item carries the effective recipient from PendingOutbox; the
// effective recipient scope is enforced in SQL, so pending candidates with
// blank stored bot/chat inherit their binding. A candidate must decode to a
// valid update row of the same anchor, be deliverable per PendingOutbox
// while pending, and satisfy the anchor row's root eligibility and the
// current row's effective topic root.
func (s *Store) HasNewerExecutionCardUpdate(ctx context.Context, item Outbox, anchor Outbox, currentRoot string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT o.key, o.payload"+cardCandidateTopic+newerOutboxInRecipient+
		" AND o.key >= ? AND o.key < ?"+
		" AND (o.status != ? OR "+pendingOutboxSelectable+")",
		item.ID, item.Bot, item.ChatID, anchor.Key+executionCardUpdateInfix, anchor.Key+"/update0", OutboxPending)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var candidate Outbox
		var bindRoot string
		if err := rows.Scan(&candidate.Key, &candidate.Payload, &candidate.RootMessageID,
			&candidate.IssueKey, &bindRoot); err != nil {
			return false, err
		}
		p, err := decodeCardPatchUpdate(candidate, candidate.Key)
		if err != nil || p.IntakeCard.Anchor != anchor.Key {
			continue
		}
		candRoot := EffectiveCardPatchRoot(p, candidate.RootMessageID, bindRoot)
		if candRoot != currentRoot || !CardPatchRootEligible(anchor, candRoot, true, candidate.IssueKey) {
			continue
		}
		return true, nil
	}
	return false, rows.Err()
}

// supersedingCardEvidence is the supersession probe the PATCH checkpoint
// transaction runs on a first claim: strictly newer rows (id >) in the same
// effective recipient scope (PendingOutbox rule — binding wins over raw
// columns; an empty effective scope never wildcard-matches) carrying
// evidence for the exact durable target: a confirmed receipt (sent with
// message_id = target) or a journaled checkpoint (pending/parked with the
// decoded marker = target). A sent row with an empty receipt — a definite
// rejection kept its old marker — is never evidence. Candidates are narrowed
// by id, recipient, and the receipt or marker name, must share the current
// row's effective topic root, and — when the durable anchor row exists —
// must also satisfy its root eligibility, including the same-issue
// exception for an execution anchor with a blank root.
func supersedingCardEvidence(tx *Tx, item Outbox, p OutboundPayload, anchor, target string) (string, bool, error) {
	if anchor == "" || strings.TrimSpace(target) == "" {
		return "", false, nil
	}
	effBot, effChat, bindRoot, err := effectiveOutboxScopeTx(tx, item)
	if err != nil {
		return "", false, err
	}
	if effBot == "" || effChat == "" {
		// No effective recipient identity: a scoped match is impossible and
		// a wildcard would be unsound.
		return "", false, nil
	}
	currentRoot := EffectiveCardPatchRoot(p, item.RootMessageID, bindRoot)
	execution := strings.HasPrefix(anchor, executionCardAnchorPrefix)
	anchorRow, err := readOutboxTx(tx, anchor)
	anchorFound := err == nil
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", false, err
	}
	rows, err := tx.Query(
		"SELECT o.key, o.status, o.payload"+cardCandidateTopic+newerOutboxInRecipient+
			" AND ((o.status=? AND o.message_id=?)"+
			" OR (o.status IN (?,?) AND instr(CAST(o.payload AS TEXT), ?) > 0))",
		item.ID, effBot, effChat, OutboxSent, target, OutboxPending, OutboxParked,
		`"`+executionCardPatchMarker+`"`)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		var candidate Outbox
		var candBindRoot string
		if err := rows.Scan(&candidate.Key, &candidate.Status, &candidate.Payload,
			&candidate.RootMessageID, &candidate.IssueKey, &candBindRoot); err != nil {
			return "", false, err
		}
		cp, err := decodeCardPatchUpdate(candidate, candidate.Key)
		if err != nil || cp.IntakeCard.Anchor != anchor {
			continue
		}
		candRoot := EffectiveCardPatchRoot(cp, candidate.RootMessageID, candBindRoot)
		if candRoot != currentRoot {
			continue
		}
		if anchorFound && !CardPatchRootEligible(anchorRow, candRoot, execution, candidate.IssueKey) {
			continue
		}
		if candidate.Status == OutboxSent {
			return supersededByReceipt, true, nil
		}
		if cp.ExecutionCardPatchMessageID == target {
			return supersededByJournal, true, nil
		}
	}
	return "", false, rows.Err()
}

func readOutboxTx(tx *Tx, key string) (Outbox, error) {
	return scanOutbox(tx.QueryRow("SELECT "+outboxColumns+" FROM outbox WHERE key=?", key))
}

// enqueueOutboxTx inserts an outbox item unless its stable semantic key
// already exists; duplicates are silently ignored and reported as false.
func enqueueOutboxTx(tx *Tx, item Outbox, now time.Time) (bool, error) {
	if item.Key == "" {
		return false, errors.New("outbox item requires a stable semantic key")
	}
	if item.IssueKey != "" {
		canonical, err := canonicalIssueKey(item.IssueKey)
		if err != nil {
			return false, fmt.Errorf("enqueue outbox %s: %v", item.Key, err)
		}
		item.IssueKey = canonical
	}
	var seen int
	if err := tx.QueryRow("SELECT COUNT(*) FROM outbox WHERE key=?", item.Key).Scan(&seen); err != nil {
		return false, err
	}
	if seen > 0 {
		return false, nil
	}
	payload := item.Payload
	if payload == nil {
		payload = []byte{}
	}
	_, err := tx.Exec(
		"INSERT INTO outbox (key,bot,chat_id,thread_id,root_message_id,issue_key,message_id,payload,root,"+
			"status,first_attempt_at,created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
		item.Key, item.Bot, item.ChatID, item.ThreadID, item.RootMessageID, item.IssueKey,
		item.MessageID, payload, boolInt(item.Root), OutboxPending, 0, ms(now))
	return err == nil, err
}

// EnqueueOutbox durably queues a Feishu send. Items are deduplicated by
// their stable semantic key; re-enqueueing the same key returns false.
func (s *Store) EnqueueOutbox(ctx context.Context, item Outbox) (bool, error) {
	if item.Key == "" {
		return false, errors.New("outbox item requires a stable semantic key")
	}
	enqueued := false
	err := s.Change(ctx, func(tx *Tx) error {
		inserted, err := enqueueOutboxTx(tx, item, s.now())
		enqueued = inserted
		return err
	})
	return enqueued, err
}

// EnqueueMessageReceipt acknowledges an admitted human message. The key is
// independent of intake or task state, so both routing paths deduplicate.
func (s *Store) EnqueueMessageReceipt(ctx context.Context, bot, chatID, messageID string) error {
	if messageID == "" {
		return nil
	}
	payload, err := json.Marshal(OutboundPayload{Reaction: "OK", ReplyTo: messageID})
	if err != nil {
		return err
	}
	_, err = s.EnqueueOutbox(ctx, Outbox{
		Key: "react:receipt:" + bot + ":" + messageID,
		Bot: bot, ChatID: chatID, Payload: payload,
	})
	return err
}

// PendingOutbox returns eligible pending outbox items in insertion order
// with the thread/root locator auto-filled from the issue binding. The
// eligibility filter is applied before LIMIT via a joined query so blocked
// old rows cannot starve unrelated items. Root records and non-issue items
// have no reply dependency. An issue-specific reply (regardless of whether an
// explicit bot/chat is set) requires an effective reply root — the item's
// own root message id or the binding's — and its recipient scope is
// enforced from the established binding.
func (s *Store) PendingOutbox(ctx context.Context, limit int) ([]Outbox, error) {
	if limit <= 0 {
		return nil, errors.New("limit must be positive")
	}
	now := s.now()
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+outboxPrefix("o.", outboxColumns)+", b.bot, b.chat_id, b.root_message_id, b.thread_id"+
			" FROM outbox o LEFT JOIN thread_bindings b ON b.issue_key = o.issue_key"+
			" WHERE o.status = ?"+
			" AND "+pendingOutboxSelectable+
			" AND "+pendingOutboxAttentionReady+
			" ORDER BY o.id LIMIT ?",
		OutboxPending, ms(now), ms(now.Add(-outboxRetryDeadline)), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Outbox
	for rows.Next() {
		var bindBot, bindChat, bindRoot, bindThread string
		item, err := scanOutboxExtra(rows, &bindBot, &bindChat, &bindRoot, &bindThread)
		if err != nil {
			return nil, err
		}
		if item.IssueKey != "" && bindBot != "" {
			// Enforce the established recipient scope and fill missing
			// locators from the binding.
			item.Bot = bindBot
			item.ChatID = bindChat
			if item.RootMessageID == "" {
				item.RootMessageID = bindRoot
			}
			if item.ThreadID == "" {
				item.ThreadID = bindThread
			}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// BeginOutbox durably marks the start of a Feishu send attempt for the
// item's first attempt and reports eligibility. It returns false when the
// item is not pending or when its retry age reached the deadline, in which
// case the item is parked instead of risking a duplicate send.
func (s *Store) BeginOutbox(ctx context.Context, key string) (bool, error) {
	eligible := false
	err := s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if item.Status != OutboxPending {
			return nil
		}
		now := s.now()
		if item.FirstAttemptAt.IsZero() {
			if _, err := tx.Exec(
				"UPDATE outbox SET first_attempt_at=? WHERE key=? AND status=?",
				ms(now), key, OutboxPending); err != nil {
				return err
			}
			eligible = true
			return nil
		}
		if now.Sub(item.FirstAttemptAt) >= outboxRetryDeadline {
			if _, err := tx.Exec(
				"UPDATE outbox SET status=? WHERE key=? AND status=?",
				OutboxParked, key, OutboxPending); err != nil {
				return err
			}
			return nil
		}
		eligible = true
		return nil
	})
	return eligible, err
}

// stampPayloadMarker adds marker under executionCardPatchMarker to the
// payload's top-level JSON object. Nested values stay json.RawMessage, so
// unknown keys and number literals from older producers survive byte-exact.
func stampPayloadMarker(payload []byte, marker string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, err
	}
	quoted, err := json.Marshal(marker)
	if err != nil {
		return nil, err
	}
	fields[executionCardPatchMarker] = quoted
	return json.Marshal(fields)
}

// removePayloadKeys removes the named top-level keys from the payload's
// JSON object. Nested values stay json.RawMessage, so unknown keys and
// number literals from older producers survive byte-exact.
func removePayloadKeys(payload []byte, keys ...string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, err
	}
	for _, k := range keys {
		delete(fields, k)
	}
	return json.Marshal(fields)
}

// recognizedIntakeAnchor reports whether anchor matches the production
// Intake anchor shape notice:intake:<id>:card:<through> written by
// intakeCardKey in internal/intake/runner.go, with non-empty components.
func recognizedIntakeAnchor(anchor string) bool {
	rest, ok := strings.CutPrefix(anchor, "notice:intake:")
	if !ok {
		return false
	}
	id, through, ok := strings.Cut(rest, ":card:")
	return ok && id != "" && through != ""
}

// decodeCardPatchUpdate decodes the row's payload and verifies it is a
// progress-card update row a sender may PATCH. Two shapes qualify:
//
//   - execution-card updates: an execution-card: anchor whose row key is
//     exactly <anchor>/update/<event id> (strict guard, unchanged);
//   - Intake progress rows: a recognized Intake anchor
//     (notice:intake:<id>:card:<through>) on any non-anchor row — a suffix
//     of the anchor (<anchor>/update/<n>, <anchor>/<suffix> final rows), a
//     reply key (notice:intake:<id>:reply:<through>) or a promote receipt
//     (notify:<issue>:promoted[n]); see internal/intake/runner.go.
//
// Undecodable, non-card, anchor-keyed or otherwise unrecognized rows are
// ErrConflict; callers check the status and the journaled
// ExecutionCardPatchMessageID themselves.
func decodeCardPatchUpdate(item Outbox, key string) (OutboundPayload, error) {
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		return p, fmt.Errorf("%w: execution card patch %s refused: undecodable payload", ErrConflict, key)
	}
	card := p.IntakeCard
	if card == nil {
		return p, fmt.Errorf("%w: execution card patch %s refused: not a progress card row", ErrConflict, key)
	}
	anchor := card.Anchor
	switch {
	case strings.HasPrefix(anchor, executionCardAnchorPrefix):
		if !strings.HasPrefix(item.Key, anchor+executionCardUpdateInfix) {
			return p, fmt.Errorf("%w: execution card patch %s refused: not an update row of an execution card",
				ErrConflict, key)
		}
	case recognizedIntakeAnchor(anchor):
		if item.Key == anchor {
			return p, fmt.Errorf("%w: execution card patch %s refused: an intake anchor row is sent, not patched",
				ErrConflict, key)
		}
	default:
		return p, fmt.Errorf("%w: execution card patch %s refused: not a progress card update row",
			ErrConflict, key)
	}
	return p, nil
}

// BeginExecutionCardPatch is the durable dispatch checkpoint before a
// progress-card PATCH (execution-card <anchor>/update/ rows and any
// non-anchor row of a recognized Intake anchor alike): in one transaction it
// verifies the pending row, refuses a first claim superseded by a newer
// confirmed receipt or journaled checkpoint in the same effective recipient
// scope and durable target (ErrOutboxSuperseded — converting a stale
// text-bearing final to ordinary text first, committed atomically, so a
// failed conversion stays an ordinary storage failure), and CASes the
// payload marker to the target. Only the first claim returns true; the same
// target re-verifies read-only false; a mismatched target or any missing,
// undecodable, non-card or non-pending row errors out. Status and receipts
// stay untouched; callers must not touch Feishu before this commit.
func (s *Store) BeginExecutionCardPatch(ctx context.Context, key, messageID string) (bool, error) {
	if strings.TrimSpace(messageID) == "" {
		return false, errors.New("execution card patch requires the target feishu message id")
	}
	first := false
	var superseded error
	err := s.Change(ctx, func(tx *Tx) error {
		first, superseded = false, nil
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if item.Status != OutboxPending {
			return fmt.Errorf("%w: execution card patch %s refused: status %s", ErrConflict, key, item.Status)
		}
		p, err := decodeCardPatchUpdate(item, key)
		if err != nil {
			return err
		}
		switch p.ExecutionCardPatchMessageID {
		case "":
			// First claim: refuse when a strictly newer snapshot of this
			// anchored card already confirmed or possibly dispatched to the
			// same effective recipient and target — supersession is distinct
			// from an already-claimed re-verify and from any storage error.
			evidence, hit, err := supersedingCardEvidence(tx, item, p, p.IntakeCard.Anchor, messageID)
			if err != nil {
				return err
			}
			if hit {
				card := p.IntakeCard
				if card.Finished && !card.CardOnly && p.Text != "" {
					// Persist the durable text conversion before reporting
					// supersession, so ordinary pending text retries never
					// re-enter this PATCH/claim path. A failed conversion
					// aborts the transaction and surfaces as a storage
					// failure — never the sentinel.
					if err := convertCardPatchToTextTx(tx, item); err != nil {
						return err
					}
				}
				superseded = fmt.Errorf("%w: card patch %s: %s for target %s",
					ErrOutboxSuperseded, key, evidence, messageID)
				// Commit the (possibly converted) state, then report.
				return nil
			}
			// Journal the target on the durable snapshot that will be
			// patched, without touching status or receipt fields.
			encoded, err := stampPayloadMarker(item.Payload, messageID)
			if err != nil {
				return fmt.Errorf("%w: execution card patch %s refused: %v", ErrConflict, key, err)
			}
			result, err := tx.Exec("UPDATE outbox SET payload=? WHERE key=? AND status=?",
				encoded, key, OutboxPending)
			if err != nil {
				return err
			}
			if affected, err := result.RowsAffected(); err != nil {
				return err
			} else if affected != 1 {
				return fmt.Errorf("%w: execution card patch %s changed concurrently", ErrConflict, key)
			}
			first = true
		case messageID:
			// Already claimed and committed, possibly by a process that has
			// since restarted: verify without writing.
		default:
			return fmt.Errorf("%w: execution card patch %s claimed for %s, not %s",
				ErrConflict, key, p.ExecutionCardPatchMessageID, messageID)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if superseded != nil {
		// Reported only after the transaction — including any stale
		// text-bearing conversion — committed successfully.
		return false, superseded
	}
	return first, nil
}

// convertCardPatchToTextTx leaves the row key and text delivery data intact
// so subsequent polls use the existing UUID reconciliation.
func convertCardPatchToTextTx(tx *Tx, item Outbox) error {
	encoded, err := removePayloadKeys(item.Payload, intakeCardMarker, executionCardPatchMarker)
	if err != nil {
		return fmt.Errorf("%w: card patch text fallback %s refused: %v", ErrConflict, item.Key, err)
	}
	result, err := tx.Exec("UPDATE outbox SET payload=? WHERE key=? AND status=?",
		encoded, item.Key, OutboxPending)
	if err != nil {
		return err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected != 1 {
		return fmt.Errorf("%w: card patch text fallback %s changed concurrently", ErrConflict, item.Key)
	}
	return nil
}

// ParkExecutionCardPatch parks a claimed progress-card update row for local
// human reconciliation, with zero Feishu I/O. In one transaction it verifies
// the row is a progress-card update (decodeCardPatchUpdate shapes) whose
// durable marker equals messageID exactly (the target
// BeginExecutionCardPatch journaled) and then transitions
// the status pending -> parked. Parking the same already-parked row with the
// same target is idempotent. A missing row is ErrNotFound; a sent, unclaimed
// or different-target row — and any undecodable, non-card or non-update row —
// is ErrConflict, so parking never overwrites a confirmed receipt and never
// parks a row against a stale target. The payload keeps the journaled target
// and the receipt field stays empty, leaving the exact dispatch checkpoint
// visible for the human follow-up.
//
// The same shapes and guards apply to ordinary Intake update and final
// rows as to execution-card updates.
func (s *Store) ParkExecutionCardPatch(ctx context.Context, key, messageID string) error {
	if strings.TrimSpace(messageID) == "" {
		return errors.New("execution card patch parking requires the target feishu message id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		p, err := decodeCardPatchUpdate(item, key)
		if err != nil {
			return err
		}
		switch p.ExecutionCardPatchMessageID {
		case messageID:
			if item.Status == OutboxParked {
				// Already parked for the same target: idempotent no-op.
				return nil
			}
			if item.Status != OutboxPending {
				return fmt.Errorf("%w: execution card patch %s refused: status %s", ErrConflict, key, item.Status)
			}
			result, err := tx.Exec("UPDATE outbox SET status=? WHERE key=? AND status=?",
				OutboxParked, key, OutboxPending)
			if err != nil {
				return err
			}
			if affected, err := result.RowsAffected(); err != nil {
				return err
			} else if affected != 1 {
				return fmt.Errorf("%w: execution card patch %s changed concurrently", ErrConflict, key)
			}
			return nil
		case "":
			return fmt.Errorf("%w: execution card patch %s refused: no claimed target to park", ErrConflict, key)
		default:
			return fmt.Errorf("%w: execution card patch %s claimed for %s, not %s",
				ErrConflict, key, p.ExecutionCardPatchMessageID, messageID)
		}
	})
}

// PrepareCardPatchTextFallback durably converts a claimed progress-card
// update row into an ordinary text row before the app sends fallback text,
// for a card write Feishu DEFINITELY processed and refused (wrapped
// ErrIntakeCardRejected — no uncertainty remains). In one transaction it
// verifies the row is a progress-card update (decodeCardPatchUpdate shapes)
// that is still pending, whose durable ExecutionCardPatchMessageID equals
// messageID exactly (the same target BeginExecutionCardPatch journaled),
// and whose card is finished, not CardOnly and carries nonempty text — the
// app's exact fallback precondition — then removes ONLY the intake_card and
// execution_card_patch_message_id keys from the payload. Text, routing,
// reaction and unknown fields survive byte-exact and the row key (the
// Feishu client UUID) is untouched, so the next poll delivers an ordinary
// retryable text send with the existing outbox semantics: no second card
// PATCH can be attempted and the durable final text cannot be lost. Status
// transitions and receipts are never touched. A missing row is ErrNotFound;
// any other row — unfinished, CardOnly, text-less, unclaimed,
// different-target, non-update, anchor-keyed, already parked or sent — is
// ErrConflict and is left untouched.
func (s *Store) PrepareCardPatchTextFallback(ctx context.Context, key, messageID string) error {
	if strings.TrimSpace(messageID) == "" {
		return errors.New("card patch text fallback requires the claimed feishu message id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		p, err := decodeCardPatchUpdate(item, key)
		if err != nil {
			return err
		}
		if item.Status != OutboxPending {
			return fmt.Errorf("%w: card patch text fallback %s refused: status %s", ErrConflict, key, item.Status)
		}
		card := p.IntakeCard
		switch {
		case p.ExecutionCardPatchMessageID == "":
			return fmt.Errorf("%w: card patch text fallback %s refused: no claimed target", ErrConflict, key)
		case p.ExecutionCardPatchMessageID != messageID:
			return fmt.Errorf("%w: card patch text fallback %s claimed for %s, not %s",
				ErrConflict, key, p.ExecutionCardPatchMessageID, messageID)
		case !card.Finished || card.CardOnly || p.Text == "":
			return fmt.Errorf("%w: card patch text fallback %s refused: not a finished text-bearing card", ErrConflict, key)
		}
		return convertCardPatchToTextTx(tx, item)
	})
}

// ListParkedOutbox returns items parked past the retry deadline, for status
// display and manual inspection.
func (s *Store) ListParkedOutbox(ctx context.Context) ([]Outbox, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+outboxColumns+" FROM outbox WHERE status=? ORDER BY id", OutboxParked)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Outbox
	for rows.Next() {
		item, err := scanOutbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// CompleteOutbox marks an item sent. Root records require the Feishu
// message id and atomically fill the binding's empty root_message_id and
// thread_id (threadID when given, else messageID). Action or reaction
// completions may omit the message id. Repeated completion with the same
// message id is idempotent; a conflicting id is ErrConflict.
func (s *Store) CompleteOutbox(ctx context.Context, key, messageID string, threadID ...string) error {
	thread := ""
	if len(threadID) > 0 {
		thread = threadID[0]
	}
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		switch item.Status {
		case OutboxSent:
			if messageID != "" && item.MessageID != "" && item.MessageID != messageID {
				return fmt.Errorf("%w: outbox %s already sent as %s", ErrConflict, key, item.MessageID)
			}
			if messageID != "" && item.MessageID == "" {
				if _, err := tx.Exec("UPDATE outbox SET message_id=? WHERE key=?", messageID, key); err != nil {
					return err
				}
			}
			return nil
		case OutboxParked:
			return fmt.Errorf("%w: outbox %s is parked past the retry deadline", ErrConflict, key)
		}
		if item.Root && strings.TrimSpace(messageID) == "" {
			return fmt.Errorf("root outbox %s requires a feishu message id to complete", key)
		}
		result, err := tx.Exec(
			"UPDATE outbox SET status=?,"+
				" message_id=CASE WHEN ? != '' THEN ? ELSE message_id END"+
				" WHERE key=? AND status=?",
			OutboxSent, messageID, messageID, key, OutboxPending)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return fmt.Errorf("%w: outbox %s changed concurrently", ErrConflict, key)
		}
		if item.Root && item.IssueKey != "" {
			binding, err := readBindingTx(tx, item.IssueKey)
			if err != nil {
				return err
			}
			threadValue := thread
			if threadValue == "" {
				threadValue = messageID
			}
			// A root record reserves the binding locator only when the exact
			// locators match or the stored ones were empty; an already
			// confirmed different root is refused before marking "sent" so a
			// replay can never flip the answer.
			if binding.RootMessageID != "" && binding.RootMessageID != messageID {
				return fmt.Errorf("%w: issue %s root already confirmed as %s", ErrConflict, item.IssueKey, binding.RootMessageID)
			}
			if binding.ThreadID != "" && threadValue != "" && binding.ThreadID != threadValue {
				return fmt.Errorf("%w: issue %s thread already confirmed as %s", ErrConflict, item.IssueKey, binding.ThreadID)
			}
			// A root record completes a placeholder topic: fill the binding
			// locator only while it is still empty and never overwrite a
			// trusted locator or create a second root.
			if _, err := tx.Exec(
				"UPDATE thread_bindings SET"+
					" root_message_id=CASE WHEN root_message_id='' THEN ? ELSE root_message_id END,"+
					" thread_id=CASE WHEN thread_id='' THEN ? ELSE thread_id END,"+
					" updated_at=?"+
					" WHERE issue_key=? AND root_message_id=''",
				messageID, threadValue, ms(s.now()), item.IssueKey); err != nil {
				return err
			}
		}
		return nil
	})
}

// outboxPrefix prefixes each column of a comma-separated column list.
func outboxPrefix(prefix, columns string) string {
	return intakePrefix(prefix, columns)
}
