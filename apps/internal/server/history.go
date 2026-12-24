package server

import (
	"context"
	"encoding/base64"
	"errors"
	"sort"
	"strconv"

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
func (s *Server) hostHistory(ctx context.Context, name string, pager historyPager, cursor string) (p.HistoryPage, error) {
	issues, next, err := pager.HistoryIssues(ctx, cursor)
	if err != nil {
		return p.HistoryPage{}, err
	}
	records, err := scanDecisions(ctx, s.projects[name], "history issues")
	if err != nil {
		return p.HistoryPage{}, err
	}
	page := p.HistoryPage{NextCursor: next}
	for _, i := range issues {
		d := records[decisionRef(i.ID)]
		if historyOutcome(i, d) == "" {
			continue
		}
		page.Items = append(page.Items, s.item(name, i, d))
	}
	return page, nil
}

// historyOutcome judges a verified terminal state from evidence only:
// delivered needs a recorded merged PR, cancelled the terminal cancel hold
// (the host record may still be open), closed a host closure without
// delivery evidence. Everything else — still-open work, a pending delivery
// chain — reads as not historical and returns "".
func historyOutcome(i p.Issue, d decision) p.HistoryOutcome {
	switch {
	case d.Hold == "cancelled":
		return p.OutcomeCancelled
	case d.Delivery != nil && d.Delivery.PR.Merged:
		return p.OutcomeDelivered
	case i.Closed:
		return p.OutcomeClosed
	}
	return ""
}

// recordHistory is the fallback for hosts without paged history: it reads
// the source's own list and keeps only issues with a verified terminal
// outcome. The page always marks the known scope — without a paging
// capability the Server cannot prove the list covers every closed issue —
// so a caller never mistakes this for complete history.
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
	records, err := scanDecisions(ctx, s.projects[name], "history records")
	if err != nil {
		return p.HistoryPage{}, err
	}
	history := []p.Issue{}
	for _, i := range issues {
		if historyOutcome(i, records[decisionRef(i.ID)]) != "" {
			history = append(history, i)
		}
	}
	sort.Slice(history, func(a, b int) bool { return history[a].ID < history[b].ID })
	page := p.HistoryPage{Partial: true, Reason: "该来源不支持历史分页，按来源当前列表列出，可能不含列表之外的已结束工单"}
	if offset > len(history) {
		offset = len(history)
	}
	end := offset + recordHistoryPage
	if end > len(history) {
		end = len(history)
	}
	for _, i := range history[offset:end] {
		page.Items = append(page.Items, s.item(name, i, records[decisionRef(i.ID)]))
	}
	if end < len(history) {
		page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(end)))
	}
	return page, nil
}
