package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Message is one turn of an intake conversation.
type Message struct {
	IntakeID     string    `json:"intake_id"`
	MessageID    string    `json:"message_id"`
	SenderOpenID string    `json:"sender_open_id"`
	Role         string    `json:"role"`
	Text         string    `json:"text"`
	Intent       string    `json:"intent"`
	Handled      bool      `json:"handled"`
	CreatedAt    time.Time `json:"created_at"`
	// SentAt is the original Feishu message creation time. Zero means the
	// source time is unavailable or invalid.
	SentAt time.Time `json:"sent_at"`
	// TargetBranchSelection marks a user turn that declared or cleared an override.
	TargetBranchSelection bool `json:"target_branch_selection,omitempty"`
}

// User rows encode the original sender time and target selection marker in
// intent. Assistant rows retain their existing marker types.
const (
	sentAtIntentPrefix       = "sent_at:v1:"
	targetBranchIntentPrefix = "target_branch:v1:"
)

const messageColumns = "id,intake_id,message_id,sender_open_id,role,text,intent,handled,created_at"

func scanMessage(row rowScanner) (Message, error) {
	var m Message
	var id, handled int
	var created int64
	if err := row.Scan(&id, &m.IntakeID, &m.MessageID, &m.SenderOpenID, &m.Role, &m.Text,
		&m.Intent, &handled, &created); err != nil {
		return Message{}, ifMissing(err)
	}
	m.Handled = handled != 0
	m.CreatedAt = fromMS(created)
	if m.Role == RoleUser {
		if encoded, ok := strings.CutPrefix(m.Intent, targetBranchIntentPrefix); ok {
			m.TargetBranchSelection = true
			m.Intent = encoded
		}
		m.SentAt = sentAtFromIntent(m.Intent, created)
	}
	return m, nil
}

func sentAtFromIntent(intent string, admittedMS int64) time.Time {
	encoded, ok := strings.CutPrefix(intent, sentAtIntentPrefix)
	if !ok {
		return time.Time{}
	}
	sentMS, err := strconv.ParseInt(encoded, 10, 64)
	if err != nil || sentMS <= 0 || sentMS > admittedMS || strconv.FormatInt(sentMS, 10) != encoded {
		return time.Time{}
	}
	return fromMS(sentMS)
}

// AddMessage appends one message to an intake conversation, returning false
// when the same message was already recorded for the intake (idempotent
// replay). User messages require a Feishu message id; assistant messages
// are marked handled immediately and, when they carry no external id, get a
// stable generated key so replays stay distinct.
func (s *Store) AddMessage(ctx context.Context, m Message) (bool, error) {
	if m.IntakeID == "" {
		return false, errors.New("add message requires intake id")
	}
	switch m.Role {
	case RoleUser:
		if m.MessageID == "" {
			return false, errors.New("user message requires a message id")
		}
	case RoleAssistant:
		m.Handled = true
	default:
		return false, fmt.Errorf("message role %q must be user or assistant", m.Role)
	}
	added := false
	err := s.Change(ctx, func(tx *Tx) error {
		intake, err := readIntakeTx(tx, m.IntakeID)
		if err != nil {
			return err
		}
		var seen int
		if err := tx.QueryRow(
			"SELECT COUNT(*) FROM intake_messages WHERE intake_id=? AND message_id=?",
			m.IntakeID, m.MessageID).Scan(&seen); err != nil {
			return err
		}
		if seen > 0 {
			return nil
		}
		if m.Role == RoleUser {
			// An exact replay of an already admitted message is tolerated
			// above; a genuinely new user message must match the lifecycle.
			switch intake.State {
			case IntakePromoting, IntakePromotionUnknown:
				return fmt.Errorf("%w: intake %s is %s; new user feedback would be dropped", ErrPromotionPending, m.IntakeID, intake.State)
			case IntakeCollecting:
			default:
				return fmt.Errorf("%w: intake %s is %s; user feedback after the bind is rejected", ErrConflict, m.IntakeID, intake.State)
			}
		}
		if m.Role == RoleAssistant && m.MessageID == "" {
			var count int
			if err := tx.QueryRow(
				"SELECT COUNT(*) FROM intake_messages WHERE intake_id=?", m.IntakeID).Scan(&count); err != nil {
				return err
			}
			m.MessageID = fmt.Sprintf("assistant/%s/%d", m.IntakeID, count+1)
		}
		admittedMS := ms(s.now())
		intent := m.Intent
		if m.Role == RoleUser {
			// Only the store may write the reserved payloads; caller-supplied
			// intent carrying either prefix is dropped outright.
			if strings.HasPrefix(intent, sentAtIntentPrefix) || strings.HasPrefix(intent, targetBranchIntentPrefix) {
				intent = ""
			}
			if sentMS := ms(m.SentAt); sentMS > 0 && sentMS <= admittedMS {
				intent = sentAtIntentPrefix + strconv.FormatInt(sentMS, 10)
			}
			if m.TargetBranchSelection {
				intent = targetBranchIntentPrefix + intent
			}
		}
		_, err = tx.Exec(
			"INSERT INTO intake_messages (intake_id,message_id,sender_open_id,role,text,intent,handled,created_at)"+
				" VALUES (?,?,?,?,?,?,?,?)",
			m.IntakeID, m.MessageID, m.SenderOpenID, m.Role, m.Text, intent, boolInt(m.Handled), admittedMS)
		if err != nil {
			return err
		}
		added = true
		return nil
	})
	return added, err
}

// Messages returns an intake conversation, oldest to newest.
func (s *Store) Messages(ctx context.Context, intakeID string) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+messageColumns+" FROM intake_messages WHERE intake_id=? ORDER BY id", intakeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MarkMessagesHandled marks the intake conversation handled through the
// given message id (by row sequence), so messages added later are never
// swept in.
func (s *Store) MarkMessagesHandled(ctx context.Context, intakeID, throughMessageID string) error {
	if intakeID == "" || throughMessageID == "" {
		return errors.New("mark messages handled requires intake id and message id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		var through int64
		err := tx.QueryRow(
			"SELECT id FROM intake_messages WHERE intake_id=? AND message_id=?",
			intakeID, throughMessageID).Scan(&through)
		if err != nil {
			return ifMissing(err)
		}
		_, err = tx.Exec(
			"UPDATE intake_messages SET handled=1 WHERE intake_id=? AND handled=0 AND id<=?",
			intakeID, through)
		return err
	})
}

// Preflight delivery receipt. The receipt is a handled internal assistant
// row recorded atomically inside the CompleteOutbox transaction when a
// durable preflight notice is confirmed delivered with a nonempty remote
// message id. The intake runner uses its position and timestamp: only
// requester turns sent and admitted strictly after it may authorize a
// pending complete/cancel, and receipt rows are filtered out of every
// model prompt.
const (
	// PreflightReceiptIntent marks internal preflight-delivery receipt
	// rows. It is distinct from the preflight notice marker intent so
	// pending detection, replay recovery and prompt rendering never
	// confuse the receipt with the notice itself.
	PreflightReceiptIntent = "preflight_receipt"
	// PreflightReceiptText is the internal receipt body; it is bookkeeping
	// only and never rendered to users or the model.
	PreflightReceiptText = "（内部回执）预检通知已送达群里"
)

// Durable preflight notice keys follow notice:intake:<intakeID>:preflight:
// <through>. Intake IDs never contain ':' (generated ids use a strict
// alphanumeric alphabet); parsing takes the intake id up to the FIRST colon
// after it and then requires the exact "preflight:" namespace, so a
// progress or card key that merely contains ":preflight:" later never
// matches.
//
// The plain-text recovery staged for an ambiguous claimed notice lives in
// its OWN exact namespace notice:intake:<intakeID>:preflight-recovery:
// <through>: it never parses as a preflight notice key ("preflight-"
// breaks the literal "preflight:" prefix) and is never a suffix of the
// original notice key, so the two identities can never be confused and a
// recovery completion can never be mistaken for the original notice.
const (
	preflightNoticeKeyPrefix  = "notice:intake:"
	preflightNoticeKeySep     = "preflight:"
	preflightRecoveryKeySep   = "preflight-recovery:"
	preflightReceiptKeyPrefix = "preflight-receipt:"
	preflightCardAnchorKeySep = ":card:"
)

// PreflightNoticeKey is the durable outbox key of one preflight notice.
// It is shared by the intake runner and the delivery receipt so both sides
// read and write the exact same namespace.
func PreflightNoticeKey(intakeID, through string) string {
	return preflightNoticeKeyPrefix + intakeID + ":" + preflightNoticeKeySep + through
}

// PreflightRecoveryKey is the durable outbox key of the plain-text recovery
// staged for one preflight notice, in the separate exact recovery
// namespace. The stable key doubles as the Feishu idempotency UUID, so
// re-staging the same recovery never double-sends.
func PreflightRecoveryKey(intakeID, through string) string {
	return preflightNoticeKeyPrefix + intakeID + ":" + preflightRecoveryKeySep + through
}

// PreflightRecoveryKeyForNotice is the ONE recovery-key derivation shared
// by staging, barrier lookup and completion validation: a preflight notice
// key maps to its recovery key; any other key maps to "".
func PreflightRecoveryKeyForNotice(noticeKey string) string {
	intakeID, through, ok := preflightNoticeComponents(noticeKey)
	if !ok {
		return ""
	}
	return PreflightRecoveryKey(intakeID, through)
}

// PreflightReceiptMessageID derives the stable receipt message id keyed to
// one preflight notice or recovery outbox key, so receipt insertion stays
// idempotent across completion replays. Notice and recovery keys are
// distinct namespaces, so their receipts can never collide.
func PreflightReceiptMessageID(key string) string {
	return preflightReceiptKeyPrefix + key
}

// IsPreflightNoticeKey reports whether key is a durable preflight notice
// outbox key naming a nonempty intake and batch id.
func IsPreflightNoticeKey(key string) bool {
	_, _, ok := preflightNoticeComponents(key)
	return ok
}

// IsPreflightRecoveryKey reports whether key is a durable preflight
// recovery outbox key naming a nonempty intake and batch id. A preflight
// notice key never parses as a recovery key and vice versa.
func IsPreflightRecoveryKey(key string) bool {
	_, _, ok := preflightRecoveryComponents(key)
	return ok
}

// preflightNoticeComponents splits a durable preflight notice key into its
// intake id and batch id, parsed in the exact namespace: intake id, first
// colon, then literally "preflight:".
func preflightNoticeComponents(key string) (intakeID, through string, ok bool) {
	intakeID, remainder, ok := prefixedIntakeKey(key, preflightNoticeKeySep)
	return intakeID, remainder, ok
}

// preflightRecoveryComponents splits a durable preflight recovery key into
// its intake id and batch id, parsed in the exact recovery namespace.
func preflightRecoveryComponents(key string) (intakeID, through string, ok bool) {
	intakeID, remainder, ok := prefixedIntakeKey(key, preflightRecoveryKeySep)
	return intakeID, remainder, ok
}

// prefixedIntakeKey parses notice:intake:<intakeID>:<sep><through> for the
// given exact separator namespace.
func prefixedIntakeKey(key, sep string) (intakeID, through string, ok bool) {
	rest, ok := strings.CutPrefix(key, preflightNoticeKeyPrefix)
	if !ok {
		return "", "", false
	}
	intakeID, remainder, ok := strings.Cut(rest, ":")
	if !ok || intakeID == "" {
		return "", "", false
	}
	through, ok = strings.CutPrefix(remainder, sep)
	if !ok || through == "" {
		return "", "", false
	}
	return intakeID, through, true
}

// PreflightNoticeCardAnchor derives the Intake progress card anchor a
// preflight notice row must reference — notice:intake:<id>:card:<through>
// for the same intake and batch. Keys outside the preflight notice
// namespace return "".
func PreflightNoticeCardAnchor(noticeKey string) string {
	intakeID, through, ok := preflightNoticeComponents(noticeKey)
	if !ok {
		return ""
	}
	return preflightNoticeKeyPrefix + intakeID + preflightCardAnchorKeySep + through
}

// preflightReceiptSourceIntake returns the intake a confirmed-delivery
// receipt belongs to: exact preflight notice keys and exact preflight
// recovery keys only.
func preflightReceiptSourceIntake(key string) (string, bool) {
	if id, _, ok := preflightNoticeComponents(key); ok {
		return id, true
	}
	id, _, ok := preflightRecoveryComponents(key)
	return id, ok
}

// insertPreflightReceiptTx records the handled internal assistant receipt
// for one confirmed-delivered preflight notice or recovery row inside the
// caller's transaction. Idempotent: an existing receipt row (same stable
// message id) is left untouched. The referencing intake row must exist;
// otherwise the insert fails on the foreign key and the caller's whole
// completion rolls back.
func insertPreflightReceiptTx(tx *Tx, sourceKey string, now time.Time) error {
	intakeID, ok := preflightReceiptSourceIntake(sourceKey)
	if !ok {
		return fmt.Errorf("preflight receipt: key %q does not name an intake", sourceKey)
	}
	if _, err := readIntakeTx(tx, intakeID); err != nil {
		return fmt.Errorf("preflight receipt for %s: %w", intakeID, err)
	}
	return insertIntakeReceiptTx(tx, intakeID, PreflightReceiptMessageID(sourceKey), PreflightReceiptText, PreflightReceiptIntent, now)
}

const IntakeScopeReceiptIntent = "intake_scope_delivered"

func IntakeScopeReceiptMessageID(key string) string {
	return "scope-delivered:" + key
}

func insertIntakeReceiptTx(tx *Tx, intakeID, receiptID, text, intent string, now time.Time) error {
	_, err := tx.Exec(
		"INSERT INTO intake_messages (intake_id,message_id,sender_open_id,role,text,intent,handled,created_at)"+
			" VALUES (?,?,?,?,?,?,?,?) ON CONFLICT(intake_id,message_id) DO NOTHING",
		intakeID, receiptID, "", RoleAssistant, text, intent, 1, ms(now))
	return err
}

// ListPendingIntakes returns collecting intakes that still carry unhandled
// messages, oldest first.
func (s *Store) ListPendingIntakes(ctx context.Context) ([]Intake, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT DISTINCT "+intakePrefix("i.", intakeColumns)+" FROM intakes i"+
			" JOIN intake_messages m ON m.intake_id=i.id"+
			" WHERE i.state=? AND m.handled=0"+
			" ORDER BY i.id",
		IntakeCollecting)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Intake
	for rows.Next() {
		intake, err := scanIntake(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, intake)
	}
	return out, rows.Err()
}

// intakePrefix prefixes each column of a comma-separated column list.
func intakePrefix(prefix, columns string) string {
	out := ""
	for i, col := range splitColumns(columns) {
		if i > 0 {
			out += ","
		}
		out += prefix + col
	}
	return out
}

func splitColumns(columns string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(columns); i++ {
		if i == len(columns) || columns[i] == ',' {
			out = append(out, columns[start:i])
			start = i + 1
		}
	}
	return out
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
