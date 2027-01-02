package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type searchSourceCache struct {
	archives map[string]*cachedArchive
	online   map[string]p.Event
	audit    map[string]p.Event
	lastSeg  map[string]string
	lastBody map[string]map[string]string
}

type cachedArchive struct {
	a      issueArchive
	events map[string]p.Event
	err    error
}

func newSearchSourceCache() *searchSourceCache {
	return &searchSourceCache{
		archives: map[string]*cachedArchive{},
		online:   map[string]p.Event{},
		audit:    map[string]p.Event{},
		lastSeg:  map[string]string{},
		lastBody: map[string]map[string]string{},
	}
}

// searchReadBody loads one row's full body for scoped body search,
// decoding a segment at most once per contiguous segment pass and
// enforcing the same fingerprint/scope checks as event expansion.
func (s *Server) searchReadBody(ctx context.Context, r logIndexRow, cache *searchSourceCache) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if r.BodyKind == "none" {
		return "", nil
	}
	switch r.Source {
	case "online":
		key := r.Project + "\x00" + r.Issue + "\x00" + r.SourceFile
		if e, ok := cache.online[key]; ok {
			if r.Fingerprint != "" && eventFingerprint(e) != r.Fingerprint {
				return "", fmt.Errorf("event ID conflict: %s", r.ID)
			}
			return e.Text, nil
		}
		e, err := s.readOnlineEventFile(r.Project, r.Issue, r.SourceFile)
		if err == nil {
			cache.online[key] = e
			if r.Fingerprint != "" && eventFingerprint(e) != r.Fingerprint {
				return "", fmt.Errorf("event ID conflict: %s", r.ID)
			}
			return e.Text, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		// Online file packed concurrently: fall through to the archive.
	case "auditlog":
		e, ok := cache.audit[r.SourceFile]
		if !ok {
			var err error
			e, err = s.readAuditEventFile(r.SourceFile)
			if err != nil {
				return "", err
			}
			cache.audit[r.SourceFile] = e
		}
		if r.Fingerprint != "" && eventFingerprint(e) != r.Fingerprint {
			return "", fmt.Errorf("event ID conflict: %s", r.ID)
		}
		return e.Text, nil
	case "archive":
	default:
		return "", fmt.Errorf("unknown log source %q", p.Diagnostic(r.Source))
	}
	akey := r.Project + "\x00" + r.Issue
	ca := cache.archives[akey]
	if ca == nil {
		apath := filepath.Join(s.iaDir(r.Project, r.Issue), issueArchiveFile)
		a, have, err := loadArchiveIndexView(apath)
		ca = &cachedArchive{err: err}
		if err == nil && !have {
			ca.err = ErrLogEventNotFound
		} else if err == nil {
			if a.Project != r.Project || a.Issue != r.Issue {
				ca.err = fmt.Errorf("archive scope mismatch")
			} else {
				ca.a = a
				ca.events = make(map[string]p.Event, len(a.Events))
				for i := range a.Events {
					ca.events[a.Events[i].ID] = a.Events[i]
				}
			}
		}
		cache.archives[akey] = ca
	}
	if ca.err != nil {
		return "", fmt.Errorf("工单归档损坏 %s#%s: %s", p.Diagnostic(r.Project), p.Diagnostic(r.Issue), Safe(ca.err))
	}
	stored, ok := ca.events[r.ID]
	if !ok {
		return "", ErrLogEventNotFound
	}
	e := stored
	if e.Text == "" && r.BodyKind == "segment" {
		seg, ok := eventInSegment(ca.a, r.ID)
		if !ok {
			seg = archiveSegment{File: r.Segment}
		}
		found := false
		for _, cand := range ca.a.Segments {
			if cand.File == seg.File {
				seg, found = cand, true
				break
			}
		}
		if !found {
			return "", fmt.Errorf("工单归档损坏 %s#%s: segment %s not listed", p.Diagnostic(r.Project), p.Diagnostic(r.Issue), p.Diagnostic(r.Segment))
		}
		if cache.lastSeg[akey] != seg.File || cache.lastBody[akey] == nil {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			b, err := s.decodeSegmentTracked(filepath.Join(s.segDir(r.Project, r.Issue), seg.File), seg)
			if err != nil {
				return "", fmt.Errorf("工单归档损坏 %s#%s segment %s: %s", p.Diagnostic(r.Project), p.Diagnostic(r.Issue), p.Diagnostic(seg.File), Safe(err))
			}
			cache.lastSeg[akey] = seg.File
			cache.lastBody[akey] = b.Bodies
		}
		text, ok := cache.lastBody[akey][r.ID]
		if !ok {
			return "", fmt.Errorf("工单归档损坏 %s#%s: segment %s misses body %s", p.Diagnostic(r.Project), p.Diagnostic(r.Issue), p.Diagnostic(seg.File), p.Diagnostic(r.ID))
		}
		e.Text = text
	}
	stripped := (e.Kind == "model_in" || e.Kind == "model_out") && e.Text == ""
	if fp, ok := ca.a.Prints[e.ID]; ok && fp != "" && !stripped && fp != eventFingerprint(e) {
		return "", fmt.Errorf("工单归档损坏 %s#%s: archive event %s fingerprint mismatch", p.Diagnostic(r.Project), p.Diagnostic(r.Issue), p.Diagnostic(r.ID))
	}
	return e.Text, nil
}

func matchExcerpt(body, term string) (string, bool) {
	i := strings.Index(body, term)
	if i < 0 {
		return "", false
	}
	r := []rune(body)
	runeStart := len([]rune(body[:i]))
	runeEnd := runeStart + len([]rune(term))
	start := runeStart - logSnippetRunes/3
	if start < 0 {
		start = 0
	}
	end := runeEnd + logSnippetRunes/3
	if end > len(r) {
		end = len(r)
	}
	if end-start > logSnippetRunes*2 {
		end = start + logSnippetRunes*2
	}
	out := string(r[start:end])
	truncated := start > 0 || end < len(r)
	if start > 0 {
		out = "…" + out
	}
	if end < len(r) {
		out = out + "…"
	}
	return out, truncated
}

type searchHit struct {
	row  logIndexRow
	text string
	tr   bool
}

// searchLogsIndexed scans authoritative bodies for the scoped query.
// It checks ctx before every source read and segment decode; a canceled
// scan returns the explicit incomplete page (never Complete=true).
func (s *Server) searchLogsIndexed(ctx context.Context, lq logQuery) (p.LogPage, error) {
	db, err := s.openIndexForRead()
	if err != nil {
		return p.LogPage{}, logIndexErr(err)
	}
	defer db.Close()
	current, err := readLogIndexSnapshot(db)
	if err != nil {
		return p.LogPage{}, logIndexErr(err)
	}
	snap := current
	var before *logKey
	if lq.Cursor != "" {
		snap, before, err = s.resolveLogSnapshot(db, lq, current)
		if err != nil {
			return p.LogPage{}, err
		}
	}
	if err := s.checkLogSourcesFresh(ctx, db, lq.Project, lq.Issue); err != nil {
		if ctx.Err() != nil {
			return p.LogPage{Events: []p.LogItem{}, Coverage: protocolCoverage(logCoverage{Snapshot: snap.Snapshot}),
				Complete: false, Incomplete: []p.LogGap{{Scope: "search", Reason: "搜索已取消"}}}, nil
		}
		return p.LogPage{Events: []p.LogItem{}, Coverage: protocolCoverage(logCoverage{Snapshot: snap.Snapshot}),
			Complete: false, Incomplete: []p.LogGap{{Scope: logScope(lq.Project, lq.Issue), Reason: "搜索读取归档失败: " + p.Diagnostic(err.Error())}}}, err
	}
	cov, err := s.indexCoverage(ctx, db, snap)
	if err != nil && ctx.Err() == nil {
		return p.LogPage{}, logIndexErr(err)
	}
	dirty := s.indexDirtyGaps(lq.Project, lq.Issue)
	dirty = append(dirty, s.auditGapLogGaps(lq.Project, lq.Issue)...)
	page := p.LogPage{Events: []p.LogItem{}, Coverage: protocolCoverage(cov),
		Complete: len(dirty) == 0, Incomplete: protocolGaps(dirty)}
	if ctx.Err() != nil {
		page.Complete = false
		page.Incomplete = append(page.Incomplete, p.LogGap{Scope: "search", Reason: "搜索已取消"})
		return page, nil
	}
	scanQ := lq
	scanQ.Limit = 0
	rows, err := queryLogIndexRows(ctx, db, scanQ, snap, before)
	if err != nil {
		if ctx.Err() != nil {
			page.Complete = false
			page.Incomplete = append(page.Incomplete, p.LogGap{Scope: "search", Reason: "搜索已取消"})
			return page, nil
		}
		return p.LogPage{}, logIndexErr(err)
	}
	cache := newSearchSourceCache()
	var hits []searchHit
	canceled := false
	for i := len(rows) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			canceled = true
			break
		}
		r := rows[i]
		body, err := s.searchReadBody(ctx, r, cache)
		if err != nil {
			if ctx.Err() != nil {
				canceled = true
				break
			}
			page.Events = s.hitsToItems(ctx, hits)
			page.Complete = false
			reason := p.Diagnostic(err.Error())
			if len(reason) > 240 {
				reason = reason[:240]
			}
			scope := logScope(r.Project, r.Issue)
			if lq.Project != "" || lq.Issue != "" {
				scope = logScope(lq.Project, lq.Issue)
			}
			page.Incomplete = append(page.Incomplete, p.LogGap{Scope: scope, Reason: "搜索读取原文失败: " + reason})
			return page, err
		}
		// #1194: an ordinary caller's search matches and excerpts the
		// projected view — a private original's path body and a journal
		// summary's citation are neither matched nor echoed back. An admin
		// caller's body is raw.
		if r.OrigDigest != "" {
			if _, admin := p.AdminUser(ctx); !admin &&
				s.originalAdminOnly(s.artifactDir(r.Project, r.Issue), r.OrigDigest) {
				continue
			}
		}
		body = s.publicJournalBody(ctx, r.Project, r.Issue, r.Kind, body)
		excerpt, truncated := matchExcerpt(body, lq.Text)
		if excerpt == "" || !strings.Contains(body, lq.Text) {
			continue
		}
		hits = append(hits, searchHit{row: r, text: excerpt, tr: truncated})
		if lq.Limit > 0 && len(hits) >= lq.Limit {
			break
		}
	}
	if canceled {
		for i, j := 0, len(hits)-1; i < j; i, j = i+1, j-1 {
			hits[i], hits[j] = hits[j], hits[i]
		}
		page.Events = s.hitsToItems(ctx, hits)
		page.Complete = false
		page.Incomplete = append(page.Incomplete, p.LogGap{Scope: "search", Reason: "搜索已取消"})
		return page, nil
	}
	for i, j := 0, len(hits)-1; i < j; i, j = i+1, j-1 {
		hits[i], hits[j] = hits[j], hits[i]
	}
	page.Events = s.hitsToItems(ctx, hits)
	if lq.Limit > 0 && len(hits) == lq.Limit {
		oldestHit := hits[0].row
		found := false
		for _, r := range rows {
			if r.lessKey(oldestHit.key()) {
				found = true
				break
			}
		}
		if found {
			page.NextCursor = makeLogCursor(snap, cov, lq, oldestHit)
		}
	}
	return page, nil
}

func (s *Server) hitsToItems(ctx context.Context, hits []searchHit) []p.LogItem {
	out := make([]p.LogItem, 0, len(hits))
	for i := range hits {
		r := hits[i].row
		out = append(out, s.logItemForRow(ctx, r, hits[i].text))
	}
	return out
}

// SearchLogs is the scoped cancellable authoritative-body search.
func (s *Server) SearchLogs(ctx context.Context, q p.LogQuery) (p.LogPage, error) {
	lq := normalizeLogQuery(q)
	if err := s.validateLogQuery(lq); err != nil {
		return p.LogPage{}, err
	}
	if lq.Text == "" {
		return p.LogPage{}, errors.New("正文搜索需要非空的搜索条件")
	}
	if lq.Project == "" && lq.Issue == "" {
		return p.LogPage{}, errors.New("正文搜索需要 project 或 issue 范围")
	}
	return s.searchLogsIndexed(ctx, lq)
}
