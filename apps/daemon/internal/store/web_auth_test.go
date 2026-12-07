package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWebAuthMigratesVersion10AndPreservesRows(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	legacy, err := open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	err = legacy.Change(ctx, func(tx *Tx) error {
		// Apply the original migration chain up to v10, before any auth tables
		// exist, rather than relabeling a database built by the current schema.
		exec := func(schema string) error {
			_, err := tx.Exec(schema)
			return err
		}
		for _, migration := range []func() error{
			func() error { return exec(baseSchema) },
			func() error { return exec(migrationV2) },
			func() error { return migrateV3(tx) },
			func() error { return exec(migrationV4) },
			func() error { return exec(migrationV5) },
			func() error { return exec(migrationV6) },
			func() error { return exec(migrationV7) },
			func() error { return exec(migrationV8) },
			func() error { return migrateV9(tx) },
			func() error { return migrateV10(tx) },
		} {
			if err := migration(); err != nil {
				return err
			}
		}
		return exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at,ci_repair_rounds)
			VALUES ('old-task','fixture/repo#1','fixture/repo',1,'existing task','queued',6,7,3)`)
	})
	closeErr := legacy.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("create v10 fixture: %v", errors.Join(err, closeErr))
	}

	db, err := Open(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version, repairRounds int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("upgraded schema version = %d, err = %v", version, err)
	}
	if err := db.db.QueryRow("SELECT ci_repair_rounds FROM tasks WHERE id='old-task'").Scan(&repairRounds); err != nil || repairRounds != 3 {
		t.Fatalf("preserved task counter = %d, err = %v", repairRounds, err)
	}
	if initialized, err := db.WebAuthInitialized(ctx); err != nil || initialized {
		t.Fatalf("upgraded auth initialized = %t, err = %v", initialized, err)
	}

	snapshots := snapshotPaths(t, path)
	if len(snapshots) != 1 {
		t.Fatalf("pre-migration backup count = %d", len(snapshots))
	}
	backup, err := sql.Open("sqlite", snapshots[0])
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var hasAuth bool
	if err := backup.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 10 {
		t.Fatalf("backup version = %d, err = %v", version, err)
	}
	if err := backup.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name LIKE 'web_%')").Scan(&hasAuth); err != nil || hasAuth {
		t.Fatalf("backup auth schema exists = %t, err = %v", hasAuth, err)
	}
	if err := backup.QueryRow("SELECT ci_repair_rounds FROM tasks WHERE id='old-task'").Scan(&repairRounds); err != nil || repairRounds != 3 {
		t.Fatalf("backup task counter = %d, err = %v", repairRounds, err)
	}
}

func openWebAuthTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func authTestDigest(seed byte) [32]byte {
	return [32]byte{seed}
}

func requireWebAuthError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("auth operation returned an unexpected error category (success=%t, wanted success=%t)", err == nil, want == nil)
	}
}

func TestWebAuthConcurrentSetupAndAtomicInsert(t *testing.T) {
	ctx := t.Context()
	db := openWebAuthTestStore(t)
	now := time.Now()
	if initialized, err := db.WebAuthInitialized(ctx); err != nil || initialized {
		t.Fatal("fresh database was not uninitialized")
	}
	if _, err := db.db.Exec(`CREATE TRIGGER reject_initial_session BEFORE INSERT ON web_sessions
		BEGIN SELECT RAISE(ABORT, 'forced insert failure'); END`); err != nil {
		t.Fatal("cannot install setup fault")
	}
	if _, err := db.SetupWebAuth(ctx, "admin", "test-hash-v1", authTestDigest(1), now); err == nil {
		t.Fatal("setup succeeded after session insertion failed")
	}
	if initialized, err := db.WebAuthInitialized(ctx); err != nil || initialized {
		t.Fatal("failed setup retained the user")
	}
	if _, err := db.db.Exec("DROP TRIGGER reject_initial_session"); err != nil {
		t.Fatal("cannot remove setup fault")
	}

	const attempts = 12
	start := make(chan struct{})
	results := make(chan error, attempts)
	var workers sync.WaitGroup
	for i := 0; i < attempts; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			_, err := db.SetupWebAuth(ctx, fmt.Sprintf("admin-%d", i), "test-hash-v1", authTestDigest(byte(i+1)), now)
			results <- err
		}()
	}
	close(start)
	workers.Wait()
	close(results)

	winners := 0
	for err := range results {
		if err == nil {
			winners++
		} else {
			requireWebAuthError(t, err, ErrAlreadyInitialized)
		}
	}
	if winners != 1 {
		t.Fatalf("setup winners = %d, want 1", winners)
	}
	var sessionCount int
	if err := db.db.QueryRow("SELECT count(*) FROM web_sessions").Scan(&sessionCount); err != nil || sessionCount != 1 {
		t.Fatal("concurrent setup did not persist exactly one session")
	}
}

func TestWebAuthSessionReopenRenewalExpiryAndCascade(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	db, err := Open(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	digest := authTestDigest(1)
	_, err = db.SetupWebAuth(ctx, "admin", "test-hash-v1", digest, now)
	requireWebAuthError(t, err, nil)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if len(snapshotPaths(t, path)) != 0 {
		t.Fatal("fresh and current schema should not be backed up")
	}
	session, err := db.LookupWebSession(ctx, digest, now.Add(time.Hour))
	requireWebAuthError(t, err, nil)
	if session.User.Username != "admin" || session.User.Role != "admin" ||
		!session.CreatedAt.Equal(now) || !session.LastSeenAt.Equal(now) ||
		!session.ExpiresAt.Equal(now.Add(30*24*time.Hour)) {
		t.Fatal("reopened session or user metadata differed")
	}

	// The 24h boundary must not touch the row. The trigger detects even a
	// write that leaves the values unchanged.
	if _, err := db.db.Exec(`CREATE TRIGGER reject_recent_write BEFORE UPDATE ON web_sessions
		BEGIN SELECT RAISE(ABORT, 'unexpected session update'); END`); err != nil {
		t.Fatal("cannot install renewal guard")
	}
	_, err = db.RenewWebSession(ctx, digest, now.Add(24*time.Hour))
	requireWebAuthError(t, err, nil)
	if _, err := db.db.Exec("DROP TRIGGER reject_recent_write"); err != nil {
		t.Fatal("cannot remove renewal guard")
	}

	renewAt := now.Add(24*time.Hour + time.Nanosecond)
	expiry := renewAt.Add(30 * 24 * time.Hour)
	var renewals sync.WaitGroup
	for range 8 {
		renewals.Add(1)
		go func() {
			defer renewals.Done()
			renewed, err := db.RenewWebSession(ctx, digest, renewAt)
			if err != nil || !renewed.LastSeenAt.Equal(renewAt) || !renewed.ExpiresAt.Equal(expiry) {
				t.Error("concurrent renewal did not return the effective session")
			}
		}()
	}
	renewals.Wait()
	_, err = db.LookupWebSession(ctx, digest, expiry.Add(-time.Nanosecond))
	requireWebAuthError(t, err, nil)
	_, err = db.LookupWebSession(ctx, digest, expiry)
	requireWebAuthError(t, err, ErrNotFound)
	_, err = db.RenewWebSession(ctx, digest, expiry)
	requireWebAuthError(t, err, ErrNotFound)

	active := authTestDigest(2)
	_, err = db.CreateWebSession(ctx, session.User.ID, "test-hash-v1", active, expiry)
	requireWebAuthError(t, err, nil)
	removed, err := db.DeleteExpiredWebSessions(ctx, expiry)
	if err != nil || removed != 1 {
		t.Fatal("expiry cleanup did not remove exactly the expired session")
	}
	_, err = db.LookupWebSession(ctx, active, expiry)
	requireWebAuthError(t, err, nil)
	if _, err := db.db.Exec("DELETE FROM web_users WHERE id=?", session.User.ID); err != nil {
		t.Fatal("cannot delete test user")
	}
	var remaining int
	if err := db.db.QueryRow("SELECT count(*) FROM web_sessions").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("deleting a user did not cascade to the active session")
	}
}

func TestWebAuthPasswordChangesAndRevocation(t *testing.T) {
	ctx := t.Context()
	db := openWebAuthTestStore(t)
	now := time.Now()
	first, other, later := authTestDigest(1), authTestDigest(2), authTestDigest(3)
	session, err := db.SetupWebAuth(ctx, "admin", "test-hash-v1", first, now)
	requireWebAuthError(t, err, nil)
	userID := session.User.ID
	_, err = db.CreateWebSession(ctx, userID, "test-hash-v1", other, now)
	requireWebAuthError(t, err, nil)

	// Exercise rollback and error redaction with a trigger that could include
	// sensitive text in a database diagnostic.
	if _, err := db.db.Exec(`CREATE TRIGGER reject_revocation BEFORE DELETE ON web_sessions
		BEGIN SELECT RAISE(ABORT, 'sensitive driver detail'); END`); err != nil {
		t.Fatal("cannot install revocation fault")
	}
	changedAt := now.Add(time.Minute)
	for _, op := range []func() error{
		func() error { return db.ChangeWebPassword(ctx, first, "test-hash-v1", "test-hash-v2", changedAt) },
		func() error { return db.ResetWebPassword(ctx, "admin", "test-hash-v2", changedAt) },
	} {
		err := op()
		if err == nil || strings.Contains(err.Error(), "sensitive driver detail") {
			t.Fatal("revocation error was missing or disclosed database diagnostic")
		}
		credentials, err := db.LookupWebCredentials(ctx, "admin")
		if err != nil || credentials.PasswordHash != "test-hash-v1" {
			t.Fatal("failed revocation changed the persisted credentials")
		}
		_, err = db.LookupWebSession(ctx, other, changedAt)
		requireWebAuthError(t, err, nil)
	}
	if _, err := db.db.Exec("DROP TRIGGER reject_revocation"); err != nil {
		t.Fatal("cannot remove revocation fault")
	}

	requireWebAuthError(t, db.ChangeWebPassword(ctx, first, "wrong-hash", "test-hash-v2", changedAt), ErrNotFound)
	requireWebAuthError(t, db.ChangeWebPassword(ctx, first, "test-hash-v1", "test-hash-v2", changedAt), nil)
	_, err = db.LookupWebSession(ctx, first, changedAt)
	requireWebAuthError(t, err, nil)
	_, err = db.LookupWebSession(ctx, other, changedAt)
	requireWebAuthError(t, err, ErrNotFound)
	_, err = db.RenewWebSession(ctx, other, changedAt)
	requireWebAuthError(t, err, ErrNotFound)
	requireWebAuthError(t, db.ChangeWebPassword(ctx, other, "test-hash-v2", "test-hash-v3", changedAt), ErrNotFound)
	requireWebAuthError(t, db.ChangeWebPassword(ctx, first, "test-hash-v2", "test-hash-v3", now.Add(WebSessionTTL)), ErrNotFound)
	_, err = db.CreateWebSession(ctx, userID, "test-hash-v1", later, changedAt)
	requireWebAuthError(t, err, ErrNotFound)

	_, err = db.CreateWebSession(ctx, userID, "test-hash-v2", later, changedAt)
	requireWebAuthError(t, err, nil)
	requireWebAuthError(t, db.ResetWebPassword(ctx, "admin", "test-hash-v3", changedAt), nil)
	for _, digest := range [][32]byte{first, later} {
		_, err = db.LookupWebSession(ctx, digest, changedAt)
		requireWebAuthError(t, err, ErrNotFound)
	}
	_, err = db.CreateWebSession(ctx, userID, "test-hash-v2", later, changedAt)
	requireWebAuthError(t, err, ErrNotFound)

	_, err = db.CreateWebSession(ctx, userID, "test-hash-v3", later, changedAt)
	requireWebAuthError(t, err, nil)
	if _, err := db.db.Exec("UPDATE web_users SET disabled=1 WHERE id=?", userID); err != nil {
		t.Fatal("cannot disable fixture user")
	}
	credentials, err := db.LookupWebCredentials(ctx, "admin")
	if err != nil || !credentials.Disabled {
		t.Fatal("credentials lookup did not return disabled status")
	}
	_, err = db.LookupWebSession(ctx, later, changedAt)
	requireWebAuthError(t, err, ErrNotFound)
	_, err = db.RenewWebSession(ctx, later, changedAt.Add(48*time.Hour))
	requireWebAuthError(t, err, ErrNotFound)
	_, err = db.CreateWebSession(ctx, userID, "test-hash-v3", first, changedAt)
	requireWebAuthError(t, err, ErrNotFound)
	requireWebAuthError(t, db.ChangeWebPassword(ctx, later, "test-hash-v3", "test-hash-v4", changedAt), ErrNotFound)
	requireWebAuthError(t, db.DeleteWebSession(ctx, later), nil)
	requireWebAuthError(t, db.DeleteWebSession(ctx, later), nil)
	var remaining int
	if err := db.db.QueryRow("SELECT count(*) FROM web_sessions").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatal("explicit deletion did not remove the session")
	}
	users, err := db.ListWebUsers(ctx)
	if err != nil || len(users) != 1 || users[0].ID != userID || !users[0].Disabled || !users[0].UpdatedAt.Equal(changedAt) {
		t.Fatal("public user projection did not reflect the current user")
	}
}

func TestWebAuthExpirySweepFailureRollsBack(t *testing.T) {
	ctx := t.Context()
	db := openWebAuthTestStore(t)
	now := time.Now()
	digest := authTestDigest(1)
	session, err := db.SetupWebAuth(ctx, "admin", "test-hash", digest, now)
	requireWebAuthError(t, err, nil)
	_, err = db.CreateWebSession(ctx, session.User.ID, "test-hash", authTestDigest(2), now)
	requireWebAuthError(t, err, nil)
	if _, err := db.db.Exec(`CREATE TRIGGER fail_expiry_delete BEFORE DELETE ON web_sessions
		WHEN old.rowid=(SELECT MAX(rowid) FROM web_sessions)
		BEGIN SELECT RAISE(FAIL, 'sensitive sweep detail'); END`); err != nil {
		t.Fatal("cannot install expiry fault")
	}
	expiry := now.Add(WebSessionTTL)
	removed, err := db.DeleteExpiredWebSessions(ctx, expiry)
	if removed != 0 || err == nil || strings.Contains(err.Error(), "sensitive sweep detail") {
		t.Fatal("expiry sweep did not return a redacted failure")
	}
	var remaining int
	if err := db.db.QueryRow("SELECT count(*) FROM web_sessions").Scan(&remaining); err != nil || remaining != 2 {
		t.Fatal("failed expiry sweep left a partial deletion")
	}
	if _, err := db.db.Exec("DROP TRIGGER fail_expiry_delete"); err != nil {
		t.Fatal("cannot remove expiry fault")
	}
	removed, err = db.DeleteExpiredWebSessions(ctx, expiry)
	if err != nil || removed != 2 {
		t.Fatal("expiry sweep did not recover after removing the fault")
	}
}

func TestWebAuthDatabaseConstraintsAndInputRedaction(t *testing.T) {
	ctx := t.Context()
	db := openWebAuthTestStore(t)
	now := time.Now()
	if _, err := db.db.Exec(`CREATE TRIGGER echo_hash BEFORE INSERT ON web_users
		BEGIN SELECT RAISE(ABORT, new.password_hash); END`); err != nil {
		t.Fatal("cannot install input echo fault")
	}
	const hash = "fixture verifier for diagnostic test"
	if _, err := db.SetupWebAuth(ctx, "admin", hash, authTestDigest(1), now); err == nil || strings.Contains(err.Error(), hash) {
		t.Fatal("setup error did not redact the echoed input")
	}
	if _, err := db.db.Exec("DROP TRIGGER echo_hash"); err != nil {
		t.Fatal("cannot remove input echo fault")
	}
	for _, name := range []string{"Admin", " leading", "name\x00tail"} {
		if _, err := db.SetupWebAuth(ctx, name, hash, authTestDigest(1), now); err == nil {
			t.Fatal("database accepted an unnormalized username")
		}
	}
	session, err := db.SetupWebAuth(ctx, "admin", hash, authTestDigest(1), now)
	requireWebAuthError(t, err, nil)
	for _, invalid := range []any{make([]byte, 31), strings.Repeat("a", 32)} {
		if _, err := db.db.Exec(`INSERT INTO web_sessions(token_hash,user_id,created_at,last_seen_at,expires_at)
			VALUES (?,?,0,0,0)`, invalid, session.User.ID); err == nil {
			t.Fatal("database accepted a digest outside the 32-byte BLOB format")
		}
	}
}
