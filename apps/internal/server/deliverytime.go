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
// event permanently (#636), so an event visible online today stays
// visible after the sweep packs it into the archive.
//
//	e, bad, err := s.onlineCompletionEvent(...)
//	if err != nil { return nil, err }        // evidence unreadable
//	if e != nil { return e, nil }
//	... archive ...
//	if !have && bad > 0 { return nil, err }  // uncompacted evidence unreadable
func (s *Server) deliverCompletionEvent(ctx context.Context, project, issue, req string) (*p.Event, error) {
	match := func(e *p.Event) bool {
		return e.Kind == deliveryKind && e.To == "deliver/confirmed" &&
			e.Audit != nil && e.Audit.Outcome == attemptConfirmed &&
			e.Audit.RequestID == req && strings.HasPrefix(e.Text, deliverCompletedPrefix)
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
	return s.archivedCompletionEvent(ctx, project, issue, match, bad)
}

// onlineCompletionEvent scans the issue's online event records. A missing
// online directory is a genuinely absent record: the scan yields nothing.
// A directory that exists but cannot be read is unreadable evidence — an
// error, never a silent unknown. One undecodable file is counted in the
// returned total and skipped: once the archival sweep has run, the archive
// retains every event and stays the authoritative record, so the archive
// lookup after this scan settles the fact; the count lets the caller
// surface the gap only when no archive exists and the event could not
// have been compacted out of the online window.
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
// records no longer hold the completion event. A corrupt or out-of-scope
// archive is an error — never a silent unknown. Without any archive, an
// undecodable online file from the scan above is reported as unreadable
// evidence too: nothing was ever compacted, so the event could only have
// lived in the online window.
func (s *Server) archivedCompletionEvent(ctx context.Context, project, issue string, match func(*p.Event) bool, unreadableOnline int) (*p.Event, error) {
	a, have, err := loadArchiveIndexView(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil {
		return nil, fmt.Errorf("completion evidence unreadable %s#%s: %w", p.Diagnostic(project), p.Diagnostic(issue), err)
	}
	if !have {
		if unreadableOnline > 0 {
			return nil, fmt.Errorf("completion evidence unreadable %s#%s: %d 条在线事件记录不可解码", p.Diagnostic(project), p.Diagnostic(issue), unreadableOnline)
		}
		return nil, nil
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
		return &full, nil
	}
	return nil, nil
}
