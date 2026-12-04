// Package sqlitebackup creates crash-consistent pre-migration snapshots of
// SQLite databases and prunes their published history. Both apps/daemon and
// apps/feishu-bridge share it via a local replace directive so their
// store.Open startup paths snapshot with identical semantics before an
// ascending schema migration (docs/design/hot-upgrade.md §3.7, §9.1).
package sqlitebackup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// KeepRecent is the number of complete published snapshots retained per
// database; older owned snapshots are deleted after a successful publish.
const KeepRecent = 5

// snapshotStampLayout is UTC and fixed-width, so stamp strings are unique
// per second and lexicographically sortable.
const snapshotStampLayout = "20060102T150405"

// stampPattern matches exactly the timestamp of an owned, complete snapshot
// name ("<database>.bak.<stamp>"). Anything else in the directory is ignored
// by pruning.
var stampPattern = regexp.MustCompile(`^\d{8}T\d{6}$`)

// Backup snapshots the SQLite database at dbPath through the already-open
// handle db and publishes the snapshot as "<dbPath>.bak.<UTC timestamp>".
//
// VACUUM INTO runs on db's connection outside any transaction, producing a
// consistent image of the database including committed WAL content. The
// snapshot file is created private (0600) in the database's directory,
// fsynced, atomically renamed, and the containing directory is fsynced too;
// only then is the snapshot reported published. Owned snapshots beyond
// KeepRecent are pruned afterwards; a pruning failure is reported but leaves
// the snapshot and database intact. An aborted backup removes its temporary
// file; every failure wraps the underlying cause.
func Backup(ctx context.Context, db *sql.DB, dbPath string) (string, error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("sqlitebackup: resolve database path: %w", err)
	}
	// Unique private same-directory temporary file: the rename stays atomic
	// within one filesystem and the ".bak.tmp" prefix never matches the
	// owned "<base>.bak.<stamp>" pattern, so an incomplete snapshot is
	// ignored by pruning.
	dir := filepath.Dir(abs)
	tmp, err := os.CreateTemp(dir, filepath.Base(abs)+".bak.tmp")
	if err != nil {
		return "", fmt.Errorf("sqlitebackup: create temporary snapshot file in %s: %w", dir, err)
	}
	published := ""
	defer func() {
		if published == "" {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()

	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", tmp.Name()); err != nil {
		return "", fmt.Errorf("sqlitebackup: VACUUM INTO snapshot %s: %w", tmp.Name(), err)
	}
	syncErr, closeErr := tmp.Sync(), tmp.Close()
	if syncErr != nil {
		return "", fmt.Errorf("sqlitebackup: fsync snapshot %s: %w", tmp.Name(), syncErr)
	}
	if closeErr != nil {
		return "", fmt.Errorf("sqlitebackup: close snapshot %s: %w", tmp.Name(), closeErr)
	}
	final, err := nextSnapshotName(abs)
	if err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), final); err != nil {
		return "", fmt.Errorf("sqlitebackup: publish snapshot as %s: %w", final, err)
	}
	if err := syncDir(dir); err != nil {
		return "", err
	}
	published = final
	if err := pruneSnapshots(abs, KeepRecent); err != nil {
		return "", err
	}
	return published, nil
}

// syncDir fsyncs the containing directory so the published name survives a
// crash immediately after the rename.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("sqlitebackup: open directory %s for fsync: %w", dir, err)
	}
	syncErr, closeErr := d.Sync(), d.Close()
	if syncErr != nil {
		return fmt.Errorf("sqlitebackup: fsync directory %s: %w", dir, syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("sqlitebackup: close directory %s: %w", dir, closeErr)
	}
	return nil
}

// UserVersion returns the schema version recorded in the database header
// (PRAGMA user_version). Databases that never recorded one report 0.
func UserVersion(ctx context.Context, db *sql.DB) (int, error) {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("sqlitebackup: read schema version: %w", err)
	}
	return version, nil
}

// IsEmpty reports whether the database holds no application tables or views,
// i.e. the file was just created and has no schema to migrate or back up.
func IsEmpty(ctx context.Context, db *sql.DB) (bool, error) {
	var occupied bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master
		WHERE name NOT LIKE 'sqlite_%' AND type IN ('table','view'))`).Scan(&occupied); err != nil {
		return false, fmt.Errorf("sqlitebackup: inspect schema objects: %w", err)
	}
	return !occupied, nil
}

// nextSnapshotName returns the first unused "<base>.bak.<stamp>" name,
// advancing the UTC timestamp in whole seconds while it collides, so
// published names stay unique and sortable even within one second.
func nextSnapshotName(abs string) (string, error) {
	dir, base := filepath.Dir(abs), filepath.Base(abs)
	stamp := time.Now().UTC()
	for attempt := 0; attempt < 120; attempt++ {
		name := filepath.Join(dir, fmt.Sprintf("%s.bak.%s", base, stamp.Format(snapshotStampLayout)))
		_, err := os.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return name, nil
		}
		if err != nil {
			return "", fmt.Errorf("sqlitebackup: inspect snapshot name %s: %w", name, err)
		}
		stamp = stamp.Add(time.Second)
	}
	return "", fmt.Errorf("sqlitebackup: no free snapshot name next to %s", abs)
}

// pruneSnapshots deletes the oldest owned snapshots of the database, keeping
// the newest keep names. Only regular files named "<base>.bak.<stamp>" count
// as owned: the database file itself, lock and WAL sidecars, temporary
// files, symlinks, directories and unrelated files are never touched.
func pruneSnapshots(abs string, keep int) error {
	dir, base := filepath.Dir(abs), filepath.Base(abs)
	prefix := base + ".bak."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("sqlitebackup: list snapshots in %s: %w", dir, err)
	}
	var owned []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !stampPattern.MatchString(strings.TrimPrefix(name, prefix)) {
			continue
		}
		if !entry.Type().IsRegular() {
			continue // symlink, directory or other non-regular name is not owned
		}
		owned = append(owned, name)
	}
	sort.Strings(owned)
	if len(owned) <= keep {
		return nil
	}
	for _, name := range owned[:len(owned)-keep] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("sqlitebackup: expire snapshot %s: %w", name, err)
		}
	}
	return nil
}
