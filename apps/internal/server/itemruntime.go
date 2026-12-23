package server

// Item runtime display wiring (#832): the issue list (and the dependency
// graph the console builds from the same items) shares one projection of
// provable start, run and reported-usage facts per item. The wiring reads
// each request's visible issue event records once, buckets them by
// project+issue, and hands every item's slice to the same helpers the team
// detail view uses — projectRuntimeStarts, teamUsageFromEvents and
// usageSummaryFor. A list row never rescans the archive by itself and never
// re-reads an original the same request already consumed.
//
// Authorization and business flow are untouched: the caller (Items) has
// already scoped the request to configured projects and their visible
// issues, and the wiring performs no write anywhere.

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type itemRuntimeKey struct{ project, issue string }

// itemRuntimeRow is one listed item's already-read inputs. The lease is the
// same snapshot displayItem rendered, so the runtime projection and the
// displayed run clock agree.
type itemRuntimeRow struct {
	project, issue string
	d              decision
	l              lease
}

// itemRuntimeRead is one request's scoped event read: per project+issue
// event slices, or a bounded gap naming the issue record that could not be
// read.
type itemRuntimeRead struct {
	events map[itemRuntimeKey][]p.Event
	gaps   map[itemRuntimeKey][]p.LogGap
}

// wireItemRuntime fills each item's FirstStart, StartMissing and Usage from
// the existing records. Events are read once for the listed project issues
// and bucketed by project+issue, so cross-project issues with the same
// number never share a bucket and a hidden issue is never read. When one
// issue's event record cannot be read, verified online facts of that issue
// stay visible beside its bounded usage gap, a missing start states the
// archive reason, and every other listed issue keeps its verified facts.
func (s *Server) wireItemRuntime(ctx context.Context, items []p.Item, rows []itemRuntimeRow) error {
	if len(items) == 0 {
		return nil
	}
	read, err := s.readItemRuntimeEvents(ctx, rows)
	if err != nil {
		return err
	}
	now := s.now()
	usage := map[itemRuntimeKey]*p.UsageSummary{}
	for j := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := rows[j]
		key := itemRuntimeKey{row.project, row.issue}
		gaps := read.gaps[key]
		var live *lease
		if leaseHasTiming(&row.l) {
			live = &row.l
		}
		report := projectRuntimeStarts(read.events[key], &row.d, live, gaps, now)
		it := &items[j]
		it.FirstStart = report.FirstStart
		it.StartMissing = report.StartMissing
		if sum := usage[key]; sum != nil {
			it.Usage = sum
			continue
		}
		entries, _, ugaps := s.teamUsageFromEvents(ctx, read.events[key], row.project, row.issue)
		if err := ctx.Err(); err != nil {
			return err
		}
		var usageGaps []p.LogGap
		if len(gaps) > 0 {
			usageGaps = append(usageGaps, gaps...)
		}
		if len(ugaps) > 0 {
			usageGaps = append(usageGaps, ugaps...)
		}
		sum := usageSummaryFor(entries, usageGaps, nil)
		usage[key] = &sum
		it.Usage = &sum
	}
	return nil
}

// readItemRuntimeEvents reads the event record of each visible project issue
// once under the archive lock: its verified issue archive followed by its
// online directory with the same replay dedupe, conflict detection and scope
// checks LogsQuery applies. Reads are restricted to the listed issues —
// neither another project's archives nor hidden issues of the same project
// are touched — and a failing issue becomes a per-issue gap instead of
// failing the whole list.
func (s *Server) readItemRuntimeEvents(ctx context.Context, rows []itemRuntimeRow) (*itemRuntimeRead, error) {
	read := &itemRuntimeRead{
		events: map[itemRuntimeKey][]p.Event{},
		gaps:   map[itemRuntimeKey][]p.LogGap{},
	}
	keys := make([]itemRuntimeKey, 0, len(rows))
	seen := map[itemRuntimeKey]bool{}
	for _, row := range rows {
		key := itemRuntimeKey{row.project, row.issue}
		if key.project == "" || key.issue == "" || seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
	}
	s.archive.Lock()
	defer s.archive.Unlock()
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if s.itemEventReadHook != nil {
			s.itemEventReadHook(key.project, key.issue)
		}
		events, errs := s.scanIssueEventsLocked(key.project, key.issue)
		read.events[key] = events
		for _, err := range errs {
			read.gaps[key] = append(read.gaps[key], p.LogGap{
				Scope:  "events:" + key.project + "#" + key.issue,
				Reason: Safe(err),
			})
		}
	}
	return read, nil
}

// scanIssueEventsLocked merges one visible issue's verified archive with its
// online event directory. The caller holds s.archive. A corrupt archive or
// an unreadable/conflicting online record becomes a bounded error while any
// independently verified part — the archive's events or the clean online
// copies — stays in the returned slice, so a partial read never erases facts
// it could still prove.
func (s *Server) scanIssueEventsLocked(project, issue string) ([]p.Event, []error) {
	archive, have, err := loadArchive(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	var gaps []error
	if err != nil {
		gaps = append(gaps, fmt.Errorf("工单归档损坏: %s", Safe(err)))
		have = false
	}
	var events []p.Event
	if have {
		if archive.Project != project || archive.Issue != issue {
			// The archive header names another scope despite its path:
			// serve nothing from it instead of its foreign content — and
			// say so: a silent drop would masquerade as an issue that
			// never started when its facts live in that unreadable record.
			detail := fmt.Errorf("archive header %s#%s does not match %s#%s",
				archive.Project, archive.Issue, project, issue)
			gaps = append(gaps, fmt.Errorf("工单归档范围不匹配: %s", Safe(detail)))
			have = false
			archive = issueArchive{}
		} else {
			events = append(events, archive.Events...)
		}
	}
	// The list must agree with the detail view it shares these facts with:
	// Logs orders one issue's merged record by a stable event-time sort,
	// while the files here carry write order. Without the same sort, a
	// retransmitted summary written out of order leaves "last summary per
	// launch" reading the stale copy the list keeps and the newer copy the
	// detail shows. Same stable sort, same unparseable-time placement
	// (zero time, earliest) as Logs' keepNewest.
	sortEvents := func() {
		sort.SliceStable(events, func(a, b int) bool {
			x, _ := time.Parse(time.RFC3339Nano, events[a].Time)
			y, _ := time.Parse(time.RFC3339Nano, events[b].Time)
			return x.Before(y)
		})
	}
	var online []p.Event
	var conflict error
	if err := walkEntries(s.logdir(project, issue), func(e p.Event) {
		if conflict != nil {
			return
		}
		if _, visible := s.projects[e.Project]; !visible {
			return
		}
		if e.Project != project || e.Issue != issue {
			return
		}
		if have {
			if fp, ok := archive.Prints[e.ID]; ok {
				if fp != eventFingerprint(e) {
					conflict = fmt.Errorf("event ID conflict: %s", e.ID)
				}
				return
			}
		}
		online = append(online, e)
	}); err != nil {
		// Drop the partial online pass; the verified archive stays.
		gaps = append(gaps, err)
		sortEvents()
		return events, gaps
	}
	if conflict != nil {
		gaps = append(gaps, conflict)
		sortEvents()
		return events, gaps
	}
	events = append(events, online...)
	sortEvents()
	return events, gaps
}
