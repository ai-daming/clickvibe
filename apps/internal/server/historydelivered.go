package server

// The delivered-only history view (#978): the whole project's delivered
// issues ordered by their verifiable final completed-delivery time, newest
// first. Unlike the paged History view — which keeps the source's own order
// per page — this read gathers every source page into one global view, so
// the most recently delivered issue leads page one even when it sits on a
// later source page. The ordering key is CompletedDeliveryTime only: the
// terminal decision's atomic completion time, or the completion audit
// event for legacy records. Creation, update, close and archive times
// never substitute, and records whose time cannot be verified still appear,
// deterministically ordered after every verified delivery.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deliveredHistoryPage bounds one output page of the delivered view, the
// same page size the fallback history uses.
const deliveredHistoryPage = recordHistoryPage

// deliveredRow is one delivered issue in the global view: its display item
// and the verified ordering key. known marks a verifiable delivery time; a
// row with known=false — a verified-absent legacy time, or evidence that
// could not be read, which additionally marks the page partial — sorts
// after every verified row, by descending issue ID.
type deliveredRow struct {
	it    p.Item
	at    time.Time
	known bool
}

// DeliveredHistory serves the outcome=delivered history view: every visible
// delivered issue of the project, newest completed delivery first, with a
// deterministic issue-ID tie break and verified-unknown records last. The
// continuation is an opaque keyset cursor bound to this project, so pages
// keep a stable order across refreshes without stored state and a token
// cannot be reused across projects: each page re-reads the global view and
// resumes strictly after the last row the caller received, so a retry
// after a partial read can only append rows that belong after the already
// displayed results. Ignored issues never count: visibility
// is decided before pagination, so a hidden row can never occupy a page
// slot or anchor a cursor. The fallback for hosts without paged history
// keeps its explicitly partial known-scope note.
func (s *Server) DeliveredHistory(ctx context.Context, name, cursor string) (p.HistoryPage, error) {
	if s.hosts[name] == nil {
		return p.HistoryPage{}, errors.New("unknown project")
	}
	key, err := decodeDeliveredCursor(cursor, name)
	if err != nil {
		return p.HistoryPage{}, err
	}
	pr := s.projects[name]
	issues, srcErr := s.historySourceIssues(ctx, name)
	var notes []string
	if srcErr != nil {
		notes = append(notes, "历史来源读取中断，以下为已核实的部分结果："+p.Diagnostic(srcErr.Error()))
	}
	records, unreadable, err := s.pageDecisions(ctx, pr, issues, "delivered history issues")
	if err != nil {
		return p.HistoryPage{}, err
	}
	if unreadable > 0 {
		notes = append(notes, fmt.Sprintf("%d 条决策记录不可读，这些工单的终态判定可能不完整；其余记录已核实。", unreadable))
	}
	rows, evidenceErr := s.deliveredRows(ctx, name, pr, issues, records)
	if evidenceErr > 0 {
		notes = append(notes, fmt.Sprintf("%d 个已交付工单的交付时间证据不可读，这些工单未按交付时间排序。", evidenceErr))
	}
	if _, ok := s.hosts[name].(historyPager); !ok {
		// No paging capability: the coverage is explicitly partial, never
		// presented as complete history.
		notes = append(notes, "该来源不支持历史分页，按来源当前列表列出，可能不含列表之外的已结束工单。")
	}
	sortDeliveredRows(rows)
	rows = afterDeliveredKey(rows, key)
	page := p.HistoryPage{Partial: len(notes) > 0, Reason: strings.Join(notes, " ")}
	total := len(rows)
	if total > deliveredHistoryPage {
		rows = rows[:deliveredHistoryPage]
	}
	for _, r := range rows {
		page.Items = append(page.Items, r.it)
	}
	// The keyset after the last row goes out only when rows remain (or the
	// read was partial, so a retry should continue from here): an exhausted
	// complete view reports no continuation.
	if len(rows) > 0 && (total > deliveredHistoryPage || srcErr != nil) {
		last := rows[len(rows)-1]
		page.NextCursor = encodeDeliveredCursor(name, last)
	}
	// A partial upstream read keeps the verified rows already collected and
	// hands back the keyset after the last one, so a retry continues in
	// order instead of restarting — but it never claims completeness. With
	// nothing verified past the requested position the failure is returned
	// alone: the caller keeps its loaded rows and can retry the same cursor.
	if srcErr != nil && len(rows) == 0 {
		return p.HistoryPage{}, srcErr
	}
	return page, nil
}

// deliveredRows picks the visible delivered issues out of the gathered
// source view and resolves each one's ordering key. The delivered judgment
// is the same historyOutcome evidence rule every history view uses, and the
// ordering key is CompletedDeliveryTime; an unreadable evidence record is
// counted, kept in the unknown-position group and noted on the page, never
// silently treated as a verified unknown.
func (s *Server) deliveredRows(ctx context.Context, name string, pr p.Project, issues []p.Issue, records map[string]decision) ([]deliveredRow, int) {
	rows := []deliveredRow{}
	evidenceErr := 0
	for _, i := range issues {
		if deliveredHidden(i) {
			continue
		}
		d := records[decisionRef(i.ID)]
		if historyOutcome(i, d) != p.OutcomeDelivered {
			continue
		}
		it := s.item(name, i, d)
		row := deliveredRow{it: it}
		at, err := s.CompletedDeliveryTime(ctx, pr, i.ID, d)
		switch {
		case err != nil:
			evidenceErr++
		case at.IsZero():
			// Verified absence: a legacy record with no completion
			// evidence anywhere. It stays findable, after every verified
			// delivery.
		default:
			row.at, row.known = at, true
		}
		rows = append(rows, row)
	}
	return rows, evidenceErr
}

// historySourceIssues gathers the whole source view: every page of a
// paged-history host, or the host's own list once for the fallback. Issues
// are deduped by ID, so a source that repeats a row across pages cannot
// produce a duplicate. A failed page mid-way returns the issues collected
// so far together with the error — the caller delivers a partial view and
// never claims completeness. A stalled source cursor — the same cursor
// coming back again — stops with an explicit error instead of spinning.
func (s *Server) historySourceIssues(ctx context.Context, name string) ([]p.Issue, error) {
	pager, ok := s.hosts[name].(historyPager)
	if !ok {
		issues, err := s.hosts[name].List(ctx)
		if err != nil {
			return nil, err
		}
		return issues, nil
	}
	seen := map[string]bool{}
	byID := map[string]p.Issue{}
	ids := []string{}
	cursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return collectedIssues(byID, ids), err
		}
		pageIssues, next, err := pager.HistoryIssues(ctx, cursor)
		if err != nil {
			return collectedIssues(byID, ids), err
		}
		for _, i := range pageIssues {
			if _, dup := byID[i.ID]; !dup {
				byID[i.ID] = i
				ids = append(ids, i.ID)
			}
		}
		if next == "" {
			return collectedIssues(byID, ids), nil
		}
		if seen[next] {
			return collectedIssues(byID, ids), errors.New("历史来源游标未推进，已停止跨页读取")
		}
		seen[next] = true
		cursor = next
	}
}

func collectedIssues(byID map[string]p.Issue, ids []string) []p.Issue {
	out := make([]p.Issue, 0, len(ids))
	for _, id := range ids {
		out = append(out, byID[id])
	}
	return out
}

// deliveredHidden applies the console's ignore boundary: an issue labelled
// clickvibe:ignore (either accepted spelling, any case) stays out of the
// delivered view, decided before pagination so a hidden row can never
// occupy a page slot or anchor a cursor.
func deliveredHidden(i p.Issue) bool {
	for _, label := range i.Labels {
		if strings.EqualFold(label, "clickvibe:ignore") || strings.EqualFold(label, "clickvibe:ignored") {
			return true
		}
	}
	return false
}

// sortDeliveredRows orders the global view: verified times newest first,
// a descending issue-ID tie break for deliveries at the same instant, and
// verified-unknown records after every verified row, also by descending
// issue ID. The order is total and stable, so the keyset pagination below
// and a refreshed first page always agree.
func sortDeliveredRows(rows []deliveredRow) {
	sort.Slice(rows, func(a, b int) bool {
		x, y := rows[a], rows[b]
		switch {
		case x.known != y.known:
			return x.known
		case x.known && !x.at.Equal(y.at):
			return x.at.After(y.at)
		default:
			return x.it.Issue.ID > y.it.Issue.ID
		}
	})
}

// afterDeliveredKey keeps only the rows strictly after the cursor's keyset
// position, so a continuation never repeats or reshuffles what earlier
// pages already delivered.
func afterDeliveredKey(rows []deliveredRow, key deliveredKey) []deliveredRow {
	if key.empty {
		return rows
	}
	out := rows[:0]
	for _, r := range rows {
		if deliveredRowAfter(r, key) {
			out = append(out, r)
		}
	}
	return out
}

func deliveredRowAfter(r deliveredRow, key deliveredKey) bool {
	if !key.known {
		// The cursor sits in the unknown group: only unknown rows with a
		// smaller ID come after it.
		return !r.known && r.it.Issue.ID < key.id
	}
	if !r.known {
		return true // every unknown row sorts after the whole verified group
	}
	if !r.at.Equal(key.at) {
		return r.at.Before(key.at)
	}
	return r.it.Issue.ID < key.id
}

// deliveredKey is the decoded keyset position: the last row the caller has
// already received. It is opaque on the wire — a base64 token with a
// version prefix — and scope-checked on decode, so a foreign or malformed
// token is an error, never a silent restart from page one.
type deliveredKey struct {
	empty bool
	known bool
	at    time.Time
	id    string
}

const deliveredCursorPrefix = "dh1"

func encodeDeliveredCursor(project string, r deliveredRow) string {
	var raw string
	if r.known {
		raw = deliveredCursorPrefix + "|" + project + "|t|" + r.at.UTC().Format(time.RFC3339Nano) + "|" + r.it.Issue.ID
	} else {
		raw = deliveredCursorPrefix + "|" + project + "|u||" + r.it.Issue.ID
	}
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeDeliveredCursor(cursor, project string) (deliveredKey, error) {
	if cursor == "" {
		return deliveredKey{empty: true}, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return deliveredKey{}, errors.New("无效的已交付历史续页标记")
	}
	parts := strings.Split(string(raw), "|")
	if len(parts) != 5 || parts[0] != deliveredCursorPrefix {
		return deliveredKey{}, errors.New("无效的已交付历史续页标记")
	}
	// The token is bound to the project it was issued for: a cursor reused
	// across projects is out of scope, never a silent restart or a leak of
	// another project's position.
	if parts[1] != project || parts[1] == "" {
		return deliveredKey{}, errors.New("无效的已交付历史续页标记")
	}
	id := parts[4]
	if id == "" {
		return deliveredKey{}, errors.New("无效的已交付历史续页标记")
	}
	switch parts[2] {
	case "u":
		return deliveredKey{id: id}, nil
	case "t":
		at, err := time.Parse(time.RFC3339Nano, parts[3])
		if err != nil {
			return deliveredKey{}, errors.New("无效的已交付历史续页标记")
		}
		return deliveredKey{known: true, at: at, id: id}, nil
	default:
		return deliveredKey{}, errors.New("无效的已交付历史续页标记")
	}
}
