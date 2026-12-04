package sqlitebackup

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func openDatabase(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatalf("wal: %v", err)
	}
	if _, err := db.Exec("CREATE TABLE items(id INTEGER PRIMARY KEY, label TEXT)"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO items(label) VALUES ('first')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := db.Exec("PRAGMA user_version = 3"); err != nil {
		t.Fatalf("version: %v", err)
	}
	return db
}

func ownedSnapshots(t *testing.T, dir, base string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() {
			continue // symlinks and directories are never owned
		}
		if strings.HasPrefix(name, base+".bak.") && stampPattern.MatchString(strings.TrimPrefix(name, base+".bak.")) {
			names = append(names, name)
		}
		if strings.Contains(name, ".tmp") {
			t.Fatalf("temporary snapshot file left behind: %s", name)
		}
	}
	return names
}

func TestBackupPublishesConsistentPrivateSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.sqlite")
	db := openDatabase(t, path)

	published, err := Backup(t.Context(), db, path)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if base := filepath.Base(path); !strings.HasPrefix(published, filepath.Join(dir, base+".bak.")) {
		t.Fatalf("published %s is not next to %s", published, path)
	}
	stamp := filepath.Base(published)[len(filepath.Base(path))+len(".bak."):]
	if !stampPattern.MatchString(stamp) {
		t.Fatalf("published stamp %q is not sortable %s format", stamp, snapshotStampLayout)
	}
	info, err := os.Stat(published)
	if err != nil {
		t.Fatalf("stat published: %v", err)
	}
	if mode := info.Mode(); mode.Perm() != 0600 {
		t.Fatalf("published snapshot mode = %v, want 0600", mode.Perm())
	}
	if left := ownedSnapshots(t, dir, filepath.Base(path)); len(left) != 1 {
		t.Fatalf("owned snapshots = %v, want exactly the published one", left)
	}

	snap, err := sql.Open("sqlite", published)
	if err != nil {
		t.Fatalf("open snapshot: %v", err)
	}
	defer snap.Close()
	var integrity string
	if err := snap.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("snapshot integrity = %q (%v), want ok", integrity, err)
	}
	var rows int
	if err := snap.QueryRow("SELECT count(*) FROM items").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("snapshot rows = %d (%v), want 1", rows, err)
	}
	var version int
	if err := snap.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 3 {
		t.Fatalf("snapshot user_version = %d (%v), want 3", version, err)
	}

	// Backup must not modify the live database.
	var liveRows int
	if err := db.QueryRow("SELECT count(*) FROM items").Scan(&liveRows); err != nil || liveRows != 1 {
		t.Fatalf("live rows changed by backup: %d (%v)", liveRows, err)
	}
}

func TestBackupCapturesCommittedWALContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wal.sqlite")
	db := openDatabase(t, path)
	// Committed-but-uncheckpointed WAL content must appear in the snapshot.
	if _, err := db.Exec(`INSERT INTO items(label) VALUES ('in-wal')`); err != nil {
		t.Fatalf("wal insert: %v", err)
	}

	published, err := Backup(t.Context(), db, path)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	snap, err := sql.Open("sqlite", published)
	if err != nil {
		t.Fatalf("open snapshot: %v", err)
	}
	defer snap.Close()
	var rows int
	if err := snap.QueryRow("SELECT count(*) FROM items WHERE label='in-wal'").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("WAL content missing from snapshot: rows=%d (%v)", rows, err)
	}
}

func TestBackupSameSecondPublishesDistinctSortableNames(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.sqlite")
	db := openDatabase(t, path)

	first, err := Backup(t.Context(), db, path)
	if err != nil {
		t.Fatalf("first backup: %v", err)
	}
	second, err := Backup(t.Context(), db, path)
	if err != nil {
		t.Fatalf("second backup: %v", err)
	}
	if first == second {
		t.Fatalf("same-second publishes collided on %s", first)
	}
	if first >= second {
		t.Fatalf("names not sortable: %s >= %s", first, second)
	}
	if left := ownedSnapshots(t, dir, filepath.Base(path)); len(left) != 2 {
		t.Fatalf("owned snapshots = %v, want both", left)
	}
}

func TestBackupRetainsFiveAndIgnoresForeignNames(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.sqlite")
	db := openDatabase(t, path)
	base := filepath.Base(path)

	// Six fabricated older owned snapshots plus files that must never be
	// touched: the database itself, non-matching ".bak" names, temp names
	// and another database's snapshots. A symlink and a directory carrying
	// valid owned stamps are neither counted nor removed.
	older := []string{
		"20200101T000001", "20200101T000002", "20200101T000003",
		"20200101T000004", "20200101T000005", "20200101T000006",
	}
	for _, stamp := range older {
		if err := os.WriteFile(filepath.Join(dir, base+".bak."+stamp), []byte("stale"), 0600); err != nil {
			t.Fatalf("fabricate snapshot: %v", err)
		}
	}
	foreign := map[string]string{
		filepath.Join(dir, base+".bak"):                        "hand-made copy",
		filepath.Join(dir, base+".bak.junk"):                   "not a stamp",
		filepath.Join(dir, base+".bak.20200101T000000-old"):    "annotated stamp",
		filepath.Join(dir, base+".bak.partial-download"):       "temp-looking name",
		filepath.Join(dir, "other.sqlite.bak.20200101T000000"): "another database's snapshot",
		filepath.Join(dir, base+"-wal"):                        "wal sidecar",
	}
	for name, content := range foreign {
		if err := os.WriteFile(name, []byte(content), 0600); err != nil {
			t.Fatalf("fabricate foreign file: %v", err)
		}
	}
	if err := os.Symlink(filepath.Join(dir, base+".bak.20200101T000006"),
		filepath.Join(dir, base+".bak.20200101T000000")); err != nil {
		t.Fatalf("fabricate symlink snapshot: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, base+".bak.20200101T000007"), 0700); err != nil {
		t.Fatalf("fabricate directory snapshot: %v", err)
	}

	if _, err := Backup(t.Context(), db, path); err != nil {
		t.Fatalf("backup: %v", err)
	}

	left := ownedSnapshots(t, dir, base)
	if len(left) != KeepRecent {
		t.Fatalf("owned snapshots = %d (%v), want %d", len(left), left, KeepRecent)
	}
	// The five newest survive: the four newest fabricated plus the fresh one.
	for _, stamp := range []string{"20200101T000003", "20200101T000004", "20200101T000005", "20200101T000006"} {
		if _, err := os.Stat(filepath.Join(dir, base+".bak."+stamp)); err != nil {
			t.Fatalf("newest fabricated snapshot %s pruned: %v", stamp, err)
		}
	}
	for _, stamp := range []string{"20200101T000001", "20200101T000002"} {
		if _, err := os.Stat(filepath.Join(dir, base+".bak."+stamp)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("oldest fabricated snapshot %s survived: %v", stamp, err)
		}
	}
	// The symlink and the directory with valid owned stamps are ignored:
	// neither pruned nor counted toward KeepRecent.
	if info, err := os.Lstat(filepath.Join(dir, base+".bak.20200101T000000")); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("symlink snapshot disturbed: %v (%v)", info, err)
	}
	if info, err := os.Lstat(filepath.Join(dir, base+".bak.20200101T000007")); err != nil || !info.IsDir() {
		t.Fatalf("directory snapshot disturbed: %v (%v)", info, err)
	}
	for name, content := range foreign {
		got, err := os.ReadFile(name)
		if err != nil || string(got) != content {
			t.Fatalf("foreign file %s disturbed: %q (%v)", name, got, err)
		}
	}
}

// TestBackupFailureInsideTransactionIsRootSafe replaces the retired fault
// hook with a genuine failure: with the pool's single connection held by an
// open SQL transaction, VACUUM INTO fails inside SQLite itself, so the
// wrapped real cause is exercised even when tests run as root.
func TestBackupFailureInsideTransactionIsRootSafe(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.sqlite")
	db := openDatabase(t, path)
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("BEGIN"); err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _, _ = db.Exec("ROLLBACK") }()

	_, err := Backup(t.Context(), db, path)
	if err == nil {
		t.Fatal("backup succeeded inside an open SQL transaction")
	}
	if !strings.Contains(err.Error(), "VACUUM INTO snapshot") {
		t.Fatalf("error does not wrap the genuine VACUUM cause: %v", err)
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatalf("read dir: %v", readErr)
	}
	prefix := filepath.Base(path) + ".bak."
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, ".tmp") {
			t.Fatalf("incomplete temporary snapshot left behind: %s", name)
		}
		if entry.Type().IsRegular() && strings.HasPrefix(name, prefix) && stampPattern.MatchString(strings.TrimPrefix(name, prefix)) {
			t.Fatalf("snapshot published despite failure: %s", name)
		}
	}
}

func TestUserVersionAndIsEmpty(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "fresh.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	version, err := UserVersion(ctx, db)
	if err != nil || version != 0 {
		t.Fatalf("fresh user_version = %d (%v), want 0", version, err)
	}
	empty, err := IsEmpty(ctx, db)
	if err != nil || !empty {
		t.Fatalf("fresh IsEmpty = %t (%v), want true", empty, err)
	}
	if _, err := db.Exec("CREATE TABLE t(a)"); err != nil {
		t.Fatal(err)
	}
	empty, err = IsEmpty(ctx, db)
	if err != nil || empty {
		t.Fatalf("populated IsEmpty = %t (%v), want false", empty, err)
	}
	// sqlite internal objects and indexes do not occupy the database.
	if _, err := db.Exec("CREATE INDEX t_a ON t(a)"); err != nil {
		t.Fatal(err)
	}
	empty, err = IsEmpty(ctx, db)
	if err != nil || empty {
		t.Fatalf("index-only IsEmpty = %t (%v), want false for user schema", empty, err)
	}
}

func TestNextSnapshotNameAdvancesOnCollision(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "state.sqlite")
	now := time.Now().UTC()
	// Occupy the natural name and the next two seconds; the third must be free.
	for i := 0; i < 3; i++ {
		occupied := filepath.Join(dir, filepath.Base(base)+".bak."+
			now.Add(time.Duration(i)*time.Second).Format(snapshotStampLayout))
		if err := os.WriteFile(occupied, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	name, err := nextSnapshotName(base)
	if err != nil {
		t.Fatalf("nextSnapshotName: %v", err)
	}
	want := filepath.Base(base) + ".bak." + now.Add(3*time.Second).Format(snapshotStampLayout)
	if filepath.Base(name) != want {
		t.Fatalf("collision name = %s, want %s", filepath.Base(name), want)
	}
}
