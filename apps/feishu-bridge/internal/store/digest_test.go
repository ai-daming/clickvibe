package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// digestWindowIdentity encodes a civil local date + trigger wall clock as a
// UTC wall-clock time — the deterministic identity-only encoding shared
// with the app scheduler.
func digestWindowIdentity(y int, m time.Month, d, hour, minute int) time.Time {
	return time.Date(y, m, d, hour, minute, 0, 0, time.UTC)
}

// TestDigestClaimInsertOnce pins the insert-once claim contract: exactly one
// caller wins each window; the row's existence — not any state — is the
// suppression rule.
func TestDigestClaimInsertOnce(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	key := DigestKey{Bot: "main-bot", ChatID: "oc_chat", Repo: "octo/demo",
		WindowStart: digestWindowIdentity(2026, 6, 8, 0, 1)}

	first, err := db.ClaimDigest(ctx, key)
	if err != nil || !first {
		t.Fatalf("first claim: first=%v err=%v", first, err)
	}
	again, err := db.ClaimDigest(ctx, key)
	if err != nil || again {
		t.Fatalf("second claim must be refused: again=%v err=%v", again, err)
	}
	exists, err := db.DigestClaimExists(ctx, key)
	if err != nil || !exists {
		t.Fatalf("exists=%v err=%v", exists, err)
	}
	unknown := key
	unknown.Repo = "octo/other"
	if exists, err := db.DigestClaimExists(ctx, unknown); err != nil || exists {
		t.Fatalf("unknown window exists=%v err=%v", exists, err)
	}
	if _, err := db.ClaimDigest(ctx, DigestKey{ChatID: "oc_chat", Repo: "octo/demo",
		WindowStart: digestWindowIdentity(2026, 6, 8, 0, 1)}); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing bot: %v", err)
	}
	if _, err := db.ClaimDigest(ctx, DigestKey{Bot: "main-bot", ChatID: "oc_chat", Repo: "octo/demo"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing identity: %v", err)
	}
}

// TestDigestClaimIdentityIsolation pins that every component of the key
// isolates claims: bot, chat, canonical repo and the civil window identity.
func TestDigestClaimIdentityIsolation(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	base := DigestKey{Bot: "main-bot", ChatID: "oc_chat", Repo: "octo/demo",
		WindowStart: digestWindowIdentity(2026, 6, 8, 0, 1)}
	if first, err := db.ClaimDigest(ctx, base); err != nil || !first {
		t.Fatalf("base claim: %v %v", first, err)
	}
	variants := []DigestKey{
		{Bot: "other-bot", ChatID: base.ChatID, Repo: base.Repo, WindowStart: base.WindowStart},
		{Bot: base.Bot, ChatID: "oc_other", Repo: base.Repo, WindowStart: base.WindowStart},
		{Bot: base.Bot, ChatID: base.ChatID, Repo: "octo/other", WindowStart: base.WindowStart},
		// A different civil day's trigger — not the same window even at the
		// same wall clock.
		{Bot: base.Bot, ChatID: base.ChatID, Repo: base.Repo, WindowStart: digestWindowIdentity(2026, 6, 9, 0, 1)},
		// A different trigger on the same civil day.
		{Bot: base.Bot, ChatID: base.ChatID, Repo: base.Repo, WindowStart: digestWindowIdentity(2026, 6, 8, 16, 0)},
	}
	for i, variant := range variants {
		first, err := db.ClaimDigest(ctx, variant)
		if err != nil || !first {
			t.Fatalf("variant %d must claim independently: first=%v err=%v", i, first, err)
		}
	}
}

// TestDigestClaimReopenPersistence pins restart suppression: the claim
// survives close/reopen, so a crashed or restarted process can never
// re-dispatch a claimed window.
func TestDigestClaimReopenPersistence(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	key := DigestKey{Bot: "main-bot", ChatID: "oc_chat", Repo: "octo/demo",
		WindowStart: digestWindowIdentity(2026, 6, 8, 10, 0)}
	if first, err := db.ClaimDigest(ctx, key); err != nil || !first {
		t.Fatalf("claim: %v %v", first, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	exists, err := reopened.DigestClaimExists(ctx, key)
	if err != nil || !exists {
		t.Fatalf("claim lost across reopen: exists=%v err=%v", exists, err)
	}
	if again, err := reopened.ClaimDigest(ctx, key); err != nil || again {
		t.Fatalf("reclaimed across reopen: again=%v err=%v", again, err)
	}
}

// TestDigestSchemaV2Migration pins the additive version-1 → version-2
// migration: an existing database gains digest_claims during a snapshotted
// migration and keeps every historical row.
func TestDigestSchemaV2Migration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := db.now().UnixMilli()
	if _, err := db.db.Exec(`INSERT INTO intakes(id,bot,chat_id,repo,root_message_id,requester_open_id,state,issue_key,created_at,updated_at)
		VALUES ('intake-m','feishu','oc_chat','org/repo','om_root','ou_requester','collecting','',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Roll the physical file back to a simulated version-1 database: drop
	// the version-2 table and stamp the old version.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("DROP TABLE digest_claims"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion-1)); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("migrate v1 database: %v", err)
	}
	defer reopened.Close()
	var version int
	if err := reopened.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("user_version=%d err=%v want %d", version, err, schemaVersion)
	}
	var tables int
	if err := reopened.db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='digest_claims'").Scan(&tables); err != nil || tables != 1 {
		t.Fatalf("digest_claims missing after migration: tables=%d err=%v", tables, err)
	}
	intake, err := reopened.IntakeByID(ctx, "intake-m")
	if err != nil || intake.Repo != "org/repo" {
		t.Fatalf("historical row lost: %+v err=%v", intake, err)
	}
	// And the migrated table is fully usable.
	key := DigestKey{Bot: "main-bot", ChatID: "oc_chat", Repo: "octo/demo",
		WindowStart: digestWindowIdentity(2026, 6, 8, 0, 1)}
	if first, err := reopened.ClaimDigest(ctx, key); err != nil || !first {
		t.Fatalf("claim on migrated database: first=%v err=%v", first, err)
	}
	if exists, err := reopened.DigestClaimExists(ctx, key); err != nil || !exists {
		t.Fatalf("exists on migrated database: %v %v", exists, err)
	}
}
