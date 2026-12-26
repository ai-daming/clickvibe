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

// deliveredRow is one delivered issue in the global view with the verified
// ordering key; the display item is projected only for the rows a page
// actually returns. known marks a verifiable delivery time; a row with
// known=false — a verified-absent legacy time, or evidence that could not
// be read, which additionally marks the page partial — sorts after every
// verified row, by descending issue ID.
type deliveredRow struct {
	i     p.Issue
	d     decision
	at    time.Time
	known bool
}

// DeliveredHistory serves the outcome=delivered history view: every visible
// delivered issue of the project, newest completed delivery first, with a
// deterministic issue-ID tie break and verified-unknown records last. A
// transient upstream failure never advances a continuation: from a
// non-empty cursor any incomplete read is returned as a locatable error
// alone — a partial scan can have missed rows whose keys sort before any
// keyset it could produce, so advancing past them would skip them
// permanently — and the caller keeps its loaded rows and exact cursor for
// a retry. From the first page the verified rows stay visible as known
// history, marked partial with refresh-to-recover guidance, and no
// continuation is issued from that partial scan. One completeness gate
// covers every read that can change visible membership or order: the
// source pages, the decision records and the delivery-time evidence. A
// cancelled read is a failed read, never a partial success. Ignored
// issues never count in the gate: visibility is decided before it, so a
// hidden row can never occupy a page slot, anchor a cursor or spoil an
// otherwise complete read. A verified-absent legacy time is not an
// incomplete read, and the fallback for hosts without paged history keeps
// its explicitly partial known-scope note while still paging on.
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
	if srcErr != nil && ctx.Err() != nil {
		// A cancelled read is a failed read, never a partial success: the
		// caller retries from the same position once it stops cancelling.
		return p.HistoryPage{}, srcErr
	}
	var notes []string
	if srcErr != nil && !key.empty {
		// A continuation upstream failure is returned alone: a partial
		// scan may have missed rows that sort before any keyset computed
		// from what it did see, so the page and its cursor survive and the
		// caller retries the same position once the source recovers.
		return p.HistoryPage{}, fmt.Errorf("已交付历史续页读取中断：%s", p.Diagnostic(srcErr.Error()))
	}
	// Excluded issues leave the view before any record read, so a hidden
	// row's unreadable decision never counts in the completeness gate.
	visible := make([]p.Issue, 0, len(issues))
	for _, i := range issues {
		if !deliveredHidden(i) {
			visible = append(visible, i)
		}
	}
	records, unreadable, err := s.pageDecisions(ctx, pr, visible, "delivered history issues")
	if err != nil {
		return p.HistoryPage{}, err
	}
	if unreadable > 0 {
		notes = append(notes, fmt.Sprintf("%d 条决策记录不可读，这些工单的终态判定可能不完整；其余记录已核实。", unreadable))
	}
	rows, evidenceErr := s.deliveredRows(ctx, name, pr, visible, records)
	if evidenceErr > 0 {
		notes = append(notes, fmt.Sprintf("%d 个已交付工单的交付时间证据不可读，这些工单未按交付时间排序。", evidenceErr))
	}
	// One completeness gate covers every read that can change visible
	// membership or order: the source pages, the decision records and the
	// delivery-time evidence. An incomplete read never advances the
	// continuation — from a non-empty cursor it is the error alone, the
	// caller keeps its exact retry cursor and appends nothing; from the
	// first page the verified rows stay visible as known history below.
	// A verified-absent legacy time is a complete read, and intrinsic
	// list-only scope (its own note above) alone stays pageable.
	complete := srcErr == nil && unreadable == 0 && evidenceErr == 0
	if !complete && !key.empty {
		return p.HistoryPage{}, fmt.Errorf("已交付历史续页记录不完整，已保留当前页与续页标记：%s", strings.Join(deliveredIncompleteCauses(srcErr, unreadable, evidenceErr), "；"))
	}
	if _, ok := s.hosts[name].(historyPager); !ok {
		// No paging capability: the coverage is explicitly partial, never
		// presented as complete history.
		notes = append(notes, "该来源不支持历史分页，按来源当前列表列出，可能不含列表之外的已结束工单。")
	}
	if srcErr != nil {
		// First-page partial: the verified rows stay visible as known
		// history, but a transient scan that can have missed rows issues no
		// continuation — a refresh re-reads the whole view and recovers
		// everything in order.
		notes = append(notes, "历史来源读取中断，以下为已核实的部分结果："+p.Diagnostic(srcErr.Error())+"；请刷新以恢复完整历史。")
	}
	sortDeliveredRows(rows)
	rows = afterDeliveredKey(rows, key)
	page := p.HistoryPage{Partial: len(notes) > 0, Reason: strings.Join(notes, " ")}
	total := len(rows)
	if total > deliveredHistoryPage {
		rows = rows[:deliveredHistoryPage]
	}
	// Display items are projected only for the rows this page returns: the
	// ordering and pagination never need them, so a one-page read does not
	// pay the full project's item runtime.
	at := s.pl(name).displayBoundary()
	for _, r := range rows {
		it := s.item(name, r.i, r.d)
		it.PreEnrollment = historical(r.i, at)
		page.Items = append(page.Items, it)
	}
	// The keyset after the last row goes out only from a complete read with
	// rows remaining: a partial scan issues no continuation (see above),
	// and an exhausted complete view reports none.
	if complete && total > deliveredHistoryPage {
		last := rows[len(rows)-1]
		page.NextCursor = encodeDeliveredCursor(name, last)
	}
	if srcErr != nil && len(rows) == 0 {
		// Nothing verified on the first page: the failure is the answer.
		return p.HistoryPage{}, srcErr
	}
	return page, nil
}

// deliveredIncompleteCauses names, in a bounded locatable form, which
// read left the delivered view incomplete: the source pages, the decision
// records or the delivery-time evidence.
func deliveredIncompleteCauses(srcErr error, unreadable, evidenceErr int) []string {
	var causes []string
	if srcErr != nil {
		causes = append(causes, "历史来源读取中断："+p.Diagnostic(srcErr.Error()))
	}
	if unreadable > 0 {
		causes = append(causes, fmt.Sprintf("%d 条决策记录不可读", unreadable))
	}
	if evidenceErr > 0 {
		causes = append(causes, fmt.Sprintf("%d 个交付时间证据不可读", evidenceErr))
	}
	return causes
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
		row := deliveredRow{i: i, d: d}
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
			return x.i.ID > y.i.ID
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
		return !r.known && r.i.ID < key.id
	}
	if !r.known {
		return true // every unknown row sorts after the whole verified group
	}
	if !r.at.Equal(key.at) {
		return r.at.Before(key.at)
	}
	return r.i.ID < key.id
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
		raw = deliveredCursorPrefix + "|" + project + "|t|" + r.at.UTC().Format(time.RFC3339Nano) + "|" + r.i.ID
	} else {
		raw = deliveredCursorPrefix + "|" + project + "|u||" + r.i.ID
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
