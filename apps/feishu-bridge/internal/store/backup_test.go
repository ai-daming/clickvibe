package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// snapshotName matches one owned, complete pre-migration snapshot:
// "<database>.bak.<sortable UTC timestamp>".
var snapshotName = regexp.MustCompile(`\.bak\.\d{8}T\d{6}$`)

func bridgeSnapshotPaths(t *testing.T, path string) []string {
	t.Helper()
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	base := filepath.Base(path)
	var found []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, base+".bak.") && snapshotName.MatchString(name) {
			found = append(found, filepath.Join(dir, name))
			continue
		}
		if strings.Contains(name, ".tmp") {
			t.Fatalf("incomplete temporary snapshot left behind: %s", name)
		}
	}
	return found
}

// seedHistoricalBridge creates a pre-versioning database: the historical
// shape (the six later-added columns dropped), the two known obsolete
// indexes still present, legacy rows, and user_version left at 0 exactly as
// every bridge binary before version stamping wrote it.
func seedHistoricalBridge(t *testing.T, path string) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer raw.Close()
	if _, err := raw.Exec(baseSchema); err != nil {
		t.Fatalf("create base schema: %v", err)
	}
	for _, drop := range []string{
		"ALTER TABLE intakes DROP COLUMN duplicate_issue_key",
		"ALTER TABLE intakes DROP COLUMN promotion_phase",
		"ALTER TABLE intakes DROP COLUMN manual_attachment_names",
		"ALTER TABLE attachments DROP COLUMN upload_state",
		"ALTER TABLE attachments DROP COLUMN asset_url",
		"ALTER TABLE attachments DROP COLUMN display_name",
	} {
		if _, err := raw.Exec(drop); err != nil {
			t.Fatalf("reconstruct historical schema (%s): %v", drop, err)
		}
	}
	// The known obsolete indexes, as historical binaries left them behind.
	if _, err := raw.Exec(`
		CREATE INDEX outbox_parked ON outbox (status);
		CREATE UNIQUE INDEX intake_dup_issue ON intakes (issue_key);
	`); err != nil {
		t.Fatalf("recreate obsolete indexes: %v", err)
	}
	now := time.Now().UTC().UnixMilli()
	seed := []string{
		`INSERT INTO inbound_events(bot,event_id,message_id,payload,status,created_at)
			VALUES ('feishu','eid-1','mid-1',x'7b7d','complete',` + int64String(now) + `)`,
		`INSERT INTO intakes(id,bot,chat_id,repo,root_message_id,requester_open_id,state,issue_key,created_at,updated_at)
			VALUES ('intake-legacy','feishu','oc_chat','org/repo','om_root','ou_requester','collecting','',` +
			int64String(now) + `,` + int64String(now) + `)`,
		`INSERT INTO intake_messages(intake_id,message_id,sender_open_id,role,text,created_at)
			VALUES ('intake-legacy','mid-1','ou_requester','user','build the thing',` + int64String(now) + `)`,
		`INSERT INTO attachments(intake_id,message_id,file_type,file_name,local_path,created_at)
			VALUES ('intake-legacy','mid-1','file','spec.md','/tmp/spec.md',` + int64String(now) + `)`,
		`INSERT INTO outbox(key,payload,created_at)
			VALUES ('legacy-key',x'7b7d',` + int64String(now) + `)`,
	}
	for _, stmt := range seed {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("seed legacy row: %v\n%s", err, stmt)
		}
	}
	var version int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 0 {
		t.Fatalf("seeded historical version = %d (%v), want 0", version, err)
	}
}

func int64String(value int64) string {
	return strconv.FormatInt(value, 10)
}

func TestBridgeOpenHistoricalBacksUpBeforeStampingVersion(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	seedHistoricalBridge(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open historical: %v", err)
	}
	defer db.Close()

	// The pre-migration snapshot exists exactly once, private and clean.
	snapshots := bridgeSnapshotPaths(t, path)
	if len(snapshots) != 1 {
		t.Fatalf("snapshots = %v, want exactly one", snapshots)
	}
	info, err := os.Stat(snapshots[0])
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Fatalf("published snapshot mode = %v, want private 0600", mode)
	}
	snap, err := sql.Open("sqlite", snapshots[0])
	if err != nil {
		t.Fatalf("open snapshot: %v", err)
	}
	defer snap.Close()
	var integrity string
	if err := snap.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("snapshot integrity = %q (%v), want ok", integrity, err)
	}
	var version int
	if err := snap.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 0 {
		t.Fatalf("snapshot user_version = %d (%v), want original 0", version, err)
	}
	var columns int
	if err := snap.QueryRow("SELECT COUNT(*) FROM pragma_table_info('attachments') WHERE name='upload_state'").
		Scan(&columns); err != nil || columns != 0 {
		t.Fatalf("snapshot holds post-migration schema: upload_state columns=%d (%v)", columns, err)
	}
	var repo string
	if err := snap.QueryRow(`SELECT repo FROM intakes WHERE id='intake-legacy'`).Scan(&repo); err != nil || repo != "org/repo" {
		t.Fatalf("snapshot legacy data: %q (%v)", repo, err)
	}

	// The live database carries the authoritative version and the migrated
	// schema with all historical records intact.
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("live user_version = %d (%v), want %d", version, err, schemaVersion)
	}
	for _, index := range []string{"outbox_parked", "intake_dup_issue"} {
		var count int
		if err := db.db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?", index).
			Scan(&count); err != nil || count != 0 {
			t.Fatalf("obsolete index %s survived migration: count=%d (%v)", index, count, err)
		}
	}
	intake, err := db.IntakeByID(ctx, "intake-legacy")
	if err != nil {
		t.Fatalf("migrated intake read: %v", err)
	}
	if intake.Repo != "org/repo" || intake.State != IntakeCollecting {
		t.Fatalf("migrated intake wrong: %+v", intake)
	}
	if intake.PromotionPhase != "" || intake.ManualAttachmentNames != nil {
		t.Fatalf("migrated intake invented journal evidence: %+v", intake)
	}
	var uploadState string
	if err := db.db.QueryRow(`SELECT upload_state FROM attachments WHERE intake_id='intake-legacy'`).
		Scan(&uploadState); err != nil || uploadState != "pending" {
		t.Fatalf("migrated attachment upload_state = %q (%v), want pending", uploadState, err)
	}
}

func TestBridgeOpenSkipsBackupForFreshAndCurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open fresh: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if snapshots := bridgeSnapshotPaths(t, path); len(snapshots) != 0 {
		t.Fatalf("fresh database produced backups: %v", snapshots)
	}
	for reopen := 1; reopen <= 2; reopen++ {
		db, err := Open(path)
		if err != nil {
			t.Fatalf("reopen %d: %v", reopen, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if snapshots := bridgeSnapshotPaths(t, path); len(snapshots) != 0 {
		t.Fatalf("current database produced backups: %v", snapshots)
	}
}

func TestBridgeOpenRejectsNewerVersionWithoutBackupOrWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().UnixMilli()
	if _, err := db.db.Exec(`INSERT INTO intakes(id,bot,chat_id,repo,root_message_id,requester_open_id,state,issue_key,created_at,updated_at)
		VALUES ('intake-x','feishu','oc_chat','org/repo','om_root','ou_requester','collecting','',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// A version beyond this binary's schemaVersion simulates a newer bridge;
	// never hardcode the current constant, which advances with migrations.
	newer := schemaVersion + 1
	if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version = %d", newer)); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(path); err == nil {
		t.Fatal("accepted a database from a newer bridge")
	} else if !strings.Contains(err.Error(), "newer than this bridge supports") {
		t.Fatalf("rejection error not actionable: %v", err)
	}
	if snapshots := bridgeSnapshotPaths(t, path); len(snapshots) != 0 {
		t.Fatalf("rejected database was backed up: %v", snapshots)
	}
	var version int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != newer {
		t.Fatalf("user_version = %d (%v), want untouched %d", version, err, newer)
	}
	var count int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM intakes WHERE id='intake-x'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("rejected database rows disturbed: rows=%d (%v)", count, err)
	}
}

func TestBridgeOpenBackupFailureOnReadOnlyDirectoryLeavesDatabaseUntouched(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions are not enforced for root")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "bridge.sqlite")
	seedHistoricalBridge(t, path)
	// The instance flock is taken before the snapshot runs, so the lock
	// file must already exist for the failure to land in the backup phase.
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })

	_, openErr := Open(path)
	if chmodErr := os.Chmod(dir, 0700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if openErr == nil {
		t.Fatal("backup succeeded in a read-only directory")
	}
	if !errors.Is(openErr, fs.ErrPermission) {
		t.Fatalf("error = %v, want wrapped permission cause", openErr)
	}
	if !strings.Contains(openErr.Error(), "create temporary snapshot file") {
		t.Fatalf("error does not name the failed phase: %v", openErr)
	}

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var version int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 0 {
		t.Fatalf("version = %d (%v), want untouched 0", version, err)
	}
	var rows int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM intakes WHERE id='intake-legacy'`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("legacy rows disturbed: rows=%d (%v)", rows, err)
	}
	if snapshots := bridgeSnapshotPaths(t, path); len(snapshots) != 0 {
		t.Fatalf("snapshots published from read-only directory: %v", snapshots)
	}
}

func TestBridgeReadOnlyReadsVersionedDatabaseWithoutMigrating(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	seedHistoricalBridge(t, path)
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open historical: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Older bridge binaries read the version-stamped database unchanged:
	// the read-only path takes no lock, writes nothing and skips migration.
	reader, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	defer reader.Close()
	intake, err := reader.IntakeByID(ctx, "intake-legacy")
	if err != nil || intake.Repo != "org/repo" {
		t.Fatalf("read-only read of migrated database: %+v (%v)", intake, err)
	}
	var version int
	if err := reader.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("read-only read disturbed version: %d (%v)", version, err)
	}
}

func seedBridgeV2WithoutIntakeIndexes(t *testing.T, path string) {
	t.Helper()
	raw, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(baseSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 2;
		INSERT INTO outbox(key, payload, created_at) VALUES
		('historical-malformed', CAST('{"password":"private"' AS BLOB), 1),
		('historical-text', CAST('{"reply_to":"om_old","intake_final_anchor":"notice:intake:old:card:m"}' AS BLOB), 2)`); err != nil {
		t.Fatal(err)
	}
}

func requireBridgeV2IntakeIndexes(t *testing.T, db *Store, want int) {
	t.Helper()
	var version, indexes int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 2 {
		t.Fatalf("user_version = %d (%v), want 2", version, err)
	}
	if err := db.db.QueryRow(`SELECT count(*) FROM sqlite_master
		WHERE type='index' AND name IN ('outbox_intake_card_anchor', 'outbox_intake_final_anchor')`).Scan(&indexes); err != nil || indexes != want {
		t.Fatalf("Intake outbox indexes = %d (%v), want %d", indexes, err, want)
	}
	for key, want := range map[string]string{
		"historical-malformed": `{"password":"private"`,
		"historical-text":      `{"reply_to":"om_old","intake_final_anchor":"notice:intake:old:card:m"}`,
	} {
		item, err := db.OutboxItem(t.Context(), key)
		if err != nil || string(item.Payload) != want || item.Status != OutboxPending {
			t.Fatalf("historical row %s changed: %+v (%v)", key, item, err)
		}
	}
}

func TestBridgeV2IntakeIndexesOnWritableOpenOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	seedBridgeV2WithoutIntakeIndexes(t, path)

	reader, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	requireBridgeV2IntakeIndexes(t, reader, 0)
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("readonly open created lock or stat failed: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		writer, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		requireBridgeV2IntakeIndexes(t, writer, 2)
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
	}
	reader, err = OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	requireBridgeV2IntakeIndexes(t, reader, 2)
	if snapshots := bridgeSnapshotPaths(t, path); len(snapshots) != 0 {
		t.Fatalf("v2 index installation created a migration snapshot: %v", snapshots)
	}
}

func TestBridgeV2IntakeIndexFailureRollsBackAndReleasesLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	seedBridgeV2WithoutIntakeIndexes(t, path)
	raw, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// Force the second CREATE INDEX to fail after the first one succeeds.
	if _, err := raw.Exec("CREATE TABLE outbox_intake_final_anchor (name TEXT)"); err != nil {
		t.Fatal(err)
	}
	writer, err := Open(path)
	if err == nil {
		writer.Close()
		t.Fatal("Open unexpectedly installed indexes with an index name collision")
	}
	if want := "install Intake outbox indexes: sqlite failure code=1"; err.Error() != want {
		t.Fatalf("Open error = %q, want %q", err, want)
	}
	requireBridgeV2IntakeIndexes(t, &Store{db: raw}, 0)
	if _, err := raw.Exec("DROP TABLE outbox_intake_final_anchor"); err != nil {
		t.Fatal(err)
	}
	writer, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	requireBridgeV2IntakeIndexes(t, writer, 2)
	if snapshots := bridgeSnapshotPaths(t, path); len(snapshots) != 0 {
		t.Fatalf("v2 index failure or recovery created a migration snapshot: %v", snapshots)
	}
}
