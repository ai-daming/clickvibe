package server

// The verifiable completed-delivery timestamp (#978): the one clock a
// "delivered" history view may order by. Two evidence sources exist, in
// strict priority:
//
//  1. The terminal decision's own CompletedAt, persisted atomically with
//     the closed hold — the authoritative time for every delivery saved
//     after the field existed.
//  2. The delivery chain's completion audit event, written exactly once
//     per completed cycle once the host itself has confirmed the merge and
//     the issue closure — authored just before the terminal decision is
//     saved, so a save that fails and recovers later still retains this
//     host-verified completion observation. Its request identity binds it
//     to the current terminal decision's candidate and review round, so a
//     previous delivery round's completion can never serve a reopened
//     issue's final delivery, and it remains valid evidence for records
//     delivered before CompletedAt existed.
//
// Creation, update and archival maintenance clocks — the end mark
// included, whose runtime and legacy-backfill origins are not
// distinguishable — never substitute for either source. A generic close,
// a cancellation or a partial delivery never reaches the terminal
// completion and stays unknown, as do records with no evidence at all.
// Unknown is a verified absence; an unreadable archive is an error.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deliverCompletedPrefix is the completion detail the delivery chain
// records with the terminal audit event; the prefix keeps the match
// anchored to the completion fact even when a delivery summary follows.
const deliverCompletedPrefix = "交付完成"

// CompletedDeliveryTime returns the verifiable time of the issue's
// final completed delivery, or the zero time when no verifiable evidence
// exists. A non-terminal decision — a pending or waiting chain, an armed
// wait, an open proposal, a hold, a partial delivery, a cancel — has no
// final completed delivery, so it reads unknown without touching the
// event store. Legacy records delivered before the delivery audit
// existed have neither evidence source: their time stays unknown instead
// of borrowing a maintenance or update clock. An error means evidence
// exists but cannot be read — a corrupt or out-of-scope archive — so a
// caller never mistakes an unreadable record for a verified unknown.
func (s *Server) CompletedDeliveryTime(ctx context.Context, pr p.Project, issueID string, d decision) (time.Time, error) {
	if ctx.Err() != nil {
		return time.Time{}, ctx.Err()
	}
	if !terminalDecision(d) || d.Delivery == nil {
		return time.Time{}, nil
	}
	if !d.Delivery.CompletedAt.IsZero() {
		return d.Delivery.CompletedAt, nil
	}
	req := deliveryReq(pr, p.Issue{ID: issueID}, "deliver", d.Delivery.PR.Head, d.Delivery.Review.Round)
	e, err := s.deliverCompletionEvent(ctx, pr.Name, issueID, req)
	if err != nil {
		return time.Time{}, err
	}
	if e == nil {
		return time.Time{}, nil
	}
	at, err := time.Parse(time.RFC3339Nano, e.Time)
	if err != nil {
		return time.Time{}, fmt.Errorf("completion event %s time %q: %w", e.ID, e.Time, err)
	}
	return at, nil
}

// deliverCompletionEvent finds the terminal completion audit event that
// matches the request identity, in the online event directory first and
// then in the per-issue archive. It returns nil when no event matches —
// evidence of unknown, not of failure. Compaction keeps every delivery
// event permanently (#636), but an archive can predate a re-delivery, so
// an archive alone does not vouch for an online record that cannot be
// decoded: unreadable evidence with no matching readable record anywhere
// is corruption, reported as an error.
//
//	e, bad, err := s.onlineCompletionEvent(...)
//	if err != nil { return nil, err }        // evidence unreadable
//	if e != nil { return e, nil }
//	... archive ...
//	if bad > 0 { return nil, err }           // undecodable evidence unarchived
func (s *Server) deliverCompletionEvent(ctx context.Context, project, issue, req string) (*p.Event, error) {
	meta := func(e *p.Event) bool {
		return e.Kind == deliveryKind && e.To == "deliver/confirmed" &&
			e.Audit != nil && e.Audit.Outcome == attemptConfirmed &&
			e.Audit.RequestID == req
	}
	// Online records keep the authored body, so the text prefix rides on
	// the online match. The archived matcher is metadata-only: packOnline
	// blanks large bodies and the segments reattach on read, so a compact
	// stored record cannot be judged by its text before the body is back.
	match := func(e *p.Event) bool {
		return meta(e) && strings.HasPrefix(e.Text, deliverCompletedPrefix)
	}
	e, bad, err := s.onlineCompletionEvent(project, issue, match)
	if err != nil {
		return nil, err
	}
	if e != nil {
		return e, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return s.archivedCompletionEvent(ctx, project, issue, meta, bad)
}

// onlineCompletionEvent scans the issue's online event records. A missing
// online directory is a genuinely absent record: the scan yields nothing.
// A directory that exists but cannot be read is unreadable evidence — an
// error, never a silent unknown. One undecodable file is counted in the
// returned total and skipped so the archive lookup can still settle the
// fact; the count lets the caller report the corruption when no matching
// readable evidence turns up anywhere — an archive does not clear it,
// because the archive can predate a re-delivery and never have packed
// that file.
func (s *Server) onlineCompletionEvent(project, issue string, match func(*p.Event) bool) (*p.Event, int, error) {
	dir := s.logdir(project, issue)
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("completion evidence unreadable %s#%s: %w", p.Diagnostic(project), p.Diagnostic(issue), err)
	}
	bad := 0
	for _, f := range ents {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			bad++
			continue
		}
		var e p.Event
		if err := json.Unmarshal(b, &e); err != nil {
			bad++
			continue
		}
		if e.Project != project || e.Issue != issue {
			continue
		}
		if match(&e) {
			e := e
			return &e, bad, nil
		}
	}
	return nil, bad, nil
}

// archivedCompletionEvent reads the per-issue archive when the online
// records no longer hold the completion event. The stored matcher is
// metadata-only — a compact stored body may be blank until the segments
// reattach — so a candidate is reattached first and its text prefix is
// verified only on the restored body; a body that does not carry the
// prefix is not this request's completion record and the scan continues.
// A corrupt or out-of-scope archive is an error — never a silent unknown.
// When no matching readable evidence turns up anywhere, an undecodable
// online file is reported as corruption regardless of the archive: the
// archive can predate a re-delivery and does not prove that file was ever
// packed. Without unreadable online files the absence is verified unknown.
func (s *Server) archivedCompletionEvent(ctx context.Context, project, issue string, match func(*p.Event) bool, unreadableOnline int) (*p.Event, error) {
	a, _, err := loadArchiveIndexView(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil {
		return nil, fmt.Errorf("completion evidence unreadable %s#%s: %w", p.Diagnostic(project), p.Diagnostic(issue), err)
	}
	for i := range a.Events {
		e := a.Events[i]
		if e.Project != project || e.Issue != issue || !match(&e) {
			continue
		}
		full, err := s.reattachArchivedEvent(ctx, project, issue, &a, e)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(full.Text, deliverCompletedPrefix) {
			return &full, nil
		}
	}
	if unreadableOnline > 0 {
		return nil, fmt.Errorf("completion evidence unreadable %s#%s: %d 条在线事件记录不可解码", p.Diagnostic(project), p.Diagnostic(issue), unreadableOnline)
	}
	return nil, nil
}
