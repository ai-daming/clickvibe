package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Intake is one Feishu request-collection session bound to a repo route.
type Intake struct {
	ID                string    `json:"id"`
	Bot               string    `json:"bot"`
	ChatID            string    `json:"chat_id"`
	Repo              string    `json:"repo"`
	RootMessageID     string    `json:"root_message_id"`
	ThreadID          string    `json:"thread_id"`
	RequesterOpenID   string    `json:"requester_open_id"`
	State             string    `json:"state"`
	IssueKey          string    `json:"issue_key"`
	DuplicateIssueKey string    `json:"duplicate_issue_key"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

const intakeColumns = "id,bot,chat_id,repo,root_message_id,thread_id,requester_open_id,state,issue_key,duplicate_issue_key,created_at,updated_at"

// intakeTransitions is the explicit state model. promoted is only reachable
// through CompletePromotion, which also commits the binding and outbox.
var intakeTransitions = map[string]map[string]bool{
	IntakeCollecting: {
		IntakePromoting: true,
		IntakeCancelled: true,
	},
	IntakePromoting: {
		IntakePromotionUnknown: true,
		IntakeCollecting:       true, // only when the caller knows no call happened
	},
	IntakePromotionUnknown: {
		IntakeCollecting: true, // explicit manual resolution
		IntakeCancelled:  true, // explicit manual resolution
	},
}

func scanIntake(row rowScanner) (Intake, error) {
	var in Intake
	var created, updated int64
	if err := row.Scan(&in.ID, &in.Bot, &in.ChatID, &in.Repo, &in.RootMessageID, &in.ThreadID,
		&in.RequesterOpenID, &in.State, &in.IssueKey, &in.DuplicateIssueKey, &created, &updated); err != nil {
		return Intake{}, ifMissing(err)
	}
	in.CreatedAt = fromMS(created)
	in.UpdatedAt = fromMS(updated)
	return in, nil
}

func readIntakeTx(tx *Tx, id string) (Intake, error) {
	return scanIntake(tx.QueryRow("SELECT "+intakeColumns+" FROM intakes WHERE id=?", id))
}

// CreateIntake durably and idempotently inserts a new intake in the
// collecting state. Re-creating with the same ID and the same scope (bot,
// chat, canonical repo, root message, requester) returns the stored row;
// a scope mismatch or a different intake claiming the same scoped root
// message is an ErrConflict. Existing rows are never overwritten.
func (s *Store) CreateIntake(ctx context.Context, in Intake) (*Intake, error) {
	switch {
	case in.ID == "", in.Bot == "", in.ChatID == "", in.RequesterOpenID == "", in.RootMessageID == "":
		return nil, errors.New("create intake requires id, bot, chat, requester and root message")
	case in.IssueKey != "":
		return nil, errors.New("create intake must not carry an issue key")
	}
	repo, err := canonicalRepo(in.Repo)
	if err != nil {
		return nil, fmt.Errorf("create intake: %v", err)
	}
	var stored Intake
	err = s.Change(ctx, func(tx *Tx) error {
		existing, err := readIntakeTx(tx, in.ID)
		switch {
		case err == nil:
			if !sameIntakeScope(existing, in, repo) {
				return fmt.Errorf("%w: intake %s already exists with a different route", ErrConflict, in.ID)
			}
			stored = existing
			return nil
		case !errors.Is(err, ErrNotFound):
			return err
		}
		var claimed int
		if err := tx.QueryRow(
			"SELECT COUNT(*) FROM intakes WHERE bot=? AND chat_id=? AND root_message_id=?",
			in.Bot, in.ChatID, in.RootMessageID,
		).Scan(&claimed); err != nil {
			return err
		}
		if claimed > 0 {
			return fmt.Errorf("%w: root message %s already owns an intake", ErrConflict, in.RootMessageID)
		}
		now := s.now()
		_, err = tx.Exec(
			"INSERT INTO intakes (id,bot,chat_id,repo,root_message_id,thread_id,requester_open_id,state,issue_key,duplicate_issue_key,created_at,updated_at)"+
				" VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
			in.ID, in.Bot, in.ChatID, repo, in.RootMessageID, in.ThreadID, in.RequesterOpenID,
			IntakeCollecting, "", "", ms(now), ms(now),
		)
		if err != nil {
			return err
		}
		stored, err = readIntakeTx(tx, in.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &stored, nil
}

// sameIntakeScope verifies that a re-created intake describes the same
// identity. The thread id may legitimately evolve and is not compared.
func sameIntakeScope(existing Intake, in Intake, canonicalRepo string) bool {
	return existing.Bot == in.Bot &&
		existing.ChatID == in.ChatID &&
		existing.Repo == canonicalRepo &&
		existing.RootMessageID == in.RootMessageID &&
		existing.RequesterOpenID == in.RequesterOpenID
}

// IntakeByID loads one intake or returns ErrNotFound.
func (s *Store) IntakeByID(ctx context.Context, id string) (*Intake, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+intakeColumns+" FROM intakes WHERE id=?", id)
	intake, err := scanIntake(row)
	if err != nil {
		return nil, err
	}
	return &intake, nil
}

// IntakeByThread resolves the active intake for a Feishu thread, matching
// the root message and/or thread id exactly inside the bot/chat scope.
// Empty scopes never match; only collecting, promoting and
// promotion_unknown intakes are returned. When the root and the thread
// point at different intakes the lookup fails closed with ErrConflict
// instead of guessing via ORDER BY LIMIT 1.
func (s *Store) IntakeByThread(ctx context.Context, bot, chat, root, thread string) (*Intake, error) {
	if bot == "" || chat == "" || (root == "" && thread == "") {
		return nil, ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+intakeColumns+" FROM intakes"+
			" WHERE bot=? AND chat_id=?"+
			" AND ((? != '' AND root_message_id=?) OR (? != '' AND thread_id=?))"+
			" AND state IN (?, ?, ?)"+
			" ORDER BY id",
		bot, chat, root, root, thread, thread,
		IntakeCollecting, IntakePromoting, IntakePromotionUnknown)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matches []Intake
	for rows.Next() {
		intake, err := scanIntake(rows)
		if err != nil {
			return nil, err
		}
		matches = append(matches, intake)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	switch len(matches) {
	case 0:
		return nil, ErrNotFound
	case 1:
		return &matches[0], nil
	default:
		return nil, fmt.Errorf("%w: root %q and thread %q match different intakes", ErrConflict, root, thread)
	}
}

// ListIntakes returns intakes in the given state (all states when state is
// empty), oldest first.
func (s *Store) ListIntakes(ctx context.Context, state string) ([]Intake, error) {
	query := "SELECT " + intakeColumns + " FROM intakes"
	args := []any{}
	if state != "" {
		query += " WHERE state=?"
		args = append(args, state)
	}
	query += " ORDER BY id"
	rows, err := s.db.QueryContext(ctx, query, args...)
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

// SetIntakeThread records the root message and/or thread id on an intake;
// empty values leave the stored fields untouched.
func (s *Store) SetIntakeThread(ctx context.Context, id, root, thread string) error {
	if id == "" {
		return errors.New("intake id is required")
	}
	return s.Change(ctx, func(tx *Tx) error {
		if _, err := readIntakeTx(tx, id); err != nil {
			return err
		}
		result, err := tx.Exec(
			"UPDATE intakes SET"+
				" root_message_id=CASE WHEN ? != '' THEN ? ELSE root_message_id END,"+
				" thread_id=CASE WHEN ? != '' THEN ? ELSE thread_id END,"+
				" updated_at=?"+
				" WHERE id=?",
			root, root, thread, thread, ms(s.now()), id)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// SetDuplicate records a duplicate issue key on a collecting intake, for
// example when the same scoped root message already produced that issue.
// Only collecting intakes may change; an empty key clears the column. The
// canonical key must name the intake's own repository. The key is a
// candidate hint only: separate intake topics in the same bot/chat may
// reference the same prior issue, so no uniqueness is enforced.
func (s *Store) SetDuplicate(ctx context.Context, id, issueKey string) error {
	if id == "" {
		return errors.New("intake id is required")
	}
	canonical := ""
	if issueKey != "" {
		var err error
		canonical, err = canonicalIssueKey(issueKey)
		if err != nil {
			return fmt.Errorf("set duplicate: %v", err)
		}
	}
	return s.Change(ctx, func(tx *Tx) error {
		intake, err := readIntakeTx(tx, id)
		if err != nil {
			return err
		}
		if intake.State != IntakeCollecting {
			return fmt.Errorf("%w: intake %s is %s; duplicates change only while collecting", ErrConflict, id, intake.State)
		}
		if canonical != "" {
			repo, err := issueRepo(canonical)
			if err != nil {
				return err
			}
			if repo != intake.Repo {
				return fmt.Errorf("%w: duplicate issue %s does not belong to intake repo %s", ErrConflict, canonical, intake.Repo)
			}
		}
		_, err = tx.Exec(
			"UPDATE intakes SET duplicate_issue_key=?, updated_at=? WHERE id=?",
			canonical, ms(s.now()), id)
		return err
	})
}

// ClaimPromotion atomically moves a collecting intake to promoting after
// verifying that the source message exists and that no newer unhandled user
// message arrived by sequence: feedback added after the claim is never
// dropped from the promotion payload. A newer unhandled message or a state
// other than collecting is ErrConflict; a missing intake or message is
// ErrNotFound.
func (s *Store) ClaimPromotion(ctx context.Context, id, throughMessageID string) error {
	if id == "" || throughMessageID == "" {
		return errors.New("claim promotion requires intake id and message id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		intake, err := readIntakeTx(tx, id)
		if err != nil {
			return err
		}
		if intake.State != IntakeCollecting {
			return fmt.Errorf("%w: intake %s is %s; only collecting intakes claim promotion", ErrConflict, id, intake.State)
		}
		var through int64
		err = tx.QueryRow(
			"SELECT id FROM intake_messages WHERE intake_id=? AND message_id=?",
			id, throughMessageID).Scan(&through)
		if err != nil {
			return ifMissing(err)
		}
		var newer int
		if err := tx.QueryRow(
			"SELECT COUNT(*) FROM intake_messages WHERE intake_id=? AND handled=0 AND id>?",
			id, through).Scan(&newer); err != nil {
			return err
		}
		if newer > 0 {
			return fmt.Errorf("%w: intake %s has newer unhandled messages after %s", ErrConflict, id, throughMessageID)
		}
		if _, err := tx.Exec(
			"UPDATE intakes SET state=?, updated_at=? WHERE id=? AND state=?",
			IntakePromoting, ms(s.now()), id, IntakeCollecting); err != nil {
			return err
		}
		_, err = tx.Exec(
			"UPDATE intake_messages SET handled=1 WHERE intake_id=? AND handled=0 AND id<=?",
			id, through)
		return err
	})
}

// TransitionIntake moves an intake from one state to another and rejects
// any transition outside the explicit state model, or when the current
// state differs from from. Two moves carry the attachments along in the
// same transaction so an upload can never outlive its intake phase:
// promoting -> promotion_unknown (uncertain outcome) reclassifies in-flight
// uploads as upload_unknown, and any explicit operator resolution of
// promotion_unknown (reopening or cancelling) downgrades those to
// manual_required. Already-uploaded rows keep their committed asset URLs,
// and uncertain uploads are never rearmed.
func (s *Store) TransitionIntake(ctx context.Context, id, from, to string) error {
	if id == "" || from == "" || to == "" {
		return errors.New("transition intake requires id, from and to states")
	}
	if !intakeTransitions[from][to] {
		return fmt.Errorf("%w: intake transition %s -> %s is not allowed", ErrConflict, from, to)
	}
	return s.Change(ctx, func(tx *Tx) error {
		current, err := readIntakeTx(tx, id)
		if err != nil {
			return err
		}
		if current.State != from {
			return fmt.Errorf("%w: intake %s is %s, want %s", ErrConflict, id, current.State, from)
		}
		result, err := tx.Exec(
			"UPDATE intakes SET state=?, updated_at=? WHERE id=? AND state=?",
			to, ms(s.now()), id, from)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return ErrConflict
		}
		switch {
		case from == IntakePromoting && to == IntakePromotionUnknown:
			if _, err := tx.Exec(
				"UPDATE attachments SET upload_state=? WHERE intake_id=? AND upload_state=?",
				AttachmentUploadUnknown, id, AttachmentUploading); err != nil {
				return err
			}
		case from == IntakePromotionUnknown:
			// Explicit manual resolution: the upload outcome stayed unknown,
			// so the row lands in manual_required. Uploaded rows are left
			// untouched with their URLs and nothing re-enters uploading.
			if _, err := tx.Exec(
				"UPDATE attachments SET upload_state=? WHERE intake_id=? AND upload_state=?",
				AttachmentManualRequired, id, AttachmentUploadUnknown); err != nil {
				return err
			}
		}
		return nil
	})
}

// RecoverPromotions moves every promoting intake to promotion_unknown after
// a restart and, in the same transaction, reclassifies that intake's
// in-flight uploads as upload_unknown. It returns how many intake rows
// changed; unaffected intakes and non-uploading attachment rows are never
// touched.
func (s *Store) RecoverPromotions(ctx context.Context) (int64, error) {
	var changed int64
	err := s.Change(ctx, func(tx *Tx) error {
		// Attachments first, while the intake is still promoting, so the
		// scope is exactly the rows this recovery is about.
		if _, err := tx.Exec(
			"UPDATE attachments SET upload_state=? WHERE upload_state=?"+
				" AND intake_id IN (SELECT id FROM intakes WHERE state=?)",
			AttachmentUploadUnknown, AttachmentUploading, IntakePromoting); err != nil {
			return err
		}
		result, err := tx.Exec(
			"UPDATE intakes SET state=?, updated_at=? WHERE state=?",
			IntakePromotionUnknown, ms(s.now()), IntakePromoting)
		if err != nil {
			return err
		}
		changed, err = result.RowsAffected()
		return err
	})
	if err != nil {
		return 0, err
	}
	return changed, nil
}

// CompletePromotion commits the intake promotion atomically: the trusted
// thread binding for the issue, the intake in the promoted state, and the
// outbox items (issue link reply, discovery scan) all land in one
// transaction. Only a promoting or promotion_unknown intake qualifies; an
// already-promoted intake with the same issue is an idempotent replay.
// Missing binding locator fields are filled from the intake row, and the
// binding is never moved to another bot/chat or a different issue.
func (s *Store) CompletePromotion(ctx context.Context, id string, binding Binding, items ...Outbox) error {
	if id == "" {
		return errors.New("intake id is required")
	}
	now := s.now()
	return s.Change(ctx, func(tx *Tx) error {
		intake, err := readIntakeTx(tx, id)
		if err != nil {
			return err
		}
		reused := false
		switch intake.State {
		case IntakePromoting, IntakePromotionUnknown:
		case IntakePromoted:
			key, keyErr := canonicalIssueKey(binding.IssueKey)
			if keyErr != nil || intake.IssueKey != key {
				return fmt.Errorf("%w: intake %s already promoted as %s", ErrConflict, id, intake.IssueKey)
			}
			reused = true
		default:
			return fmt.Errorf("%w: intake %s is %s; only promoting or promotion_unknown completes",
				ErrConflict, id, intake.State)
		}
		key, err := canonicalIssueKey(binding.IssueKey)
		if err != nil {
			return fmt.Errorf("complete promotion: %v", err)
		}
		repo, err := issueRepo(key)
		if err != nil {
			return fmt.Errorf("complete promotion: %v", err)
		}
		if repo != intake.Repo {
			return fmt.Errorf("%w: intake %s collects for %s; refusing promotion of %s", ErrConflict, id, intake.Repo, repo)
		}
		if binding.Bot == "" || binding.ChatID == "" {
			return errors.New("complete promotion requires binding bot and chat")
		}
		if binding.Bot != intake.Bot || binding.ChatID != intake.ChatID {
			return fmt.Errorf("%w: intake %s belongs to %s/%s; refusing binding to %s/%s",
				ErrConflict, id, intake.Bot, intake.ChatID, binding.Bot, binding.ChatID)
		}
		binding.IssueKey = key
		if intake.IssueKey != "" && intake.IssueKey != key {
			return fmt.Errorf("%w: intake %s already committed to %s", ErrConflict, id, intake.IssueKey)
		}
		// Fill missing locators from the intake before any comparison so an
		// omitted root/thread/requester cannot hide a conflicting binding.
		if binding.RootMessageID == "" {
			binding.RootMessageID = intake.RootMessageID
		}
		if binding.ThreadID == "" {
			binding.ThreadID = intake.ThreadID
		}
		if binding.RequesterOpenID == "" {
			binding.RequesterOpenID = intake.RequesterOpenID
		}
		if binding.RootMessageID != intake.RootMessageID {
			return fmt.Errorf("%w: intake %s root is %s; refusing %s", ErrConflict, id, intake.RootMessageID, binding.RootMessageID)
		}
		if intake.ThreadID != "" && binding.ThreadID != intake.ThreadID {
			return fmt.Errorf("%w: intake %s thread is %s; refusing %s", ErrConflict, id, intake.ThreadID, binding.ThreadID)
		}
		if binding.RequesterOpenID != intake.RequesterOpenID {
			return fmt.Errorf("%w: intake %s requester is %s; refusing %s", ErrConflict, id, intake.RequesterOpenID, binding.RequesterOpenID)
		}
		if err := upsertTrustedBinding(tx, binding, intake, now); err != nil {
			return err
		}
		if !reused {
			result, err := tx.Exec(
				"UPDATE intakes SET state=?, issue_key=?, updated_at=? WHERE id=? AND state IN (?, ?)",
				IntakePromoted, key, ms(now), id, IntakePromoting, IntakePromotionUnknown)
			if err != nil {
				return err
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if affected != 1 {
				return fmt.Errorf("%w: intake %s changed concurrently", ErrConflict, id)
			}
		}
		for _, item := range items {
			if item.IssueKey == "" {
				item.IssueKey = key
			} else if canonical, err := canonicalIssueKey(item.IssueKey); err != nil {
				return fmt.Errorf("complete promotion: %v", err)
			} else if canonical != key {
				return fmt.Errorf("%w: outbox item %s targets %s, not the promoted issue %s", ErrConflict, item.Key, canonical, key)
			}
			if _, err := enqueueOutboxTx(tx, item, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// upsertTrustedBinding inserts the binding for an issue or verifies and
// reuses the existing one, never moving it to another bot/chat. Missing
// scope fields are filled from the intake.
func upsertTrustedBinding(tx *Tx, binding Binding, intake Intake, now time.Time) error {
	existing, err := readBindingTx(tx, binding.IssueKey)
	switch {
	case err == nil:
		if existing.Bot != binding.Bot || existing.ChatID != binding.ChatID {
			return fmt.Errorf("%w: issue %s is already bound to another bot/chat", ErrConflict, binding.IssueKey)
		}
		// An existing binding must never be moved to a second topic or a
		// different daemon context: provided nonempty values that disagree
		// with stored nonempty values are rejected; empty stored fields are
		// filled only.
		for field, pair := range map[string][2]string{
			"daemon_node_id":    {existing.DaemonNodeID, binding.DaemonNodeID},
			"task_id":           {existing.TaskID, binding.TaskID},
			"root_message_id":   {existing.RootMessageID, binding.RootMessageID},
			"thread_id":         {existing.ThreadID, binding.ThreadID},
			"requester_open_id": {existing.RequesterOpenID, binding.RequesterOpenID},
		} {
			if pair[0] != "" && pair[1] != "" && pair[0] != pair[1] {
				return fmt.Errorf("%w: issue %s already bound with %s %s; refusing %s", ErrConflict, binding.IssueKey, field, pair[0], pair[1])
			}
		}
		if existing.RootMessageID == "" && binding.RootMessageID != "" {
			existing.RootMessageID = binding.RootMessageID
		}
		if existing.ThreadID == "" && binding.ThreadID != "" {
			existing.ThreadID = binding.ThreadID
		}
		if existing.RequesterOpenID == "" {
			existing.RequesterOpenID = binding.RequesterOpenID
		}
		if intake.RootMessageID != "" && existing.RootMessageID == "" {
			existing.RootMessageID = intake.RootMessageID
		}
		if intake.ThreadID != "" && existing.ThreadID == "" {
			existing.ThreadID = intake.ThreadID
		}
		if existing.RequesterOpenID == "" {
			existing.RequesterOpenID = intake.RequesterOpenID
		}
		if err := checkBindingLocatorFree(tx, existing); err != nil {
			return err
		}
		_, err := tx.Exec(
			"UPDATE thread_bindings SET daemon_node_id=CASE WHEN ? != '' THEN ? ELSE daemon_node_id END,"+
				" task_id=CASE WHEN ? != '' THEN ? ELSE task_id END,"+
				" root_message_id=?, thread_id=?, requester_open_id=?,"+
				" updated_at=? WHERE issue_key=?",
			binding.DaemonNodeID, binding.DaemonNodeID,
			binding.TaskID, binding.TaskID,
			existing.RootMessageID, existing.ThreadID, existing.RequesterOpenID,
			ms(now), binding.IssueKey)
		return err
	case !errors.Is(err, ErrNotFound):
		return err
	}
	if binding.RootMessageID == "" {
		binding.RootMessageID = intake.RootMessageID
	}
	if binding.ThreadID == "" {
		binding.ThreadID = intake.ThreadID
	}
	if binding.RequesterOpenID == "" {
		binding.RequesterOpenID = intake.RequesterOpenID
	}
	if err := checkBindingLocatorFree(tx, binding); err != nil {
		return err
	}
	_, err = tx.Exec(
		"INSERT INTO thread_bindings (issue_key,daemon_node_id,task_id,bot,chat_id,root_message_id,thread_id,"+
			"requester_open_id,last_notified_state,last_attention_id,created_at,updated_at)"+
			" VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
		binding.IssueKey, binding.DaemonNodeID, binding.TaskID, binding.Bot, binding.ChatID,
		binding.RootMessageID, binding.ThreadID, binding.RequesterOpenID,
		"", 0, ms(now), ms(now))
	return err
}

// checkBindingLocatorFree rejects root/thread locators already claimed by a
// different issue in the same bot/chat scope.
func checkBindingLocatorFree(tx *Tx, binding Binding) error {
	if binding.RootMessageID != "" {
		var claimed string
		err := tx.QueryRow(
			"SELECT issue_key FROM thread_bindings WHERE bot=? AND chat_id=? AND root_message_id=? AND issue_key != ?",
			binding.Bot, binding.ChatID, binding.RootMessageID, binding.IssueKey).Scan(&claimed)
		switch {
		case err == nil:
			return fmt.Errorf("%w: root message %s already bound to %s", ErrConflict, binding.RootMessageID, claimed)
		case errors.Is(err, sql.ErrNoRows):
		default:
			return err
		}
	}
	if binding.ThreadID != "" {
		var claimed string
		err := tx.QueryRow(
			"SELECT issue_key FROM thread_bindings WHERE bot=? AND chat_id=? AND thread_id=? AND issue_key != ?",
			binding.Bot, binding.ChatID, binding.ThreadID, binding.IssueKey).Scan(&claimed)
		switch {
		case err == nil:
			return fmt.Errorf("%w: thread %s already bound to %s", ErrConflict, binding.ThreadID, claimed)
		case errors.Is(err, sql.ErrNoRows):
		default:
			return err
		}
	}
	return nil
}
