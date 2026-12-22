package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (s *Server) hasLegacyLogDataExcept(project, issue, source, sourceFile string) bool {
	current := ""
	if source == "online" && project != "" && issue != "" && sourceFile != "" {
		current = filepath.Join(s.logdir(project, issue), sourceFile)
	} else if source == "auditlog" && sourceFile != "" {
		current = filepath.Join(s.auditLogDir(), sourceFile)
	}
	// Any JSON event already on disk other than the record just written is
	// legacy history the new projection has not covered yet.
	if ents, err := os.ReadDir(filepath.Join(s.root, "events")); err == nil {
		for _, d := range ents {
			if !d.IsDir() {
				continue
			}
			dir := filepath.Join(s.root, "events", d.Name())
			files, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, f := range files {
				if !strings.HasSuffix(f.Name(), ".json") {
					continue
				}
				if filepath.Join(dir, f.Name()) == current {
					continue
				}
				return true
			}
		}
	}
	// An existing per-issue archive always predates this new online record.
	if ents, err := os.ReadDir(filepath.Join(s.root, "issuearchive")); err == nil {
		for _, d := range ents {
			if !d.IsDir() {
				continue
			}
			if _, err := os.Stat(filepath.Join(s.root, "issuearchive", d.Name(), issueArchiveFile)); err == nil {
				return true
			}
		}
	}
	if files, err := os.ReadDir(s.auditLogDir()); err == nil {
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			if filepath.Join(s.auditLogDir(), f.Name()) == current {
				continue
			}
			return true
		}
	}
	return false
}

// indexArchiveIssueLocked re-projects one issue's archive + online
// residue into the index after a pack/compact round. fullBodies carries
// events whose full text was available in memory during this round
// (newly packed or summary); older rows keep their existing body
// metadata, and only an event never indexed before is read from its
// segment so no segment is decoded for an ordinary list.
func (s *Server) indexArchiveIssueLocked(project, issue string, a issueArchive, fullBodies map[string]p.Event) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	db, err := openLogIndex(s.logIndexPath(), true)
	if err != nil {
		s.markLogIndexDirty(project, issue, err)
		return
	}
	defer db.Close()
	// Existing rows for body metadata preservation.
	existing := map[string]logIndexRow{}
	rows, err := db.Query(`SELECT id, snippet, body_len, truncated, body_sha, body_kind, segment, meta, fingerprint FROM events WHERE project=? AND issue=?`, project, issue)
	if err == nil {
		for rows.Next() {
			var r logIndexRow
			var tr int
			if rows.Scan(&r.ID, &r.Snippet, &r.BodyLen, &tr, &r.BodySHA, &r.BodyKind, &r.Segment, &r.Meta, &r.Fingerprint) == nil {
				r.Truncated = tr != 0
				existing[r.ID] = r
			}
		}
		rows.Close()
	}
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
	var addRows []logIndexRow
	for i := range a.Events {
		e := a.Events[i]
		phase := a.Phase
		isReduced := reduced[e.ID]
		if a.Phase == "compacted" && len(a.Reduced) == 0 {
			isReduced = true
		}
		if isReduced {
			phase = "compacted"
		}
		var full p.Event
		haveFull := false
		if e2, ok := fullBodies[e.ID]; ok {
			full = e2
			haveFull = true
		} else if _, ok := existing[e.ID]; !ok {
			// Never indexed before: rebuild this event's body metadata from
			// its authoritative source (targeted segment decode if needed).
			if ev, err := s.readArchivedEventLocked(project, issue, a, e); err == nil {
				full = ev
				haveFull = true
			} else {
				// Keep the metadata row; mark the issue incomplete so the
				// missing summary/body metadata is explicit.
				s.markLogIndexDirty(project, issue, err)
				full = e
				haveFull = true
			}
		}
		var row logIndexRow
		bodyKind, segFile := "inline", ""
		if !haveFull {
			// Preserve body metadata from the previous online row and only
			// switch the locator to archive/segment.
			old := existing[e.ID]
			full = e
			full.Text = old.Snippet
			row = s.logRowFromEvent(full, "archive", "", old.BodyKind, old.Segment, phase, isReduced)
			row.Snippet, row.BodyLen, row.Truncated, row.BodySHA = old.Snippet, old.BodyLen, old.Truncated, old.BodySHA
			row.Meta = old.Meta
			row.Fingerprint = old.Fingerprint
		} else {
			if _, ok := segFor[e.ID]; ok {
				bodyKind, segFile = "segment", segFor[e.ID].File
			} else if full.Text == "" && a.Phase == "compacted" {
				bodyKind = "none"
			}
			// full.Project/Issue might be set; preserve archive phase.
			full.ArchivePhase = ""
			row = s.logRowFromEvent(full, "archive", "", bodyKind, segFile, phase, isReduced)
		}
		addRows = append(addRows, row)
	}
	// Online residue is still visible (and deduped if already archived).
	if files, err := os.ReadDir(s.logdir(project, issue)); err == nil {
		for _, ent := range files {
			if !strings.HasSuffix(ent.Name(), ".json") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(s.logdir(project, issue), ent.Name()))
			if err != nil {
				s.markLogIndexDirty(project, issue, err)
				continue
			}
			var e p.Event
			if err = json.Unmarshal(b, &e); err != nil {
				s.markLogIndexDirty(project, issue, err)
				continue
			}
			if e.Project != project || e.Issue != issue {
				continue
			}
			if fp, ok := a.Prints[e.ID]; ok && fp == eventFingerprint(e) {
				continue
			}
			if _, ok := fullBodies[e.ID]; ok {
				continue
			}
			if _, ok := existing[e.ID]; ok && existing[e.ID].Source == "archive" {
				continue
			}
			addRows = append(addRows, s.logRowFromEvent(e, "online", ent.Name(), "inline", "", "online", false))
		}
	}
	tx, err := db.Begin()
	if err != nil {
		s.markLogIndexDirty(project, issue, err)
		return
	}
	defer tx.Rollback()
	for i := range addRows {
		if err = upsertLogIndexRow(tx, &addRows[i], true); err != nil {
			s.markLogIndexDirty(project, issue, err)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		s.markLogIndexDirty(project, issue, err)
		return
	}
	if err = s.recordLogArchiveSourceDB(db, project, issue); err != nil {
		s.markLogIndexDirty(project, issue, err)
		return
	}
	s.clearLogIndexDirty(project, issue)
}

// readArchivedEventLocked reattaches one archived event's body without
// decoding any unrelated segment.
func (s *Server) readArchivedEventLocked(project, issue string, a issueArchive, stored p.Event) (p.Event, error) {
	e := stored
	if e.Text != "" {
		return e, nil
	}
	for _, seg := range a.Segments {
		contains := false
		for _, id := range seg.IDs {
			if id == e.ID {
				contains = true
				break
			}
		}
		if !contains {
			continue
		}
		body, err := s.decodeSegmentTracked(filepath.Join(s.segDir(project, issue), seg.File), seg)
		if err != nil {
			return p.Event{}, err
		}
		text, ok := body.Bodies[e.ID]
		if !ok {
			return p.Event{}, fmt.Errorf("segment %s misses body %s", seg.File, e.ID)
		}
		e.Text = text
		return e, nil
	}
	return e, nil
}

// RebuildLogIndex rebuilds the projection from the authoritative online
// files, per-issue archives/segments and audit records. It stages a new
// database and swaps it in only after the full scan verified; a corrupt
// archive aborts with an explicit scope diagnostic and leaves the
// previous projection untouched (or absent).
func (s *Server) recordLogArchiveSource(tx *sql.Tx, project, issue string) error {
	info, err := os.Stat(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if os.IsNotExist(err) {
		_, err = tx.Exec(`DELETE FROM sources WHERE project=? AND issue=? AND rel='archive'`, project, issue)
		return err
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO sources(project,issue,rel,size,mtime_ns) VALUES (?,?,?,?,?)
ON CONFLICT(project,issue,rel) DO UPDATE SET size=excluded.size, mtime_ns=excluded.mtime_ns`,
		project, issue, "archive", info.Size(), info.ModTime().UnixNano())
	return err
}

func (s *Server) recordLogArchiveSourceDB(db *sql.DB, project, issue string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.recordLogArchiveSource(tx, project, issue); err != nil {
		return err
	}
	return tx.Commit()
}

// checkLogSourcesFresh verifies that every archive signature covered by
// the requested scope still matches the file on disk. A changed or
// missing archive is an explicit stale/corrupt result, never a page that
// pretends the old projection is complete.
func (s *Server) checkLogSourcesFresh(ctx context.Context, db *sql.DB, project, issue string) error {
	where := "rel='archive'"
	var args []any
	if project != "" {
		where += " AND project=?"
		args = append(args, project)
	}
	if issue != "" {
		where += " AND issue=?"
		args = append(args, issue)
	}
	rows, err := db.QueryContext(ctx, `SELECT project,issue,size,mtime_ns FROM sources WHERE `+where, args...)
	if err != nil {
		return err
	}
	type src struct {
		project, issue string
		size, mtime    int64
	}
	var list []src
	for rows.Next() {
		var x src
		if err = rows.Scan(&x.project, &x.issue, &x.size, &x.mtime); err != nil {
			rows.Close()
			return err
		}
		list = append(list, x)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, x := range list {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(s.iaDir(x.project, x.issue), issueArchiveFile)
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			return fmt.Errorf("工单归档损坏 %s#%s: archive missing after indexing", p.Diagnostic(x.project), p.Diagnostic(x.issue))
		}
		if err != nil {
			return fmt.Errorf("工单归档损坏 %s#%s: %s", p.Diagnostic(x.project), p.Diagnostic(x.issue), Safe(err))
		}
		if info.Size() != x.size || info.ModTime().UnixNano() != x.mtime {
			return fmt.Errorf("工单归档损坏或索引已过期 %s#%s: archive changed, rebuild required", p.Diagnostic(x.project), p.Diagnostic(x.issue))
		}
	}
	return nil
}
