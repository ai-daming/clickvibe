package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// seedBoundIssue promotes a fresh intake into a thread binding whose root
// message is already confirmed, returning the canonical issue key.
func seedBoundIssue(t *testing.T, db *Store, number int, root string) string {
	t.Helper()
	ctx := context.Background()
	id := fmt.Sprintf("intake-%d", number)
	seedIntake(t, db, id, root)
	if err := db.TransitionIntake(ctx, id, IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("1b-coach/mr-1b#%d", number)
	if err := db.CompletePromotion(ctx, id, Binding{
		IssueKey: key, Bot: "main-bot", ChatID: "oc_group",
	}); err != nil {
		t.Fatal(err)
	}
	return key
}

// seedExternalBinding reserves a Daemon-linked placeholder binding whose
// root message is not confirmed yet, returning the issue key and the root
// outbox key whose completion confirms the root.
func seedExternalBinding(t *testing.T, db *Store, number int) (issueKey, rootOutboxKey string) {
	t.Helper()
	key := fmt.Sprintf("1b-coach/mr-1b#%d", number)
	rootKey := fmt.Sprintf("root:%d", number)
	if _, err := db.ReserveExternalBinding(context.Background(), Binding{
		IssueKey:     key,
		Bot:          "main-bot",
		ChatID:       "oc_group",
		DaemonNodeID: "daming-ubuntu",
		TaskID:       fmt.Sprintf("task-%d", number),
	}, Outbox{Key: rootKey, Payload: []byte(`{"text":"new topic"}`)}); err != nil {
		t.Fatal(err)
	}
	return key, rootKey
}

func storedRootReaction(t *testing.T, db *Store, bot, root string) rootReactionRow {
	t.Helper()
	row, err := scanRootReaction(db.db.QueryRow(
		"SELECT "+rootReactionColumns+" FROM root_reactions WHERE bot=? AND root_message_id=?", bot, root))
	if err != nil {
		t.Fatalf("stored root reaction %s/%s: %v", bot, root, err)
	}
	return row
}

func storedStaging(t *testing.T, db *Store, key string) (emoji string, found bool) {
	t.Helper()
	err := db.db.QueryRow(
		"SELECT desired_emoji FROM root_reaction_staging WHERE issue_key=?", key).Scan(&emoji)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatalf("staged root reaction %s: %v", key, err)
	}
	return emoji, true
}

func TestSetRootReactionDesiredValidation(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)

	if err := db.SetRootReactionDesired(ctx, "not-a-key", "OK"); err == nil {
		t.Fatal("malformed issue key must fail")
	}
	if err := db.SetRootReactionDesired(ctx, "1b-coach/mr-1b#15", "OK"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("desired on unknown issue: %v", err)
	}

	key := seedBoundIssue(t, db, 15, "om_root15")
	if err := db.SetRootReactionDesired(ctx, "1B-Coach/MR-1B#015", "OK"); err != nil {
		t.Fatalf("zero-padded key must canonicalize: %v", err)
	}
	row := storedRootReaction(t, db, "main-bot", "om_root15")
	if row.IssueKey != key || row.DesiredEmoji != "OK" || row.State != RootReactionIdle {
		t.Fatalf("stored desired: %+v", row)
	}
	if err := db.SetRootReactionDesired(ctx, key, "   "); err == nil {
		t.Fatal("blank-but-nonempty emoji must fail instead of silently removing")
	}
	if err := db.SetRootReactionDesired(ctx, key, strings.Repeat("OK", 40)); err == nil {
		t.Fatal("oversized emoji must fail")
	}
	if err := db.SetRootReactionDesired(ctx, key, "  DONE  "); err != nil {
		t.Fatalf("emoji must trim before storing: %v", err)
	}
	if row := storedRootReaction(t, db, "main-bot", "om_root15"); row.DesiredEmoji != "DONE" {
		t.Fatalf("trimmed desired: %q", row.DesiredEmoji)
	}
}

func TestRootReactionClaimLifecycle(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	key := seedBoundIssue(t, db, 14, "om_root14")

	// The same desired emoji twice before any claim stays one operation.
	if err := db.SetRootReactionDesired(ctx, key, "OK"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetRootReactionDesired(ctx, key, "OK"); err != nil {
		t.Fatal(err)
	}
	first, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if first.Bot != "main-bot" || first.MessageID != "om_root14" ||
		first.DesiredEmoji != "OK" || first.AppliedEmoji != "" || first.ReactionID != "" {
		t.Fatalf("first claim must snapshot a create: %+v", first)
	}
	if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a sending record must not re-claim: %v", err)
	}
	if err := db.CompleteRootReaction(ctx, first, "om_react_14"); err != nil {
		t.Fatal(err)
	}

	// Re-setting the same emoji is a no-op: nothing deliverable.
	if err := db.SetRootReactionDesired(ctx, key, "OK"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("same emoji must be a no-op: %v", err)
	}
	row := storedRootReaction(t, db, "main-bot", "om_root14")
	if row.AppliedEmoji != "OK" || row.ReactionID != "om_react_14" || row.State != RootReactionIdle {
		t.Fatalf("applied state after no-op: %+v", row)
	}

	// Switching emojis deletes the old reaction first, then creates the new
	// one; both operations converge.
	if err := db.SetRootReactionDesired(ctx, key, "DONE"); err != nil {
		t.Fatal(err)
	}
	del, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if del.ReactionID != "om_react_14" || del.DesiredEmoji != "DONE" || del.AppliedEmoji != "OK" {
		t.Fatalf("a switch must claim the delete first: %+v", del)
	}
	if err := db.CompleteRootReaction(ctx, del, ""); err != nil {
		t.Fatal(err)
	}
	cr, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cr.ReactionID != "" || cr.DesiredEmoji != "DONE" || cr.AppliedEmoji != "" {
		t.Fatalf("after the delete the create must claim: %+v", cr)
	}
	if err := db.CompleteRootReaction(ctx, cr, "om_react_14b"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("converged state must not claim: %v", err)
	}
}

func TestRootReactionDesiredChangesDuringFlight(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	key := seedBoundIssue(t, db, 13, "om_root13")

	if err := db.SetRootReactionDesired(ctx, key, "OK"); err != nil {
		t.Fatal(err)
	}
	create, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A desired change during the create keeps the sending state intact
	// while the claimed snapshot stays frozen in the item.
	if err := db.SetRootReactionDesired(ctx, key, "DONE"); err != nil {
		t.Fatal(err)
	}
	row := storedRootReaction(t, db, "main-bot", "om_root13")
	if row.State != RootReactionSending || row.DesiredEmoji != "DONE" {
		t.Fatalf("desired change during create: %+v", row)
	}
	if err := db.CompleteRootReaction(ctx, create, "om_react_13a"); err != nil {
		t.Fatal(err)
	}
	row = storedRootReaction(t, db, "main-bot", "om_root13")
	if row.AppliedEmoji != "OK" || row.ReactionID != "om_react_13a" || row.DesiredEmoji != "DONE" {
		t.Fatalf("create must apply the claimed emoji, not the later desired: %+v", row)
	}

	// Desired changing during a delete: completion preserves the latest
	// desired so the follow-up create uses it.
	del, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if del.ReactionID != "om_react_13a" {
		t.Fatalf("expected the delete claim: %+v", del)
	}
	if err := db.SetRootReactionDesired(ctx, key, "THUMBSUP"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteRootReaction(ctx, del, ""); err != nil {
		t.Fatal(err)
	}
	cr, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cr.DesiredEmoji != "THUMBSUP" || cr.ReactionID != "" {
		t.Fatalf("follow-up create must use the latest desired: %+v", cr)
	}
	if err := db.CompleteRootReaction(ctx, cr, "om_react_13b"); err != nil {
		t.Fatal(err)
	}

	// Cancellation during a create: after the applied reaction is deleted
	// nothing remains to do.
	if err := db.SetRootReactionDesired(ctx, key, ""); err != nil {
		t.Fatal(err)
	}
	cancel, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cancel.ReactionID != "om_react_13b" || cancel.DesiredEmoji != "" {
		t.Fatalf("cancellation must claim the delete: %+v", cancel)
	}
	if err := db.CompleteRootReaction(ctx, cancel, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancelled state must not claim: %v", err)
	}
	row = storedRootReaction(t, db, "main-bot", "om_root13")
	if row.DesiredEmoji != "" || row.AppliedEmoji != "" || row.ReactionID != "" || row.State != RootReactionIdle {
		t.Fatalf("final cleared state: %+v", row)
	}
}

func TestRootReactionClaimOrder(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	key1 := seedBoundIssue(t, db, 11, "om_root11")
	key2 := seedBoundIssue(t, db, 12, "om_root12")

	if err := db.SetRootReactionDesired(ctx, key1, "OK"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetRootReactionDesired(ctx, key2, "OK"); err != nil {
		t.Fatal(err)
	}
	first, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if first.MessageID != "om_root11" {
		t.Fatalf("claims must be FIFO by desired sequence: %+v", first)
	}
	second, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if second.MessageID != "om_root12" {
		t.Fatalf("second claim must follow the desired sequence: %+v", second)
	}
	if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("all claims are in flight: %v", err)
	}
	if err := db.CompleteRootReaction(ctx, first, "om_react_11"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteRootReaction(ctx, second, "om_react_12"); err != nil {
		t.Fatal(err)
	}
	// A removal claim carries the issue's own reaction id only.
	if err := db.SetRootReactionDesired(ctx, key2, ""); err != nil {
		t.Fatal(err)
	}
	del, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if del.MessageID != "om_root12" || del.ReactionID != "om_react_12" ||
		del.DesiredEmoji != "" || del.AppliedEmoji != "OK" {
		t.Fatalf("removal claim: %+v", del)
	}
}

func TestRootReactionStagingUntilRootConfirmed(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	key, rootKey := seedExternalBinding(t, db, 21)

	// Daemon-linked binding with no confirmed root: the desired emoji
	// stages by issue key and never claims.
	if err := db.SetRootReactionDesired(ctx, key, "OK"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unconfirmed root must never claim: %v", err)
	}
	if emoji, found := storedStaging(t, db, key); !found || emoji != "OK" {
		t.Fatalf("desired must stage until the root is confirmed: %q found=%v", emoji, found)
	}

	// External root outbox delivery confirms the root; the claim path
	// resolves the staging record through thread_bindings.
	if err := db.CompleteOutbox(ctx, rootKey, "om_root21"); err != nil {
		t.Fatal(err)
	}
	item, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatalf("staged desired must materialize and claim: %v", err)
	}
	if item.Bot != "main-bot" || item.MessageID != "om_root21" || item.DesiredEmoji != "OK" ||
		item.AppliedEmoji != "" || item.ReactionID != "" {
		t.Fatalf("materialized claim must resolve the binding root: %+v", item)
	}
	if _, found := storedStaging(t, db, key); found {
		t.Fatal("staging must be consumed by materialization")
	}
	if err := db.CompleteRootReaction(ctx, item, "om_react_21"); err != nil {
		t.Fatal(err)
	}
	row := storedRootReaction(t, db, "main-bot", "om_root21")
	if row.AppliedEmoji != "OK" || row.IssueKey != key {
		t.Fatalf("applied row: %+v", row)
	}
	// Materialization must never duplicate the per-issue record.
	var records int
	if err := db.db.QueryRow(
		"SELECT COUNT(*) FROM root_reactions WHERE issue_key=?", key).Scan(&records); err != nil {
		t.Fatal(err)
	}
	if records != 1 {
		t.Fatalf("one record per issue: %d", records)
	}

	// A staged removal materializes into an idle record with nothing to do.
	key2, rootKey2 := seedExternalBinding(t, db, 22)
	if err := db.SetRootReactionDesired(ctx, key2, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a staged removal must not claim: %v", err)
	}
	if err := db.CompleteOutbox(ctx, rootKey2, "om_root22"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a materialized removal with no applied reaction must not claim: %v", err)
	}
	row2 := storedRootReaction(t, db, "main-bot", "om_root22")
	if row2.State != RootReactionIdle || row2.DesiredEmoji != "" || row2.AppliedEmoji != "" {
		t.Fatalf("materialized removal row: %+v", row2)
	}
	if _, found := storedStaging(t, db, key2); found {
		t.Fatal("a no-op staging record must still be consumed")
	}
}

func TestRootReactionStagingRacingRootArrival(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	key, rootKey := seedExternalBinding(t, db, 31)

	// Desired staged while the root was unknown; the root arrives; the
	// newer direct desired state must win over the staged emoji because
	// the direct write removes the staging row in the same transaction.
	if err := db.SetRootReactionDesired(ctx, key, "OK"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, rootKey, "om_root31"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetRootReactionDesired(ctx, key, "DONE"); err != nil {
		t.Fatal(err)
	}
	if _, found := storedStaging(t, db, key); found {
		t.Fatal("the direct desired write must retire the staging record")
	}
	item, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if item.DesiredEmoji != "DONE" {
		t.Fatalf("the newer desired must win over the stale staged OK: %+v", item)
	}
	if err := db.CompleteRootReaction(ctx, item, "om_react_31"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("converged state must not claim: %v", err)
	}
	row := storedRootReaction(t, db, "main-bot", "om_root31")
	if row.AppliedEmoji != "DONE" || row.ReactionID != "om_react_31" {
		t.Fatalf("converged record: %+v", row)
	}
}

func TestRootReactionUncertainParking(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	key := seedBoundIssue(t, db, 16, "om_root16")

	if err := db.SetRootReactionDesired(ctx, key, "OK"); err != nil {
		t.Fatal(err)
	}
	item, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.MarkRootReactionUncertain(ctx, item); err != nil {
		t.Fatal(err)
	}
	row := storedRootReaction(t, db, "main-bot", "om_root16")
	if row.State != RootReactionUncertain {
		t.Fatalf("parked record: %+v", row)
	}
	if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("uncertain records must never re-claim: %v", err)
	}
	// Even a desired change keeps the record parked.
	if err := db.SetRootReactionDesired(ctx, key, "DONE"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a desired change must not resurrect uncertainty: %v", err)
	}
	row = storedRootReaction(t, db, "main-bot", "om_root16")
	if row.State != RootReactionUncertain || row.DesiredEmoji != "DONE" {
		t.Fatalf("parked record after desired change: %+v", row)
	}
	// Repeating the mark for the exact same record is idempotent.
	if err := db.MarkRootReactionUncertain(ctx, item); err != nil {
		t.Fatalf("idempotent re-mark: %v", err)
	}
	// A mismatched snapshot on an uncertain record conflicts.
	mismatch := item
	mismatch.ReactionID = "om_preexisting"
	if err := db.MarkRootReactionUncertain(ctx, mismatch); !errors.Is(err, ErrConflict) {
		t.Fatalf("mark with a mismatched snapshot: %v", err)
	}

	// Marking a finished record and an unknown record fail safely.
	key2 := seedBoundIssue(t, db, 17, "om_root17")
	if err := db.SetRootReactionDesired(ctx, key2, "OK"); err != nil {
		t.Fatal(err)
	}
	idle, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteRootReaction(ctx, idle, "om_react_17"); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkRootReactionUncertain(ctx, idle); !errors.Is(err, ErrConflict) {
		t.Fatalf("mark on a finished record: %v", err)
	}
	if err := db.MarkRootReactionUncertain(ctx, RootReaction{Bot: "main-bot", MessageID: "om_missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("mark on a missing record: %v", err)
	}
}

func TestRootReactionSendingConvertedOnRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	key := seedBoundIssue(t, db, 18, "om_root18")
	if err := db.SetRootReactionDesired(ctx, key, "OK"); err != nil {
		t.Fatal(err)
	}
	item, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Writable startup must transactionally convert the residual sending
	// state to uncertain; the record is never retried automatically.
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen must convert residual sending: %v", err)
	}
	row := storedRootReaction(t, reopened, "main-bot", "om_root18")
	if row.State != RootReactionUncertain || row.DesiredEmoji != "OK" {
		t.Fatalf("residual sending must convert to uncertain: %+v", row)
	}
	if _, err := reopened.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a converted record must never auto-retry: %v", err)
	}
	// The pre-restart item is stale: completion fails safely, and marking
	// is idempotent because the record already sits in the same uncertainty.
	if err := reopened.CompleteRootReaction(ctx, item, "om_react_18"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale completion after restart: %v", err)
	}
	if err := reopened.MarkRootReactionUncertain(ctx, item); err != nil {
		t.Fatalf("stale mark after restart must stay idempotent: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRootReactionCompleteFailSafely(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	key := seedBoundIssue(t, db, 19, "om_root19")
	if err := db.SetRootReactionDesired(ctx, key, "DONE"); err != nil {
		t.Fatal(err)
	}
	item, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if err := db.CompleteRootReaction(ctx, item, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("create completion without a reaction id: %v", err)
	}
	if err := db.CompleteRootReaction(ctx, item, "   "); !errors.Is(err, ErrConflict) {
		t.Fatalf("create completion with a blank reaction id: %v", err)
	}
	if err := db.CompleteRootReaction(ctx, RootReaction{Bot: "main-bot", MessageID: "om_missing"}, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("completion on a missing row: %v", err)
	}
	if err := db.CompleteRootReaction(ctx, RootReaction{}, "x"); err == nil {
		t.Fatal("completion without locators must fail")
	}

	// A claimed item whose reaction id does not match the sending record
	// is rejected without mutating it.
	tampered := item
	tampered.ReactionID = "om_preexisting"
	if err := db.CompleteRootReaction(ctx, tampered, "om_react_19"); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-operation completion: %v", err)
	}
	row := storedRootReaction(t, db, "main-bot", "om_root19")
	if row.State != RootReactionSending || row.ReactionID != "" || row.AppliedEmoji != "" {
		t.Fatalf("a rejected completion must leave the sending row alone: %+v", row)
	}

	if err := db.CompleteRootReaction(ctx, item, "om_react_19"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteRootReaction(ctx, item, "om_react_19"); !errors.Is(err, ErrConflict) {
		t.Fatalf("replayed completion on the now idle row: %v", err)
	}

	// A delete completion must not carry a reaction id.
	if err := db.SetRootReactionDesired(ctx, key, ""); err != nil {
		t.Fatal(err)
	}
	del, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteRootReaction(ctx, del, "om_stray"); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete completion with a reaction id: %v", err)
	}
	if err := db.CompleteRootReaction(ctx, del, ""); err != nil {
		t.Fatal(err)
	}
	row = storedRootReaction(t, db, "main-bot", "om_root19")
	if row.AppliedEmoji != "" || row.ReactionID != "" || row.State != RootReactionIdle || row.DesiredEmoji != "" {
		t.Fatalf("completed delete: %+v", row)
	}
}

func TestRootReactionMigrationFromOldSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.sqlite")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// The relevant pre-#228 tables, including the historical bridge's
	// intakes table used to identify an unversioned database.
	oldSchema := `
CREATE TABLE IF NOT EXISTS intakes (
	id TEXT PRIMARY KEY,
	bot TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	repo TEXT NOT NULL,
	root_message_id TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	requester_open_id TEXT NOT NULL,
	state TEXT NOT NULL,
	issue_key TEXT NOT NULL DEFAULT '',
	duplicate_issue_key TEXT NOT NULL DEFAULT '',
	promotion_phase TEXT NOT NULL DEFAULT '',
	manual_attachment_names TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS thread_bindings (
	issue_key TEXT PRIMARY KEY,
	daemon_node_id TEXT NOT NULL DEFAULT '',
	task_id TEXT NOT NULL DEFAULT '',
	bot TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	root_message_id TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	requester_open_id TEXT NOT NULL DEFAULT '',
	last_notified_state TEXT NOT NULL DEFAULT '',
	last_attention_id INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS binding_root
	ON thread_bindings (bot, chat_id, root_message_id) WHERE root_message_id != '';
CREATE UNIQUE INDEX IF NOT EXISTS binding_thread
	ON thread_bindings (bot, chat_id, thread_id) WHERE thread_id != '';
CREATE INDEX IF NOT EXISTS binding_task ON thread_bindings (daemon_node_id, task_id);
CREATE TABLE IF NOT EXISTS outbox (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	key TEXT NOT NULL UNIQUE,
	bot TEXT NOT NULL DEFAULT '',
	chat_id TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	root_message_id TEXT NOT NULL DEFAULT '',
	issue_key TEXT NOT NULL DEFAULT '',
	message_id TEXT NOT NULL DEFAULT '',
	payload BLOB NOT NULL,
	root INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'pending',
	first_attempt_at INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS outbox_pending ON outbox (status, id);
`
	if _, err := legacy.Exec(oldSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(
		"INSERT INTO thread_bindings (issue_key,daemon_node_id,task_id,bot,chat_id,root_message_id,thread_id," +
			"requester_open_id,created_at,updated_at) VALUES" +
			" ('1b-coach/mr-1b#61','daming-ubuntu','task-61','main-bot','oc_group','om_root61','om_root61','ou_r',11,12)",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(
		"INSERT INTO outbox (key,bot,chat_id,issue_key,payload,root,status,created_at)"+
			" VALUES ('notify:61','main-bot','oc_group','1b-coach/mr-1b#61',?,1,'pending',13)",
		[]byte("{}"),
	); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	// Read-only inspection of the unmigrated database neither creates the
	// new tables nor touches existing contents.
	reader, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("read-only open: %v", err)
	}
	var tables int
	if err := reader.db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table'" +
			" AND name IN ('root_reactions','root_reaction_staging')").Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 0 {
		t.Fatalf("read-only open must not migrate: %d reaction tables found", tables)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}

	// Writable open migrates: legacy rows survive and the reaction store
	// starts with nothing deliverable.
	db, err := Open(path)
	if err != nil {
		t.Fatalf("migrating open: %v", err)
	}
	if snapshots := bridgeSnapshotPaths(t, path); len(snapshots) != 1 {
		t.Fatalf("want one pre-migration snapshot, got %v", snapshots)
	}
	if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("migrated database must start with nothing deliverable: %v", err)
	}
	binding, err := db.BindingByIssue(ctx, "1b-coach/mr-1b#61")
	if err != nil {
		t.Fatal(err)
	}
	if binding.RootMessageID != "om_root61" || binding.TaskID != "task-61" {
		t.Fatalf("legacy binding altered: %+v", binding)
	}
	legacyItem, err := db.OutboxItem(ctx, "notify:61")
	if err != nil {
		t.Fatal(err)
	}
	if legacyItem.Status != OutboxPending || !legacyItem.Root {
		t.Fatalf("legacy outbox altered: %+v", legacyItem)
	}

	// The migrated database serves the full protocol immediately.
	if err := db.SetRootReactionDesired(ctx, "1B-Coach/MR-1B#61", "OK"); err != nil {
		t.Fatal(err)
	}
	claimed, err := db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.MessageID != "om_root61" {
		t.Fatalf("claim on the migrated database: %+v", claimed)
	}
	if err := db.CompleteRootReaction(ctx, claimed, "om_react_61"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Repeated reopens stay idempotent without disturbing migrated rows.
	for round := 1; round <= 3; round++ {
		db, err = Open(path)
		if err != nil {
			t.Fatalf("open round %d: %v", round, err)
		}
		if _, err := db.ClaimRootReaction(ctx); !errors.Is(err, ErrNotFound) {
			t.Fatalf("round %d: claim after migration: %v", round, err)
		}
		binding, err = db.BindingByIssue(ctx, "1b-coach/mr-1b#61")
		if err != nil || binding.RootMessageID != "om_root61" {
			t.Fatalf("round %d: binding %+v err %v", round, binding, err)
		}
		row := storedRootReaction(t, db, "main-bot", "om_root61")
		if row.AppliedEmoji != "OK" || row.ReactionID != "om_react_61" || row.State != RootReactionIdle {
			t.Fatalf("round %d: migrated reaction state disturbed: %+v", round, row)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRootReactionConcurrentDesiredChanges(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	key := seedBoundIssue(t, db, 41, "om_root41")

	// completeClaim finishes the claimed operation against its matching
	// sending row and returns true when it was a create.
	completeClaim := func(item RootReaction, n int) {
		t.Helper()
		var err error
		if item.ReactionID == "" {
			err = db.CompleteRootReaction(ctx, item, fmt.Sprintf("om_react_41_%d", n))
		} else {
			err = db.CompleteRootReaction(ctx, item, "")
		}
		if err != nil {
			t.Fatalf("complete during concurrent desired changes: %v", err)
		}
	}

	// The desired state keeps moving while claims complete; every claimed
	// snapshot must complete against its matching sending row and the
	// record must converge on the final desired emoji.
	done := make(chan struct{})
	go func() {
		defer close(done)
		sequence := []string{"OK", "", "DONE", "", "OK", "THUMBSUP"}
		for round := 0; round < 8; round++ {
			for _, emoji := range sequence {
				if err := db.SetRootReactionDesired(ctx, key, emoji); err != nil {
					t.Errorf("concurrent set: %v", err)
					return
				}
			}
		}
	}()

	// Interleave completions with the setter for as long as it runs.
	interleaved := 0
	for settled := false; !settled; {
		item, err := db.ClaimRootReaction(ctx)
		switch {
		case err == nil:
			completeClaim(item, interleaved)
			interleaved++
		case errors.Is(err, ErrNotFound):
			select {
			case <-done:
				settled = true
			default:
				time.Sleep(time.Millisecond)
			}
		default:
			t.Fatalf("claim during concurrent desired changes: %v", err)
		}
	}

	// All desired writes are committed now: draining to a dry sweep must
	// converge the record no matter how the interleaving sampled it.
	for drained := 0; ; drained++ {
		item, err := db.ClaimRootReaction(ctx)
		if errors.Is(err, ErrNotFound) {
			if interleaved+drained < 1 {
				t.Fatal("expected at least one delivered operation")
			}
			break
		}
		if err != nil {
			t.Fatalf("post-setter claim: %v", err)
		}
		completeClaim(item, interleaved+drained)
	}

	row := storedRootReaction(t, db, "main-bot", "om_root41")
	if row.State != RootReactionIdle {
		t.Fatalf("record must end idle: %+v", row)
	}
	if row.DesiredEmoji != "THUMBSUP" || row.AppliedEmoji != "THUMBSUP" || row.ReactionID == "" {
		t.Fatalf("record must converge on the final desired emoji: %+v", row)
	}
}
