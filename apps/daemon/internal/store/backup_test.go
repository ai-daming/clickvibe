package store

import (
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

// snapshotName matches one owned, complete pre-migration snapshot of the
// database file: "<database>.bak.<sortable UTC timestamp>".
var snapshotName = regexp.MustCompile(`\.bak\.\d{8}T\d{6}$`)

func snapshotPaths(t *testing.T, path string) []string {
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

func assertUntouchedLegacyV4(t *testing.T, path string, driftColumns int) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer raw.Close()
	var version int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("version: %v", err)
	}
	if version != 4 {
		t.Fatalf("user_version = %d, want untouched 4", version)
	}
	var added int
	if err := raw.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name='base_drift_rounds'").
		Scan(&added); err != nil {
		t.Fatalf("column check: %v", err)
	}
	if added != driftColumns {
		t.Fatalf("base_drift_rounds columns = %d, want untouched %d", added, driftColumns)
	}
	var title, state, prBody string
	if err := raw.QueryRow(`SELECT title,state,pr_body FROM tasks WHERE id='t-old'`).
		Scan(&title, &state, &prBody); err != nil {
		t.Fatalf("legacy row: %v", err)
	}
	if title != "drift survivor" || state != "reviewing" || prBody != "old body" {
		t.Fatalf("legacy data changed: %q %q %q", title, state, prBody)
	}
}

func assertSnapshotOfLegacyV4(t *testing.T, path string) string {
	t.Helper()
	snapshots := snapshotPaths(t, path)
	if len(snapshots) != 1 {
		t.Fatalf("snapshots = %v, want exactly one", snapshots)
	}
	info, err := os.Stat(snapshots[0])
	if err != nil {
		t.Fatalf("stat snapshot: %v", err)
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
	if err := snap.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 4 {
		t.Fatalf("snapshot user_version = %d (%v), want original 4", version, err)
	}
	var columns int
	if err := snap.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name='base_drift_rounds'").
		Scan(&columns); err != nil || columns != 0 {
		t.Fatalf("snapshot holds post-migration schema: base_drift_rounds columns=%d (%v)", columns, err)
	}
	var title string
	if err := snap.QueryRow(`SELECT title FROM tasks WHERE id='t-old'`).Scan(&title); err != nil || title != "drift survivor" {
		t.Fatalf("snapshot legacy data: %q (%v)", title, err)
	}
	return snapshots[0]
}

func TestOpenLegacyV4BacksUpBeforeMigrating(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	seedV4(t, path)
	if snapshots := snapshotPaths(t, path); len(snapshots) != 0 {
		t.Fatalf("seeded database already has snapshots: %v", snapshots)
	}

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("open legacy v4: %v", err)
	}
	defer db.Close()

	assertSnapshotOfLegacyV4(t, path)

	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("version: %v", err)
	}
	if version != schemaVersion {
		t.Fatalf("user_version = %d, want %d", version, schemaVersion)
	}
	task, err := db.Task(ctx, "t-old")
	if err != nil {
		t.Fatalf("migrated legacy task: %v", err)
	}
	if task.Title != "drift survivor" || task.PRBody != "old body" || task.BaseDriftRounds != 0 {
		t.Fatalf("legacy data lost in migration: %+v", task)
	}
}

func TestOpenSkipsBackupForFreshAndCurrentDatabases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	db, err := Open(path, 10)
	if err != nil {
		t.Fatalf("open fresh: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if snapshots := snapshotPaths(t, path); len(snapshots) != 0 {
		t.Fatalf("fresh database produced backups: %v", snapshots)
	}

	for reopen := 1; reopen <= 2; reopen++ {
		db, err := Open(path, 10)
		if err != nil {
			t.Fatalf("reopen %d: %v", reopen, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if snapshots := snapshotPaths(t, path); len(snapshots) != 0 {
		t.Fatalf("current database produced backups: %v", snapshots)
	}
}

func TestOpenRejectsNewerSchemaWithoutBackupOrWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	db, err := Open(path, 10)
	if err != nil {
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
	futureVersion := schemaVersion + 1
	if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version = %d", futureVersion)); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
		VALUES ('future','k','r',1,'future','queued',1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, 10); err == nil {
		t.Fatal("accepted a database from a newer daemon")
	} else if !strings.Contains(err.Error(), "newer than this daemon supports") {
		t.Fatalf("rejection error not actionable: %v", err)
	}
	if snapshots := snapshotPaths(t, path); len(snapshots) != 0 {
		t.Fatalf("rejected database was backed up: %v", snapshots)
	}
	var version int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != futureVersion {
		t.Fatalf("user_version = %d (%v), want untouched %d", version, err, futureVersion)
	}
	var rows int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM tasks WHERE id='future' AND title='future'`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rejected database rows disturbed: rows=%d (%v)", rows, err)
	}
}

func TestOpenMigrationFailureAfterSnapshotKeepsLegacyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	seedV4(t, path)
	// A v4 database that already carries the v5 column makes migrationV5's
	// ALTER fail deterministically — but only after the snapshot succeeded.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("ALTER TABLE tasks ADD COLUMN base_drift_rounds INTEGER NOT NULL DEFAULT 0"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = Open(path, 10)
	if err == nil {
		t.Fatal("open succeeded despite broken migration")
	}
	if !strings.Contains(err.Error(), "duplicate column name: base_drift_rounds") {
		t.Fatalf("error does not surface the migration cause: %v", err)
	}
	assertUntouchedLegacyV4(t, path, 1)
	// The snapshot was taken before migration started; the failed attempt
	// is retryable and every attempt keeps its own pre-migration snapshot.
	if snapshots := snapshotPaths(t, path); len(snapshots) != 1 {
		t.Fatalf("snapshots = %d, want one from the failed attempt", len(snapshots))
	}
	if _, err := Open(path, 10); err == nil {
		t.Fatal("second attempt unexpectedly migrated")
	}
	if snapshots := snapshotPaths(t, path); len(snapshots) != 2 {
		t.Fatalf("snapshots = %d, want one per failed ascending attempt", len(snapshots))
	}
	assertUntouchedLegacyV4(t, path, 1)
}

func TestOpenBackupFailureOnReadOnlyDirectoryLeavesDatabaseUntouched(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions are not enforced for root")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.sqlite")
	seedV4(t, path)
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

	_, err = Open(path, 10)
	if chmodErr := os.Chmod(dir, 0700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if err == nil {
		t.Fatal("backup succeeded in a read-only directory")
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("error = %v, want wrapped permission cause", err)
	}
	if !strings.Contains(err.Error(), "create temporary snapshot file") {
		t.Fatalf("error does not name the failed phase: %v", err)
	}
	assertUntouchedLegacyV4(t, path, 0)
	if snapshots := snapshotPaths(t, path); len(snapshots) != 0 {
		t.Fatalf("snapshots published from read-only directory: %v", snapshots)
	}
}

func TestOpenMigrationRetentionKeepsFiveOwnedAndIgnoresForeignNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	seedV4(t, path)

	// Six fabricated older owned snapshots plus names that must survive:
	// a hand-made copy, a non-stamp name and another database's snapshot.
	for i := 1; i <= 6; i++ {
		stamp := "20200101T00000" + strconv.Itoa(i)
		if err := os.WriteFile(filepath.Join(dir, base+".bak."+stamp), []byte("stale"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	foreign := map[string]string{
		filepath.Join(dir, base+".bak"):                        "hand-made copy",
		filepath.Join(dir, base+".bak.notatime"):               "non-stamp name",
		filepath.Join(dir, "other.sqlite.bak.20200101T000000"): "another database",
	}
	for name, content := range foreign {
		if err := os.WriteFile(name, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	db, err := Open(path, 10)
	if err != nil {
		t.Fatalf("open with retention: %v", err)
	}
	defer db.Close()

	snapshots := snapshotPaths(t, path)
	if len(snapshots) != 5 {
		t.Fatalf("owned snapshots = %d (%v), want %d", len(snapshots), snapshots, 5)
	}
	// The freshly published snapshot is the newest and survives; the two
	// oldest fabricated ones were expired oldest-first.
	if _, err := os.Stat(filepath.Join(dir, base+".bak.20200101T000001")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("oldest fabricated snapshot survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, base+".bak.20200101T000005")); err != nil {
		t.Fatalf("recent fabricated snapshot pruned: %v", err)
	}
	for name, content := range foreign {
		got, err := os.ReadFile(name)
		if err != nil || string(got) != content {
			t.Fatalf("foreign file %s disturbed: %q (%v)", name, got, err)
		}
	}
	for _, snapshot := range snapshots {
		info, err := os.Stat(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0600 {
			t.Fatalf("published snapshot %s mode = %v, want private 0600", snapshot, mode)
		}
	}
}

func TestOpenSnapshotCapturesUncheckpointedWALContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	seedV4(t, path)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	// Committed into the WAL only: the store does not exist yet, so the
	// snapshot must carry this row via the live WAL, not the main file.
	now := ns(time.Now())
	if _, err := raw.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
		VALUES ('t-wal','wal/repo#1','wal/repo',1,'wal survivor','queued',` +
		strconv.FormatInt(now, 10) + `,` + strconv.FormatInt(now, 10) + `)`); err != nil {
		t.Fatal(err)
	}

	db, err := Open(path, 10)
	if err != nil {
		t.Fatalf("open over WAL: %v", err)
	}
	defer db.Close()
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	snapshots := snapshotPaths(t, path)
	if len(snapshots) != 1 {
		t.Fatalf("snapshots = %v, want one", snapshots)
	}
	snap, err := sql.Open("sqlite", snapshots[0])
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	var rows int
	if err := snap.QueryRow(`SELECT COUNT(*) FROM tasks WHERE id='t-wal' AND title='wal survivor'`).
		Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("uncheckpointed WAL content missing from snapshot: rows=%d (%v)", rows, err)
	}
	var integrity string
	if err := snap.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("WAL snapshot integrity = %q (%v)", integrity, err)
	}
}
