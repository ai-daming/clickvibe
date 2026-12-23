package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// logIndexSnapshot describes one pinned projection snapshot.
type logIndexSnapshot struct {
	Epoch     int64
	Seq       int64
	IndexedAt string
	Snapshot  string
}

func readLogIndexSnapshot(db *sql.DB) (logIndexSnapshot, error) {
	epoch, err := logIndexMetaInt(db, "epoch")
	if err != nil {
		return logIndexSnapshot{}, err
	}
	seq, err := logIndexMetaInt(db, "seq")
	if err != nil {
		return logIndexSnapshot{}, err
	}
	idx, _ := logIndexMeta(db, "indexed_at")
	return logIndexSnapshot{Epoch: epoch, Seq: seq, IndexedAt: idx, Snapshot: fmt.Sprintf("v1:%d:%d", epoch, seq)}, nil
}

const logRowColumns = `seq,project,issue,id,time,time_ns,time_valid,kind,agent,role,profile,session,call_ids,providers,models,results,pr_ids,candidates,commits,meta,fingerprint,snippet,body_len,truncated,body_sha,body_kind,segment,orig_digest,art_path,phase,reduced,source,source_file,indexed_at`

type logRowScanner interface {
	Scan(dest ...any) error
}

func scanLogIndexRow(sc logRowScanner) (logIndexRow, error) {
	var r logIndexRow
	var valid, trunc, reduced int
	err := sc.Scan(&r.Seq, &r.Project, &r.Issue, &r.ID, &r.Time, &r.TimeNS, &valid,
		&r.Kind, &r.Agent, &r.Role, &r.Profile, &r.Session, &r.CallIDs, &r.Providers,
		&r.Models, &r.Results, &r.PRIDs, &r.Candidates, &r.Commits, &r.Meta,
		&r.Fingerprint, &r.Snippet, &r.BodyLen, &trunc, &r.BodySHA, &r.BodyKind,
		&r.Segment, &r.OrigDigest, &r.ArtPath, &r.Phase, &reduced, &r.Source,
		&r.SourceFile, &r.IndexedAt)
	if err != nil {
		return logIndexRow{}, err
	}
	r.TimeValid, r.Truncated, r.Reduced = valid != 0, trunc != 0, reduced != 0
	return r, nil
}

func queryLogIndexRows(ctx context.Context, db *sql.DB, lq logQuery, snap logIndexSnapshot, before *logKey) ([]logIndexRow, error) {
	where := []string{"seq <= ?"}
	args := []any{snap.Seq}
	if lq.Project != "" {
		where = append(where, "project = ?")
		args = append(args, lq.Project)
	}
	if lq.Issue != "" {
		where = append(where, "issue = ?")
		args = append(args, lq.Issue)
	}
	if lq.Profile != "" {
		where = append(where, "profile = ?")
		args = append(args, lq.Profile)
	}
	if lq.Kind != "" {
		where = append(where, "kind = ?")
		args = append(args, lq.Kind)
	}
	if lq.Agent != "" {
		where = append(where, "agent = ?")
		args = append(args, lq.Agent)
	}
	if lq.Session != "" {
		where = append(where, "session = ?")
		args = append(args, lq.Session)
	}
	if !lq.Since.IsZero() {
		where = append(where, "time_valid = 1 AND time_ns >= ?")
		args = append(args, lq.Since.UnixNano())
	}
	if !lq.Until.IsZero() {
		where = append(where, "time_valid = 1 AND time_ns <= ?")
		args = append(args, lq.Until.UnixNano())
	}
	if lq.Candidate != "" {
		where = append(where, "instr(candidates, ?) > 0")
		args = append(args, "\n"+strings.ReplaceAll(lq.Candidate, "\n", " ")+"\n")
	}
	if lq.To != "" {
		where = append(where, "json_extract(meta, '$.to') = ?")
		args = append(args, lq.To)
	}
	if lq.Digest != "" {
		where = append(where, "orig_digest = ?")
		args = append(args, lq.Digest)
	}
	if lq.MessageID != "" {
		// Exact recorded platform/receipt message correlation only; an
		// older event without the audit field never matches.
		where = append(where, "json_extract(meta, '$.audit.message_id') = ?")
		args = append(args, lq.MessageID)
	}
	if lq.Delegation > 0 {
		where = append(where, "json_extract(meta, '$.delegation') = ?")
		args = append(args, lq.Delegation)
	}
	if lq.Commit != "" {
		where = append(where, "(instr(commits, ?) > 0 OR instr(candidates, ?) > 0)")
		v := "\n" + strings.ReplaceAll(lq.Commit, "\n", " ") + "\n"
		args = append(args, v, v)
	}
	// Multi-valued identifier filters must restrict inside SQL so the
	// LIMIT sees only matching rows; filtering after LIMIT silently
	// drops matches crowded out by newer non-matching events.
	for _, f := range []struct{ col, val string }{
		{"call_ids", lq.Call},
		{"providers", lq.Provider},
		{"models", lq.Model},
		{"results", lq.Result},
		{"pr_ids", lq.PR},
	} {
		if v := multiValuePattern(f.val); v != "" {
			where = append(where, "instr("+f.col+", ?) > 0")
			args = append(args, v)
		}
	}
	if before != nil {
		where = append(where, "(time_ns < ? OR (time_ns = ? AND (project < ? OR (project = ? AND (issue < ? OR (issue = ? AND id < ?))))))")
		args = append(args, before.TimeNS, before.TimeNS, before.Project, before.Project, before.Issue, before.Issue, before.ID)
	}
	order := "ASC"
	if lq.Limit > 0 {
		order = "DESC"
	}
	query := `SELECT ` + logRowColumns + ` FROM events WHERE ` +
		strings.Join(where, " AND ") + ` ORDER BY time_ns ` + order + `, project ` + order + `, issue ` + order + `, id ` + order
	if lq.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, lq.Limit)
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []logIndexRow
	for rows.Next() {
		r, err := scanLogIndexRow(rows)
		if err != nil {
			return nil, err
		}
		if !logRowMatches(r, lq) {
			continue
		}
		out = append(out, r)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if lq.Limit > 0 {
		// SQL selected newest DESC; answer pages are ascending.
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, nil
}

// logRowMatches applies the additive identifier filters whose values live
// in multi-valued columns and therefore need exact delimiter checks.
func logRowMatches(r logIndexRow, lq logQuery) bool {
	if lq.Call != "" && !multiMatch(r.CallIDs, lq.Call) {
		return false
	}
	if lq.Provider != "" && !multiMatch(r.Providers, lq.Provider) {
		return false
	}
	if lq.Model != "" && !multiMatch(r.Models, lq.Model) {
		return false
	}
	if lq.Result != "" && !multiMatch(r.Results, lq.Result) {
		return false
	}
	if lq.PR != "" && !multiMatch(r.PRIDs, lq.PR) {
		return false
	}
	if lq.Digest != "" && r.OrigDigest != lq.Digest {
		return false
	}
	return true
}

func queryLogIndexRowByID(ctx context.Context, db *sql.DB, project, issue, id string) (logIndexRow, bool, error) {
	r, err := scanLogIndexRow(db.QueryRowContext(ctx, `SELECT `+logRowColumns+` FROM events WHERE project=? AND issue=? AND id=?`, project, issue, id))
	if errors.Is(err, sql.ErrNoRows) {
		return logIndexRow{}, false, nil
	}
	if err != nil {
		return logIndexRow{}, false, err
	}
	return r, true, nil
}
