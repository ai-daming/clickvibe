package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (s *Server) rebuildLogIndexData(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.archive.Lock()
	defer s.archive.Unlock()
	s.indexMu.Lock()
	defer s.indexMu.Unlock()

	dir := filepath.Join(s.root, logIndexDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	stage := filepath.Join(dir, fmt.Sprintf("%s.rebuild-%d", logIndexDBName, os.Getpid()))
	_ = os.Remove(stage)
	db, err := openLogIndex(stage, true)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		db.Close()
		if !ok {
			_ = os.Remove(stage)
		}
	}()

	rows := map[string]*logIndexRow{}
	order := []string{}
	archivedIssues := map[string][2]string{}
	add := func(row logIndexRow) error {
		key := logRowKey(row.Project, row.Issue, row.ID)
		if old, exists := rows[key]; exists {
			if old.Fingerprint != "" && old.Fingerprint != row.Fingerprint {
				return fmt.Errorf("event ID conflict: %s", row.ID)
			}
			// Archive wins over online residue, as in the legacy merge.
			if old.Source == "archive" && row.Source != "archive" {
				return nil
			}
		} else {
			order = append(order, key)
		}
		r := row
		rows[key] = &r
		return nil
	}

	// 1) Online events under events/<hash>/.
	eventsRoot := filepath.Join(s.root, "events")
	if ents, err := os.ReadDir(eventsRoot); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
	} else {
		names := make([]string, 0, len(ents))
		for _, ent := range ents {
			if ent.IsDir() {
				names = append(names, ent.Name())
			}
		}
		sort.Strings(names)
		for _, h := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			dir := filepath.Join(eventsRoot, h)
			files, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			fnames := make([]string, 0, len(files))
			for _, f := range files {
				if strings.HasSuffix(f.Name(), ".json") {
					fnames = append(fnames, f.Name())
				}
			}
			sort.Strings(fnames)
			for _, name := range fnames {
				if err := ctx.Err(); err != nil {
					return err
				}
				b, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					return err
				}
				var e p.Event
				if err = json.Unmarshal(b, &e); err != nil {
					return fmt.Errorf("在线事件损坏 %s: %s", p.Diagnostic(name), Safe(err))
				}
				if _, hosted := s.projects[e.Project]; !hosted || e.Project == "" || e.Issue == "" {
					continue
				}
				row := s.logRowFromEvent(e, "online", name, "inline", "", "online", false)
				if err = add(row); err != nil {
					return err
				}
			}
		}
	}

	// 2) Per-issue archives, verified end to end (segments included).
	iaRoot := filepath.Join(s.root, "issuearchive")
	if ents, err := os.ReadDir(iaRoot); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
	} else {
		names := make([]string, 0, len(ents))
		for _, ent := range ents {
			if ent.IsDir() {
				names = append(names, ent.Name())
			}
		}
		sort.Strings(names)
		for _, h := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			apath := filepath.Join(iaRoot, h, issueArchiveFile)
			if _, err := os.Stat(apath); err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return err
			}
			a, have, err := loadArchiveHeader(apath)
			if err != nil {
				return fmt.Errorf("工单归档损坏: %s", Safe(err))
			}
			if !have {
				continue
			}
			if _, hosted := s.projects[a.Project]; !hosted {
				continue
			}
			if h != hash(a.Project, a.Issue) {
				return fmt.Errorf("工单归档损坏: archive scope mismatch")
			}
			a, _, err = loadArchiveLenient(apath)
			if err != nil {
				return fmt.Errorf("工单归档损坏 %s#%s: %s", p.Diagnostic(a.Project), p.Diagnostic(a.Issue), Safe(err))
			}
			archivedIssues[a.Project+"\x00"+a.Issue] = [2]string{a.Project, a.Issue}
			reduced := map[string]bool{}
			for _, id := range a.Reduced {
				reduced[id] = true
			}
			segFor := map[string]archiveSegment{}
			for _, seg := range a.Segments {
				for _, id := range seg.IDs {
					segFor[id] = seg
				}
			}
			for i := range a.Events {
				if err := ctx.Err(); err != nil {
					return err
				}
				e := a.Events[i]
				phase := a.Phase
				isReduced := reduced[e.ID]
				if a.Phase == "compacted" && len(a.Reduced) == 0 {
					isReduced = true
				}
				if isReduced {
					phase = "compacted"
				}
				bodyKind, segFile := "inline", ""
				if seg, ok := segFor[e.ID]; ok {
					bodyKind, segFile = "segment", seg.File
				} else if e.Text == "" && a.Phase == "compacted" {
					bodyKind = "none"
				}
				row := s.logRowFromEvent(e, "archive", "", bodyKind, segFile, phase, isReduced)
				if err = add(row); err != nil {
					return err
				}
			}
		}
	}

	// 3) Unrouted audit records.
	if files, err := os.ReadDir(s.auditLogDir()); err == nil {
		names := make([]string, 0, len(files))
		for _, f := range files {
			if strings.HasSuffix(f.Name(), ".json") {
				names = append(names, f.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			b, err := os.ReadFile(filepath.Join(s.auditLogDir(), name))
			if err != nil {
				return err
			}
			var e p.Event
			if err = json.Unmarshal(b, &e); err != nil {
				return fmt.Errorf("审计日志损坏 %s: %s", p.Diagnostic(name), Safe(err))
			}
			if e.Project != "" {
				if _, hosted := s.projects[e.Project]; !hosted {
					continue
				}
			}
			if e.Project != "" && e.Issue != "" {
				continue
			}
			row := s.logRowFromEvent(e, "auditlog", name, "inline", "", "online", false)
			if err = add(row); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	// Insert in deterministic key order (stable seq).
	sort.Strings(order)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	var seq int64
	for _, key := range order {
		row := rows[key]
		seq++
		row.Seq = seq
		if err = upsertLogIndexRow(tx, row, false); err != nil {
			tx.Rollback()
			return err
		}
	}
	if err = logIndexSetMeta(tx, "seq", fmt.Sprintf("%d", seq)); err != nil {
		tx.Rollback()
		return err
	}
	for _, pair := range archivedIssues {
		if err = s.recordLogArchiveSource(tx, pair[0], pair[1]); err != nil {
			tx.Rollback()
			return err
		}
	}
	var epoch int64 = 1
	if old, err := openLogIndex(s.logIndexPath(), false); err == nil {
		if oldEpoch, e := logIndexMetaInt(old, "epoch"); e == nil {
			epoch = oldEpoch + 1
		}
		old.Close()
	}
	if err = logIndexSetMeta(tx, "epoch", fmt.Sprintf("%d", epoch)); err != nil {
		tx.Rollback()
		return err
	}
	if err = logIndexSetMeta(tx, "indexed_at", s.now().UTC().Format(time.RFC3339Nano)); err != nil {
		tx.Rollback()
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if err = db.Close(); err != nil {
		return err
	}
	// Swap atomically; remove stale sidecar journals from an old file.
	// The cached inline-write handle points at the replaced inode, so it
	// must be dropped with the old file (indexMu is held here).
	s.dropLogIndexLocked()
	_ = os.Remove(s.logIndexPath() + "-wal")
	_ = os.Remove(s.logIndexPath() + "-shm")
	if err = os.Rename(stage, s.logIndexPath()); err != nil {
		return err
	}
	ok = true
	s.clearAllLogIndexDirty()
	return nil
}

// recordLogArchiveSource stores the archive file's size/mtime signature so
// an ordinary index read can detect a changed or corrupt archive without
// decompressing it (a mismatch is an explicit stale/corrupt result).
