package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// historyPager is the narrow read capability a host offers so the Server
// can page through every issue regardless of host state (#843). It stays
// separate from the required Host interface: hosts without it fall back to
// the local decision records with an explicit known-scope note.
type historyPager interface {
	HistoryIssues(ctx context.Context, cursor string) ([]p.Issue, string, error)
}

// recordHistoryPage bounds one fallback page: local records are read one
// host Get per issue, so the page stays bounded even on a large backlog.
const recordHistoryPage = 20

// History implements the optional protocol.HistoryReader capability for
// project-scoped read-only history. It never changes the default open
// listing, the ignore rules, the dependency graph or task admission: the
// open query stays exactly as it was, and history only adds a separate,
// paged view. Open items without a verified terminal state never appear
// here, so the open range and the history range cannot double-count.
func (s *Server) History(ctx context.Context, name, cursor string) (p.HistoryPage, error) {
	if s.hosts[name] == nil {
		return p.HistoryPage{}, errors.New("unknown project")
	}
	if pager, ok := s.hosts[name].(historyPager); ok {
		return s.hostHistory(ctx, name, pager, cursor)
	}
	return s.recordHistory(ctx, name, cursor)
}

// hostHistory pages the full host source and keeps only issues with a
// verified terminal outcome. A failed continuation returns the error: the
// caller keeps the records it already loaded and can retry the same cursor.
// One unreadable decision record never drops the page's verified items —
// it marks the page partial with a scope note instead.
func (s *Server) hostHistory(ctx context.Context, name string, pager historyPager, cursor string) (p.HistoryPage, error) {
	issues, next, err := pager.HistoryIssues(ctx, cursor)
	if err != nil {
		return p.HistoryPage{}, err
	}
	records, unreadable, err := s.pageDecisions(ctx, s.projects[name], issues, "history issues")
	if err != nil {
		return p.HistoryPage{}, err
	}
	// #974: the enrollment boundary is a display annotation on each record,
	// never a row filter: the continuation cursor comes from the source and
	// paging keeps its exact place, so a page full of pre-enrollment records
	// still returns its next_cursor and later eligible pages load.
	at := s.pl(name).displayBoundary()
	page := p.HistoryPage{NextCursor: next}
	for _, i := range issues {
		d := records[decisionRef(i.ID)]
		if historyOutcome(i, d) == "" {
			continue
		}
		it := s.item(name, i, d)
		it.PreEnrollment = historical(i, at)
		page.Items = append(page.Items, it)
	}
	if unreadable > 0 {
		page.Partial = true
		page.Reason = fmt.Sprintf("%d 条决策记录不可读，这些工单的终态判定可能不完整；本页其余记录已核实。", unreadable)
	}
	return page, nil
}

// historyOutcome judges a verified terminal state from evidence only.
// Cancelled wins: a local terminal cancel hold counts even while the host
// record is still open, and a host-native cancellation counts without any
// local record. Delivered needs the same completed-delivery evidence the
// archive writes — merged PR, closed hold, nothing pending, no armed wait,
// no open proposal, no partial delivery — so a paused partial delivery or
// a merged PR still awaiting close confirmation never reads as delivered.
// Everything else — still-open work, a pending delivery chain — reads as
// not historical and returns "".
func historyOutcome(i p.Issue, d decision) p.HistoryOutcome {
	switch {
	case d.Hold == "cancelled":
		return p.OutcomeCancelled
	case terminalDecision(d):
		return p.OutcomeDelivered
	case i.Cancelled:
		return p.OutcomeCancelled
	case i.Closed:
		return p.OutcomeClosed
	}
	return ""
}

// listDecisionRefs lists the project's decision refs once: ref name to the
// blob sha the ref points at.
func listDecisionRefs(ctx context.Context, pr p.Project, what string) (map[string]string, error) {
	out, err := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(objectname) %(refname)", "refs/clickvibe/decisions/")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	shas := make(map[string]string)
	if out == "" {
		return shas, nil
	}
	for _, line := range strings.Split(out, "\n") {
		sha, ref, ok := strings.Cut(line, " ")
		if !ok || len(sha) < 8 {
			return nil, fmt.Errorf("%s: malformed decision ref", what)
		}
		shas[ref] = sha
	}
	return shas, nil
}

// pageDecisions reads the decision records one history page needs, and only
// those. It lists the decision refs once, then reads each referenced blob on
// its own: one unreadable or undecodable record skips that issue and is
// counted in the returned total instead of dropping the page's verified
// items — the lane's all-or-nothing scan stays for execution paths that
// must refuse to advance over an unreadable position.
func (s *Server) pageDecisions(ctx context.Context, pr p.Project, issues []p.Issue, what string) (map[string]decision, int, error) {
	shas, err := listDecisionRefs(ctx, pr, what)
	if err != nil {
		return nil, 0, err
	}
	bySha := map[string][]string{} // blob sha -> the page's decision refs it backs
	for _, i := range issues {
		ref := decisionRef(i.ID)
		if sha, ok := shas[ref]; ok {
			bySha[sha] = append(bySha[sha], ref)
		}
	}
	records := make(map[string]decision, len(bySha))
	unreadable := 0
	for sha, refs := range bySha {
		content, err := git(ctx, pr.Path, nil, "cat-file", "blob", sha)
		if err != nil {
			unreadable += len(refs)
			continue
		}
		var d decision
		if err := json.Unmarshal([]byte(content), &d); err != nil {
			unreadable += len(refs)
			continue
		}
		d.revision = sha
		for _, ref := range refs {
			records[ref] = d
		}
	}
	return records, unreadable, nil
}

// recordHistory is the fallback for hosts without paged history: it reads
// the source's own list and keeps only issues with a verified terminal
// outcome. The page always marks the known scope — without a paging
// capability the Server cannot prove the list covers every closed issue —
// so a caller never mistakes this for complete history. Decision records
// are read one page window at a time, so a single unreadable record marks
// the affected issues instead of dropping the page.
func (s *Server) recordHistory(ctx context.Context, name, cursor string) (p.HistoryPage, error) {
	offset := -1
	if cursor == "" {
		offset = 0
	} else if raw, err := base64.RawURLEncoding.DecodeString(cursor); err == nil {
		offset, err = strconv.Atoi(string(raw))
		if err != nil {
			offset = -1
		}
	}
	if offset < 0 {
		return p.HistoryPage{}, errors.New("invalid history cursor")
	}
	issues, err := s.hosts[name].List(ctx)
	if err != nil {
		return p.HistoryPage{}, err
	}
	shas, err := listDecisionRefs(ctx, s.projects[name], "history records")
	if err != nil {
		return p.HistoryPage{}, err
	}
	// Candidate selection stays decidable before any record content is
	// read: a terminal host state, or any issue a decision ref exists for
	// (delivered work may still be open on the host, and so may a
	// decision-cancelled issue). #974: enrollment eligibility is a display
	// annotation on each record, never a selection filter — every record
	// keeps its pagination slot, so cursors stay stable across restarts.
	at := s.pl(name).displayBoundary()
	history := []p.Issue{}
	for _, i := range issues {
		if i.Closed || i.Cancelled || shas[decisionRef(i.ID)] != "" {
			history = append(history, i)
		}
	}
	sort.Slice(history, func(a, b int) bool { return history[a].ID < history[b].ID })
	if offset > len(history) {
		offset = len(history)
	}
	end := offset + recordHistoryPage
	if end > len(history) {
		end = len(history)
	}
	records, unreadable, err := s.pageDecisions(ctx, s.projects[name], history[offset:end], "history records")
	if err != nil {
		return p.HistoryPage{}, err
	}
	page := p.HistoryPage{Partial: true, Reason: "该来源不支持历史分页，按来源当前列表列出，可能不含列表之外的已结束工单。"}
	if unreadable > 0 {
		page.Reason += fmt.Sprintf(" %d 条决策记录不可读，这些工单的终态判定可能不完整；本页其余记录已核实。", unreadable)
	}
	for _, i := range history[offset:end] {
		d := records[decisionRef(i.ID)]
		if historyOutcome(i, d) == "" {
			continue
		}
		it := s.item(name, i, d)
		it.PreEnrollment = historical(i, at)
		page.Items = append(page.Items, it)
	}
	if end < len(history) {
		page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(end)))
	}
	return page, nil
}
