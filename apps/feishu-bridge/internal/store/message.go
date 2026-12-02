package store

import (
	"context"
	"errors"
	"fmt"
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
}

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
	return m, nil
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
		_, err = tx.Exec(
			"INSERT INTO intake_messages (intake_id,message_id,sender_open_id,role,text,intent,handled,created_at)"+
				" VALUES (?,?,?,?,?,?,?,?)",
			m.IntakeID, m.MessageID, m.SenderOpenID, m.Role, m.Text, m.Intent, boolInt(m.Handled), ms(s.now()))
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
