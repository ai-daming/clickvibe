package server

// Index-backed log selection for #639: one shared filter/order/snapshot
// path serves metadata paging, scoped body search, NDJSON export and the
// deduped original manifest. Legacy callers keep LogsQuery's full-body
// read; an explicit additive query enters this projection and never
// silently falls back on an index/source failure.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// internal logGap/logCoverage carry server-side coverage details that
// are projected into the exact protocol response types.
type logGap struct {
	Scope  string
	Reason string
}

type logCoverage struct {
	Snapshot      string
	IndexedAt     time.Time
	CoversFrom    time.Time
	CoversThrough time.Time
	Events        int
}

func protocolGaps(in []logGap) []p.LogGap {
	if len(in) == 0 {
		return nil
	}
	out := make([]p.LogGap, 0, len(in))
	for _, g := range in {
		out = append(out, p.LogGap{Scope: g.Scope, Reason: g.Reason})
	}
	return out
}

func protocolCoverage(c logCoverage) p.LogCoverage {
	return p.LogCoverage{Snapshot: c.Snapshot, Through: c.CoversThrough}
}

func logQueryFingerprint(lq logQuery) string {
	sel := struct {
		Project, Issue, Profile, Kind, Agent, Session string
		Since, Until                                  string
		Call, Provider, Model, Result                 string
		PR, Candidate, Commit                         string
		To, Digest, MessageID                         string
		Delegation                                    int
		TextHash                                      string
		TextSet                                       bool
	}{
		Project: lq.Project, Issue: lq.Issue, Profile: lq.Profile,
		Kind: lq.Kind, Agent: lq.Agent, Session: lq.Session,
		Call: lq.Call, Provider: lq.Provider, Model: lq.Model, Result: lq.Result,
		PR: lq.PR, Candidate: lq.Candidate, Commit: lq.Commit,
		To: lq.To, Digest: lq.Digest, MessageID: lq.MessageID, Delegation: lq.Delegation,
		TextSet: lq.Text != "",
	}
	if lq.Text != "" {
		sel.TextHash = hash(lq.Text)
	}
	if !lq.Since.IsZero() {
		sel.Since = lq.Since.UTC().Format(time.RFC3339Nano)
	}
	if !lq.Until.IsZero() {
		sel.Until = lq.Until.UTC().Format(time.RFC3339Nano)
	}
	b, _ := json.Marshal(sel)
	return hash(string(b))
}

func parseLogSnapshot(s string) (int64, int64, bool) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 || parts[0] != "v1" {
		return 0, 0, false
	}
	var epoch, seq int64
	if _, err := fmt.Sscan(parts[1], &epoch); err != nil {
		return 0, 0, false
	}
	if _, err := fmt.Sscan(parts[2], &seq); err != nil {
		return 0, 0, false
	}
	return epoch, seq, true
}

func protocolAt(r logIndexRow) time.Time {
	if !r.TimeValid {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339Nano, r.Time)
	if err != nil {
		return time.Time{}
	}
	return at.UTC()
}

func rowProtocolKey(r logIndexRow) p.LogKey {
	return p.LogKey{At: protocolAt(r), Project: r.Project, Issue: r.Issue, ID: r.ID}
}

func isZeroInstant(at time.Time) bool {
	return at.Equal(time.Time{}) || (at.Year() == 1 && at.Month() == 1 && at.Day() == 1 &&
		at.Hour() == 0 && at.Minute() == 0 && at.Second() == 0 && at.Nanosecond() == 0)
}

func logKeyFromProtocol(k p.LogKey) logKey {
	ns := int64(math.MinInt64)
	if !isZeroInstant(k.At) {
		ns = k.At.UnixNano()
	}
	return logKey{TimeNS: ns, Project: k.Project, Issue: k.Issue, ID: k.ID}
}

func makeLogCursor(snap logIndexSnapshot, cov logCoverage, lq logQuery, r logIndexRow) string {
	k := rowProtocolKey(r)
	return p.EncodeLogCursor(p.LogCursor{
		Snapshot: snap.Snapshot,
		Through:  cov.CoversThrough,
		Filter:   logQueryFingerprint(lq),
		At:       k.At.UTC().Format(time.RFC3339Nano),
		Project:  k.Project, Issue: k.Issue, ID: k.ID,
	})
}

func (s *Server) resolveLogSnapshot(db *sql.DB, lq logQuery, current logIndexSnapshot) (logIndexSnapshot, *logKey, error) {
	if lq.Cursor == "" {
		return current, nil, nil
	}
	c, err := p.DecodeLogCursor(lq.Cursor)
	if err != nil {
		return logIndexSnapshot{}, nil, p.ErrLogCursor
	}
	if c.Filter != logQueryFingerprint(lq) {
		return logIndexSnapshot{}, nil, p.ErrLogCursor
	}
	epoch, seq, ok := parseLogSnapshot(c.Snapshot)
	if !ok {
		return logIndexSnapshot{}, nil, p.ErrLogCursor
	}
	if epoch != current.Epoch {
		return logIndexSnapshot{}, nil, errors.New("cursor 快照已失效（索引已重建）")
	}
	if seq < 0 {
		return logIndexSnapshot{}, nil, p.ErrLogCursor
	}
	if seq > current.Seq {
		return logIndexSnapshot{}, nil, errors.New("cursor 快照超出当前索引范围")
	}
	snap := logIndexSnapshot{Epoch: epoch, Seq: seq, IndexedAt: current.IndexedAt, Snapshot: c.Snapshot}
	k := logKeyFromProtocol(c.Key())
	return snap, &k, nil
}

func (s *Server) validateLogQuery(lq logQuery) error {
	if lq.Project != "" {
		if _, ok := s.projects[lq.Project]; !ok {
			return errors.New("unknown project")
		}
	}
	return nil
}

func logCoverageFromEvents(es []p.Event) logCoverage {
	cov := logCoverage{Snapshot: "", Events: len(es)}
	for _, e := range es {
		at, err := time.Parse(time.RFC3339Nano, e.Time)
		if err != nil {
			continue
		}
		if cov.CoversFrom.IsZero() || at.Before(cov.CoversFrom) {
			cov.CoversFrom = at
		}
		if cov.CoversThrough.IsZero() || at.After(cov.CoversThrough) {
			cov.CoversThrough = at
		}
	}
	return cov
}

func (s *Server) indexCoverage(ctx context.Context, db *sql.DB, snap logIndexSnapshot) (logCoverage, error) {
	cov := logCoverage{Snapshot: snap.Snapshot}
	if snap.IndexedAt != "" {
		if at, err := time.Parse(time.RFC3339Nano, snap.IndexedAt); err == nil {
			cov.IndexedAt = at
		}
	}
	var count int
	var from, through sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), MIN(CASE WHEN time_valid=1 THEN time_ns END), MAX(CASE WHEN time_valid=1 THEN time_ns END) FROM events WHERE seq <= ?`, snap.Seq).Scan(&count, &from, &through); err != nil {
		return cov, err
	}
	cov.Events = count
	if from.Valid {
		cov.CoversFrom = time.Unix(0, from.Int64).UTC()
	}
	if through.Valid {
		cov.CoversThrough = time.Unix(0, through.Int64).UTC()
	}
	return cov, nil
}

func logIndexErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrLogIndexMissing) || errors.Is(err, ErrLogIndexCorrupt) {
		return err
	}
	return fmt.Errorf("%w: %s", ErrLogIndexCorrupt, Safe(err))
}

func (s *Server) openIndexForRead() (*sql.DB, error) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	return openLogIndex(s.logIndexPath(), false)
}

func (s *Server) logOriginForRow(r logIndexRow, e p.Event, atts []p.LogAttachment) p.LogOrigin {
	if isPublishedKind(e.Kind) && artifactDigest(e.To) {
		o := p.LogOrigin{Storage: "artifact", Phase: r.Phase, Digest: e.To, Path: e.Text,
			DownloadURL: p.LogArtifactURL(e.Project, e.Issue, e.To)}
		if e.Kind == p.OriginalKind {
			o.Storage = "original"
		}
		for _, a := range atts {
			if a.Digest == e.To {
				o.Size = a.Size
			}
		}
		return o
	}
	o := p.LogOrigin{Storage: "online", Phase: r.Phase, Size: int64(r.BodyLen)}
	switch r.Source {
	case "archive":
		if r.BodyKind == "segment" {
			o.Storage = "segment"
			o.Archive = issueArchiveFile
			o.Segment = r.Segment
		} else {
			o.Storage = "archive"
			o.Archive = issueArchiveFile
		}
	case "online", "auditlog":
		o.Storage = "online"
	}
	return o
}

// logItemForRow builds one metadata list item. A journal-kind row's
// summary is projected to the caller's visibility (#1194): a stored snippet
// that reaches the admin-only credential-selection citation is recomputed
// from the redacted body, and an ordinary caller never sees the private
// rel or digest in the list either.
func (s *Server) logItemForRow(ctx context.Context, r logIndexRow, summary string) p.LogItem {
	summary = s.publicJournalRowSummary(ctx, r, summary)
	e := s.projectRow(ctx, r, "", false)
	atts := s.protocolAttachments(e)
	item := p.LogItem{Event: e, Summary: summary, TextOmitted: true}
	origin := s.logOriginForRow(r, e, atts)
	item.Origin = &origin
	item.Attachments = atts
	return item
}

// LogsPage is the explicit index page entry. A legacy query is handled
// by LogsQuery (the connector only calls LogsPage for q.UsesIndex()).
// Every returned item is index metadata + bounded summary; full bodies
// are expanded on demand through LocateLogOriginal.
func (s *Server) LogsPage(ctx context.Context, q p.LogQuery) (p.LogPage, error) {
	lq := normalizeLogQuery(q)
	if err := s.validateLogQuery(lq); err != nil {
		return p.LogPage{}, err
	}
	if lq.Text != "" {
		return s.searchLogsIndexed(ctx, lq)
	}
	return s.logsPageIndexed(ctx, lq)
}

func (s *Server) logsPageIndexed(ctx context.Context, lq logQuery) (p.LogPage, error) {
	db, err := s.openIndexForRead()
	if err != nil {
		return p.LogPage{}, logIndexErr(err)
	}
	defer db.Close()
	current, err := readLogIndexSnapshot(db)
	if err != nil {
		return p.LogPage{}, logIndexErr(err)
	}
	snap, before, err := s.resolveLogSnapshot(db, lq, current)
	if err != nil {
		return p.LogPage{}, err
	}
	if err := s.checkLogSourcesFresh(ctx, db, lq.Project, lq.Issue); err != nil {
		return p.LogPage{}, err
	}
	rows, err := queryLogIndexRows(ctx, db, lq, snap, before)
	if err != nil {
		if ctx.Err() != nil {
			cov, _ := s.indexCoverage(context.Background(), db, snap)
			return p.LogPage{Events: []p.LogItem{}, Coverage: protocolCoverage(cov), Complete: false,
				Incomplete: []p.LogGap{{Scope: logScope(lq.Project, lq.Issue), Reason: "查询已取消"}}}, ctx.Err()
		}
		return p.LogPage{}, logIndexErr(err)
	}
	cov, err := s.indexCoverage(ctx, db, snap)
	if err != nil {
		return p.LogPage{}, logIndexErr(err)
	}
	gaps := s.indexDirtyGaps(lq.Project, lq.Issue)
	gaps = append(gaps, s.auditGapLogGaps(lq.Project, lq.Issue)...)
	page := p.LogPage{Events: make([]p.LogItem, 0, len(rows)), Coverage: protocolCoverage(cov),
		Complete: len(gaps) == 0, Incomplete: protocolGaps(gaps)}
	if lq.Limit > 0 && len(rows) > 0 {
		oldest := rows[0].key()
		probe := lq
		probe.Limit = 1
		more, err := queryLogIndexRows(ctx, db, probe, snap, &oldest)
		if err != nil {
			return p.LogPage{}, logIndexErr(err)
		}
		if len(more) > 0 {
			page.NextCursor = makeLogCursor(snap, cov, lq, rows[0])
		}
	}
	for _, r := range rows {
		item := s.logItemForRow(ctx, r, r.Snippet)
		page.Events = append(page.Events, item)
	}
	return page, nil
}

// LogIndexStatus reports the projection generation/coverage or the
// explicit reason it cannot answer.
func (s *Server) LogIndexStatus(ctx context.Context) p.LogIndexStatus {
	_ = ctx
	db, err := s.openIndexForRead()
	if err != nil {
		st := p.LogIndexStatus{State: "corrupt", Diagnostic: p.Diagnostic(err.Error())}
		if errors.Is(err, ErrLogIndexMissing) {
			st.State = "missing"
		}
		return st
	}
	defer db.Close()
	snap, err := readLogIndexSnapshot(db)
	if err != nil {
		return p.LogIndexStatus{State: "corrupt", Diagnostic: p.Diagnostic(err.Error())}
	}
	st := p.LogIndexStatus{State: "ready", Snapshot: snap.Snapshot}
	cov, err := s.indexCoverage(context.Background(), db, snap)
	if err == nil {
		st.Through = cov.CoversThrough
	}
	if ferr := s.checkLogSourcesFresh(context.Background(), db, "", ""); ferr != nil {
		st.State = "stale"
		st.Diagnostic = p.Diagnostic(ferr.Error())
		if len(st.Diagnostic) > 240 {
			st.Diagnostic = st.Diagnostic[:240]
		}
		return st
	}
	if gaps := s.indexDirtyGaps("", ""); len(gaps) > 0 {
		st.State = "stale"
		st.Diagnostic = p.Diagnostic(gaps[0].Reason)
		if len(st.Diagnostic) > 240 {
			st.Diagnostic = st.Diagnostic[:240]
		}
	}
	return st
}

// RebuildLogIndex rebuilds the SQLite projection from authoritative
// originals and manifests, returning the resulting status.
func (s *Server) RebuildLogIndex(ctx context.Context) (p.LogIndexStatus, error) {
	if err := s.rebuildLogIndexData(ctx); err != nil {
		return s.LogIndexStatus(ctx), err
	}
	return s.LogIndexStatus(ctx), nil
}

// Compile-time interface checks for the optional Server capabilities.
var (
	_ p.LogReader         = (*Server)(nil)
	_ p.LogSearcher       = (*Server)(nil)
	_ p.LogExporter       = (*Server)(nil)
	_ p.LogIndexer        = (*Server)(nil)
	_ p.LogOriginalOpener = (*Server)(nil)
)
