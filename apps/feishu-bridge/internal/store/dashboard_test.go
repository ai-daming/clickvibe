package store

// Offline failure and success tests for the durable dashboard card CAS
// layer (issue #243): guarded create/patch dispatch, receipt commits,
// definite refusals, durable quarantine across SQLite close+reopen, the
// authorized-replacement release, one-shot pin markers and the additive
// version-2 → version-3 migration.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func dashboardKey(bot, chatID string) (string, string) { return bot, chatID }

func TestDashboardCardAbsent(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	card, err := db.DashboardCard(ctx, "main-bot", "oc_chat")
	if err != nil || card != nil {
		t.Fatalf("missing row must read as absent: card=%+v err=%v", card, err)
	}
	if _, _, err := db.BeginDashboardCreate(ctx, "", "oc_chat", "h", "c"); !errors.Is(err, ErrConflict) {
		t.Fatalf("empty bot: %v", err)
	}
	if _, _, err := db.BeginDashboardCreate(ctx, "main-bot", "oc_chat", "", "c"); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing fingerprint: %v", err)
	}
	if _, _, err := db.BeginDashboardCreate(ctx, "main-bot", "oc_chat", "h", string(make([]byte, maxDashboardContentBytes+1))); !errors.Is(err, ErrConflict) {
		t.Fatalf("oversized content: %v", err)
	}
}

func TestDashboardCreateLifecycle(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	bot, chat := dashboardKey("main-bot", "oc_chat")

	gen, acquired, err := db.BeginDashboardCreate(ctx, bot, chat, "hash-1", "content-1")
	if err != nil || !acquired || gen == "" {
		t.Fatalf("first create begin: gen=%q acquired=%v err=%v", gen, acquired, err)
	}
	// A second begin must be refused while the first is in flight.
	if _, acquiredAgain, err := db.BeginDashboardCreate(ctx, bot, chat, "hash-2", "content-2"); err != nil || acquiredAgain {
		t.Fatalf("second create begin must not acquire: acquired=%v err=%v", acquiredAgain, err)
	}
	card, err := db.DashboardCard(ctx, bot, chat)
	if err != nil || card.State != DashboardCreating || card.PendingHash != "hash-1" || card.PendingContent != "content-1" {
		t.Fatalf("in-flight row: %+v err=%v", card, err)
	}
	// Stale finalize (wrong generation) is a conflict.
	if err := db.CompleteDashboardCreate(ctx, bot, chat, "wrong-gen", "om_card_1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale finalize: %v", err)
	}
	if err := db.CompleteDashboardCreate(ctx, bot, chat, gen, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("receipt without message id: %v", err)
	}
	// The receipt persists message id and successful content hash together.
	if err := db.CompleteDashboardCreate(ctx, bot, chat, gen, "om_card_1"); err != nil {
		t.Fatalf("complete create: %v", err)
	}
	card, err = db.DashboardCard(ctx, bot, chat)
	if err != nil {
		t.Fatal(err)
	}
	if card.State != DashboardLive || card.MessageID != "om_card_1" || card.ContentHash != "hash-1" ||
		card.Content != "content-1" || card.PendingHash != "" || card.Generation != "" {
		t.Fatalf("live row after receipt: %+v", card)
	}
}

func TestDashboardCreateReleaseKeepsReplacementLineage(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	bot, chat := dashboardKey("main-bot", "oc_chat")

	gen, acquired, err := db.BeginDashboardCreate(ctx, bot, chat, "h", "c")
	if err != nil || !acquired {
		t.Fatalf("begin: %v %v", acquired, err)
	}
	if err := db.ReleaseDashboardCreate(ctx, bot, chat, gen); err != nil {
		t.Fatalf("release: %v", err)
	}
	card, err := db.DashboardCard(ctx, bot, chat)
	if err != nil || card.State != DashboardAbsent || card.PendingHash != "" || card.Generation != "" {
		t.Fatalf("released row: %+v err=%v", card, err)
	}
	// After release, creating again is possible.
	if _, acquired, err = db.BeginDashboardCreate(ctx, bot, chat, "h2", "c2"); err != nil || !acquired {
		t.Fatalf("re-begin after release: %v %v", acquired, err)
	}
}

func TestDashboardPatchGuardedFingerprint(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	bot, chat := dashboardKey("main-bot", "oc_chat")

	gen, _, err := db.BeginDashboardCreate(ctx, bot, chat, "hash-a", "content-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteDashboardCreate(ctx, bot, chat, gen, "om_card_1"); err != nil {
		t.Fatal(err)
	}
	// The fingerprint guard: only the exact stored hash acquires.
	if _, acquired, err := db.BeginDashboardPatch(ctx, bot, chat, "om_card_1", "hash-stale", "hash-b", "content-b"); err != nil || acquired {
		t.Fatalf("stale fingerprint must not acquire: acquired=%v err=%v", acquired, err)
	}
	pgen, acquired, err := db.BeginDashboardPatch(ctx, bot, chat, "om_card_1", "hash-a", "hash-b", "content-b")
	if err != nil || !acquired {
		t.Fatalf("patch begin: acquired=%v err=%v", acquired, err)
	}
	if _, acquiredAgain, err := db.BeginDashboardPatch(ctx, bot, chat, "om_card_1", "hash-a", "hash-c", "content-c"); err != nil || acquiredAgain {
		t.Fatalf("second patch must not acquire: %v %v", acquiredAgain, err)
	}
	if err := db.CompleteDashboardPatch(ctx, bot, chat, pgen); err != nil {
		t.Fatalf("complete patch: %v", err)
	}
	card, err := db.DashboardCard(ctx, bot, chat)
	if err != nil {
		t.Fatal(err)
	}
	if card.State != DashboardLive || card.ContentHash != "hash-b" || card.Content != "content-b" || card.PendingHash != "" {
		t.Fatalf("row after patch receipt: %+v", card)
	}
	// A definite not-applied refusal releases back to the old view.
	pgen, _, err = db.BeginDashboardPatch(ctx, bot, chat, "om_card_1", "hash-b", "hash-c", "content-c")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReleaseDashboardPatch(ctx, bot, chat, pgen); err != nil {
		t.Fatalf("release patch: %v", err)
	}
	card, err = db.DashboardCard(ctx, bot, chat)
	if err != nil {
		t.Fatal(err)
	}
	if card.State != DashboardLive || card.ContentHash != "hash-b" || card.Content != "content-b" || card.PendingHash != "" {
		t.Fatalf("row after patch release: %+v", card)
	}
}

func TestDashboardReplacementRelease(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	bot, chat := dashboardKey("main-bot", "oc_chat")

	gen, _, err := db.BeginDashboardCreate(ctx, bot, chat, "hash-a", "content-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteDashboardCreate(ctx, bot, chat, gen, "om_card_1"); err != nil {
		t.Fatal(err)
	}
	pgen, _, err := db.BeginDashboardPatch(ctx, bot, chat, "om_card_1", "hash-a", "hash-b", "content-b")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReleaseDashboardReplacement(ctx, bot, chat, pgen, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("replacement without old message id: %v", err)
	}
	if err := db.ReleaseDashboardReplacement(ctx, bot, chat, pgen, "om_card_1"); err != nil {
		t.Fatalf("replacement release: %v", err)
	}
	card, err := db.DashboardCard(ctx, bot, chat)
	if err != nil {
		t.Fatal(err)
	}
	if card.State != DashboardAbsent || card.MessageID != "" || card.ContentHash != "" || card.Content != "" ||
		card.PendingHash != "" || card.PendingContent != "" || card.Generation != "" ||
		card.PinState != DashboardPinPending || card.Cause != DashboardReplacedCausePrefix+"om_card_1" {
		t.Fatalf("row after replacement release: %+v", card)
	}
}

func TestDashboardQuarantineSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	bot, chat := dashboardKey("main-bot", "oc_chat")
	gen, _, err := db.BeginDashboardCreate(ctx, bot, chat, "hash-a", "content-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteDashboardCreate(ctx, bot, chat, gen, "om_card_1"); err != nil {
		t.Fatal(err)
	}
	pgen, _, err := db.BeginDashboardPatch(ctx, bot, chat, "om_card_1", "hash-a", "hash-b", "content-b")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.QuarantineDashboard(ctx, bot, chat, pgen, "patch not confirmed status=500 code=unknown"); err != nil {
		t.Fatalf("quarantine: %v", err)
	}
	// Quarantine also works from a crash-leftover creating row.
	gen2, acquired, err := db.BeginDashboardCreate(ctx, "other-bot", "oc_other", "h", "c")
	if err != nil || !acquired {
		t.Fatalf("second route begin: %v %v", acquired, err)
	}
	if err := db.QuarantineDashboard(ctx, "other-bot", "oc_other", gen2, ""); err != nil {
		t.Fatalf("quarantine create: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen: the quarantine must survive the restart unchanged, and a
	// stale-generation quarantine must be refused.
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	card, err := reopened.DashboardCard(ctx, bot, chat)
	if err != nil {
		t.Fatal(err)
	}
	if card.State != DashboardQuarantined || card.MessageID != "om_card_1" ||
		card.PendingHash != "hash-b" || card.PendingContent != "content-b" ||
		card.Generation != pgen || card.Cause == "" {
		t.Fatalf("quarantine lost across reopen: %+v", card)
	}
	other, err := reopened.DashboardCard(ctx, "other-bot", "oc_other")
	if err != nil || other.State != DashboardQuarantined {
		t.Fatalf("create quarantine lost across reopen: %+v err=%v", other, err)
	}
	if err := reopened.QuarantineDashboard(ctx, bot, chat, pgen, "again"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale quarantine: %v", err)
	}
	// A quarantined row cannot begin create or patch.
	if _, acquired, err := reopened.BeginDashboardCreate(ctx, bot, chat, "h", "c"); err != nil || acquired {
		t.Fatalf("create while quarantined: %v %v", acquired, err)
	}
	if _, acquired, err := reopened.BeginDashboardPatch(ctx, bot, chat, "om_card_1", "hash-a", "h2", "c2"); err != nil || acquired {
		t.Fatalf("patch while quarantined: %v %v", acquired, err)
	}
	// Reconciliation release returns the proven view.
	// The release must present the quarantined attempt's identity: a
	// foreign generation or a hash other than the pending one is refused.
	if err := reopened.ReleaseDashboardQuarantine(ctx, bot, chat, "wrong-gen", "hash-b", "content-b"); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign generation release: %v", err)
	}
	if err := reopened.ReleaseDashboardQuarantine(ctx, bot, chat, pgen, "hash-a", "content-a"); !errors.Is(err, ErrConflict) {
		t.Fatalf("non-pending hash release: %v", err)
	}
	if err := reopened.ReleaseDashboardQuarantine(ctx, bot, chat, pgen, "hash-b", "content-b"); err != nil {
		t.Fatalf("release quarantine: %v", err)
	}
	card, err = reopened.DashboardCard(ctx, bot, chat)
	if err != nil {
		t.Fatal(err)
	}
	if card.State != DashboardLive || card.ContentHash != "hash-b" || card.Content != "content-b" ||
		card.PendingHash != "" || card.Cause != "" {
		t.Fatalf("row after reconciliation release: %+v", card)
	}
}

func TestDashboardPinOneShot(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	bot, chat := dashboardKey("main-bot", "oc_chat")

	if acquired, err := db.BeginDashboardPin(ctx, bot, chat, "om_missing"); err != nil || acquired {
		t.Fatalf("pin without a row: %v %v", acquired, err)
	}
	gen, _, err := db.BeginDashboardCreate(ctx, bot, chat, "h", "c")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteDashboardCreate(ctx, bot, chat, gen, "om_card_1"); err != nil {
		t.Fatal(err)
	}
	if acquired, err := db.BeginDashboardPin(ctx, bot, chat, "om_card_1"); err != nil || !acquired {
		t.Fatalf("first pin begin: %v %v", acquired, err)
	}
	if acquired, err := db.BeginDashboardPin(ctx, bot, chat, "om_card_1"); err != nil || acquired {
		t.Fatalf("second pin begin must be refused: %v %v", acquired, err)
	}
	if err := db.FinishDashboardPin(ctx, bot, chat, "om_card_1", true); err != nil {
		t.Fatalf("pin success: %v", err)
	}
	card, err := db.DashboardCard(ctx, bot, chat)
	if err != nil || card.PinState != DashboardPinPinned {
		t.Fatalf("pinned row: %+v err=%v", card, err)
	}
	if acquired, err := db.BeginDashboardPin(ctx, bot, chat, "om_card_1"); err != nil || acquired {
		t.Fatalf("pin must never retry: %v %v", acquired, err)
	}
	if err := db.FinishDashboardPin(ctx, bot, chat, "om_card_1", true); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal finish: %v", err)
	}

	// A failed pin is terminal too.
	gen, _, err = db.BeginDashboardCreate(ctx, "other-bot", "oc_other", "h", "c")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteDashboardCreate(ctx, "other-bot", "oc_other", gen, "om_card_2"); err != nil {
		t.Fatal(err)
	}
	if acquired, err := db.BeginDashboardPin(ctx, "other-bot", "oc_other", "om_card_2"); err != nil || !acquired {
		t.Fatalf("second route pin begin: %v %v", acquired, err)
	}
	if err := db.FinishDashboardPin(ctx, "other-bot", "oc_other", "om_card_2", false); err != nil {
		t.Fatalf("pin failure: %v", err)
	}
	card, err = db.DashboardCard(ctx, "other-bot", "oc_other")
	if err != nil || card.PinState != DashboardPinFailed {
		t.Fatalf("failed pin row: %+v err=%v", card, err)
	}
}

// TestDashboardSchemaEnsureOnExistingV2 pins the existing-version
// initialization path: a database already stamped at the current schema
// version by an earlier binary (whose migrate() ran without
// dashboard_cards) opens cleanly without it, keeps every historical row,
// and gains a fully usable table only when the enabled dashboard worker
// calls EnsureDashboardSchema. Fresh databases already carry the table from
// baseSchema.
func TestDashboardSchemaEnsureOnExistingV2(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := db.now().UnixMilli()
	if _, err := db.db.Exec(`INSERT INTO intakes(id,bot,chat_id,repo,root_message_id,requester_open_id,state,issue_key,created_at,updated_at)
		VALUES ('intake-d','feishu','oc_chat','org/repo','om_root','ou_requester','collecting','',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	key := DigestKey{Bot: "main-bot", ChatID: "oc_chat", Repo: "octo/demo",
		WindowStart: digestWindowIdentity(2026, 6, 8, 0, 1)}
	if first, err := db.ClaimDigest(ctx, key); err != nil || !first {
		t.Fatalf("seed claim: %v %v", first, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Simulate an existing stamped-v2 store from an earlier binary: drop the
	// dashboard table and stamp the current version without it.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("DROP TABLE dashboard_cards"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("open existing v2 database: %v", err)
	}
	defer reopened.Close()
	var tables int
	if err := reopened.db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='dashboard_cards'").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("Open must not invent the dashboard table on a stamped store: tables=%d err=%v", tables, err)
	}
	// The enabled dashboard worker initializes on startup.
	if err := reopened.EnsureDashboardSchema(ctx); err != nil {
		t.Fatalf("ensure dashboard schema: %v", err)
	}
	if err := reopened.EnsureDashboardSchema(ctx); err != nil {
		t.Fatalf("ensure must be idempotent: %v", err)
	}
	if err := reopened.db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='dashboard_cards'").Scan(&tables); err != nil || tables != 1 {
		t.Fatalf("dashboard_cards missing after ensure: tables=%d err=%v", tables, err)
	}
	// Historical rows are untouched and the new table is fully usable.
	if exists, err := reopened.DigestClaimExists(ctx, key); err != nil || !exists {
		t.Fatalf("historical digest claim lost: exists=%v err=%v", exists, err)
	}
	intake, err := reopened.IntakeByID(ctx, "intake-d")
	if err != nil || intake.Repo != "org/repo" {
		t.Fatalf("historical row lost: %+v err=%v", intake, err)
	}
	gen, acquired, err := reopened.BeginDashboardCreate(ctx, "main-bot", "oc_chat", "h", "c")
	if err != nil || !acquired {
		t.Fatalf("begin on ensured database: %v %v", acquired, err)
	}
	if err := reopened.CompleteDashboardCreate(ctx, "main-bot", "oc_chat", gen, "om_card_m"); err != nil {
		t.Fatalf("complete on ensured database: %v", err)
	}
}

// TestDashboardSchemaFreshDatabaseHasTable pins that a brand-new database
// gains dashboard_cards from baseSchema without any ensure call.
func TestDashboardSchemaFreshDatabaseHasTable(t *testing.T) {
	db := openTestStore(t)
	var tables int
	if err := db.db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='dashboard_cards'").Scan(&tables); err != nil || tables != 1 {
		t.Fatalf("fresh database lacks dashboard_cards: tables=%d err=%v", tables, err)
	}
}
