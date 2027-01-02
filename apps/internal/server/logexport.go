package server

import (
	"context"
	"errors"
	"sort"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ExportLogs returns the full-body events for exactly the same selection,
// order and snapshot as the query, plus the deduped originals manifest.
func (s *Server) ExportLogs(ctx context.Context, q p.LogQuery) (p.LogExport, error) {
	lq := normalizeLogQuery(q)
	if err := s.validateLogQuery(lq); err != nil {
		return p.LogExport{}, err
	}
	if !q.UsesIndex() {
		es, err := s.LogsQuery(ctx, q)
		if err != nil {
			return p.LogExport{}, err
		}
		exp := p.LogExport{Events: es, Coverage: p.LogCoverage{}, Complete: true}
		m := p.LogManifestFromEvents(es)
		exp.Originals = m.Originals
		return exp, nil
	}
	db, err := s.openIndexForRead()
	if err != nil {
		return p.LogExport{}, logIndexErr(err)
	}
	defer db.Close()
	current, err := readLogIndexSnapshot(db)
	if err != nil {
		return p.LogExport{}, logIndexErr(err)
	}
	snap, before, err := s.resolveLogSnapshot(db, lq, current)
	if err != nil {
		return p.LogExport{}, err
	}
	if err := s.checkLogSourcesFresh(ctx, db, lq.Project, lq.Issue); err != nil {
		return p.LogExport{}, err
	}
	cov, err := s.indexCoverage(ctx, db, snap)
	if err != nil {
		return p.LogExport{}, logIndexErr(err)
	}
	dirty := s.indexDirtyGaps(lq.Project, lq.Issue)
	dirty = append(dirty, s.auditGapLogGaps(lq.Project, lq.Issue)...)
	exp := p.LogExport{Events: []p.Event{}, Coverage: protocolCoverage(cov),
		Complete: len(dirty) == 0, Incomplete: protocolGaps(dirty), Originals: []p.LogManifestOriginal{}}
	if len(dirty) > 0 {
		return exp, errors.New("日志导出不完整: " + dirty[0].Reason)
	}
	var rows []logIndexRow
	if lq.Text != "" {
		page, err := s.searchLogsIndexed(ctx, lq)
		exp.Coverage = page.Coverage
		exp.Complete = page.Complete
		exp.Incomplete = page.Incomplete
		exp.NextCursor = page.NextCursor
		if err != nil {
			return exp, err
		}
		if !page.Complete {
			return exp, errors.New("日志导出不完整: 搜索未完整完成")
		}
		for _, it := range page.Events {
			r, ok, err := queryLogIndexRowByID(ctx, db, it.Project, it.Issue, it.ID)
			if err != nil {
				return exp, logIndexErr(err)
			}
			if ok {
				rows = append(rows, r)
			}
		}
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].lessKey(rows[j].key()) })
	} else {
		rows, err = queryLogIndexRows(ctx, db, lq, snap, before)
		if err != nil {
			if ctx.Err() != nil {
				exp.Complete = false
				exp.Incomplete = append(exp.Incomplete, p.LogGap{Scope: logScope(lq.Project, lq.Issue), Reason: "导出已取消"})
				return exp, ctx.Err()
			}
			return p.LogExport{}, logIndexErr(err)
		}
		if lq.Limit > 0 && len(rows) > 0 {
			oldest := rows[0].key()
			probe := lq
			probe.Limit = 1
			more, err := queryLogIndexRows(ctx, db, probe, snap, &oldest)
			if err != nil {
				return p.LogExport{}, logIndexErr(err)
			}
			if len(more) > 0 {
				exp.NextCursor = makeLogCursor(snap, cov, lq, rows[0])
			}
		}
	}
	for _, r := range rows {
		if err := ctx.Err(); err != nil {
			exp.Complete = false
			exp.Incomplete = append(exp.Incomplete, p.LogGap{Scope: logScope(lq.Project, lq.Issue), Reason: "导出已取消"})
			return exp, err
		}
		e, err := s.expandLogRow(ctx, r)
		if err != nil {
			exp.Complete = false
			reason := p.Diagnostic(err.Error())
			if len(reason) > 240 {
				reason = reason[:240]
			}
			exp.Incomplete = append(exp.Incomplete, p.LogGap{Scope: logScope(r.Project, r.Issue), Reason: "导出读取原文失败: " + reason})
			return exp, err
		}
		e = s.projectLogEvent(ctx, e, r.Phase)
		exp.Events = append(exp.Events, e)
	}
	m := p.LogManifestFromExport(exp)
	exp.Originals = m.Originals
	if exp.Originals == nil {
		exp.Originals = []p.LogManifestOriginal{}
	}
	return exp, nil
}

// ExportManifest describes the exact preview selection and deduped
// published originals; a metadata query never decodes segment bodies.
func (s *Server) ExportManifest(ctx context.Context, q p.LogQuery) (p.LogExportManifest, error) {
	lq := normalizeLogQuery(q)
	if err := s.validateLogQuery(lq); err != nil {
		return p.LogExportManifest{}, err
	}
	if !q.UsesIndex() {
		es, err := s.LogsQuery(ctx, q)
		if err != nil {
			return p.LogExportManifest{}, err
		}
		return p.LogManifestFromEvents(es), nil
	}
	db, err := s.openIndexForRead()
	if err != nil {
		return p.LogExportManifest{}, logIndexErr(err)
	}
	defer db.Close()
	current, err := readLogIndexSnapshot(db)
	if err != nil {
		return p.LogExportManifest{}, logIndexErr(err)
	}
	snap, before, err := s.resolveLogSnapshot(db, lq, current)
	if err != nil {
		return p.LogExportManifest{}, err
	}
	if err := s.checkLogSourcesFresh(ctx, db, lq.Project, lq.Issue); err != nil {
		return p.LogExportManifest{}, err
	}
	cov, err := s.indexCoverage(ctx, db, snap)
	if err != nil {
		return p.LogExportManifest{}, logIndexErr(err)
	}
	dirty := s.indexDirtyGaps(lq.Project, lq.Issue)
	dirty = append(dirty, s.auditGapLogGaps(lq.Project, lq.Issue)...)
	page := p.LogPage{Events: []p.LogItem{}, Coverage: protocolCoverage(cov),
		Complete: len(dirty) == 0, Incomplete: protocolGaps(dirty)}
	if lq.Text != "" {
		sp, err := s.searchLogsIndexed(ctx, lq)
		if err != nil {
			return p.LogExportManifest{}, err
		}
		page.Events = sp.Events
		page.Coverage = sp.Coverage
		page.Complete = sp.Complete
		page.Incomplete = sp.Incomplete
		page.NextCursor = sp.NextCursor
		return p.LogManifestFromPage(page), nil
	}
	rows, err := queryLogIndexRows(ctx, db, lq, snap, before)
	if err != nil {
		return p.LogExportManifest{}, logIndexErr(err)
	}
	for _, r := range rows {
		page.Events = append(page.Events, s.logItemForRow(ctx, r, r.Snippet))
	}
	return p.LogManifestFromPage(page), nil
}
