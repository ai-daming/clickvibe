package server

import (
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Runtime start projection (issue #832): one issue's provable first start
// and per-round run facts, assembled from records that already exist so the
// issue list, the dependency graph and the team detail view share one
// projection instead of re-deriving their own.
//
// Evidence rules, all inherited from the existing run clock (#677):
//   - A Team round's start is proven only by its archived Team start event
//     (Agent "team", Role "system", Kind "start"). A claim admission, the
//     Runner's own launch record or a queue dispatch stamp never fills a
//     Team round's start — they are not start facts.
//   - A merge-queue verification round has no Team start event: it executes
//     mechanically from its dispatch lease, so the lease's own executing
//     start (runOpenStart) is that round's provable start.
//   - A round's seconds are provable only while its lease still exists
//     (closed segments plus the open segment); once a round settles into
//     decision.RunSeconds the per-round split is not recorded anywhere, so
//     settled rounds show no per-round Seconds instead of a guessed one.
//     The issue total stays decision.RunSeconds — the existing writers.
//   - A missing start is a stated reason, never a fabricated instant and
//     never a zero: unstarted (execution never entered), unproven
//     (execution happened but no start fact survived) or archive-unreadable
//     (the caller's read gaps say the scope could not be scanned).
//
// The caller hands in events already scoped to the project+issue, the
// issue's decision and live lease when available, and the bounded gaps its
// event read produced. This projection only fills FirstStart/StartMissing,
// Runs and Gaps; usage reads, member aggregation and endpoint wiring stay
// downstream.

// projectRuntimeStarts projects one issue's start and run-round facts.
// events must already be scoped to the project+issue (the caller owns the
// read and its gaps); d and l may be nil when the decision or the live
// lease does not exist. now bounds the live lease's open segment. The
// report carries only the start/run/gap fields — the caller merges member
// and usage facts into the same RuntimeReport.
func projectRuntimeStarts(events []p.Event, d *decision, l *lease, gaps []p.LogGap, now time.Time) p.RuntimeReport {
	report := p.RuntimeReport{}

	// One run round per recorded session marker, in first-appearance order.
	// A legacy start event without a session marker forms its own unkeyed
	// round: no surviving fact distinguishes legacy rounds further, so they
	// merge under the empty marker rather than being dropped or guessed.
	type round struct {
		session    string
		start      *p.FirstStart
		startMis   string
		order      int
		executionProven bool
	}
	rounds := []*round{}
	bySession := map[string]*round{}
	addRound := func(session string) *round {
		if r := bySession[session]; r != nil {
			return r
		}
		r := &round{session: session, order: len(rounds)}
		rounds = append(rounds, r)
		bySession[session] = r
		return r
	}

	for _, ev := range events {
		if ev.Agent != "team" || ev.Role != "system" || ev.Kind != "start" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, ev.Time)
		if err != nil || at.IsZero() {
			// The event exists but its time is not a proven instant: the
			// round keeps its start fact class without a usable time.
			r := addRound(ev.Session)
			if r.start == nil {
				r.startMis = p.StartMissingUnproven
				r.executionProven = true
			}
			continue
		}
		r := addRound(ev.Session)
		if r.start == nil {
			r.start = &p.FirstStart{StartedAt: at.UTC(), Kind: p.StartTeam, Session: ev.Session}
			r.startMis = ""
			r.executionProven = true
		}
	}

	// The live lease's round: a team round whose start event may not be in
	// the provided scope yet, or the mechanical queue round that never has
	// one. The lease contributes the round's identity and its per-round
	// seconds — never a Team round's start time.
	liveSession := ""
	liveSeconds := (*int)(nil)
	liveQueue := false
	if l != nil && leaseHasTiming(l) {
		liveSession = p.RunSession(l.Job.Claim)
		secs := leaseRoundSeconds(l, now)
		liveSeconds = &secs
		liveQueue = l.Job.Queue != nil
		r := addRound(liveSession)
		if r.start == nil {
			if liveQueue {
				if start := runOpenStart(l); !start.IsZero() {
					r.start = &p.FirstStart{StartedAt: start.UTC(), Kind: p.StartQueue, Session: liveSession}
				} else {
					r.startMis = p.StartMissingUnproven
				}
			}
			r.executionProven = true
		}
	}

	// Execution happened somewhere in this issue's history when the settled
	// total, the live lease or any provable round says so.
	executed := (d != nil && d.RunSeconds > 0) || (l != nil && leaseHasTiming(l))

	for _, r := range rounds {
		facts := p.RunFacts{Session: r.session}
		if r.start != nil {
			facts.Start = r.start
		} else {
			// A team round whose lease is live but whose start event is not
			// in the provided scope has execution proven by the lease, so
			// it reads as unproven, never unstarted.
			facts.StartMissing = r.startMis
			if facts.StartMissing == "" {
				if r.executionProven || (r.session != "" && r.session == liveSession && l.Started) {
					facts.StartMissing = p.StartMissingUnproven
				} else {
					facts.StartMissing = p.StartMissingUnstarted
				}
			}
		}
		if r.session != "" && r.session == liveSession && liveSeconds != nil {
			facts.Seconds = liveSeconds
		}
		report.Runs = append(report.Runs, facts)
	}
	// A live lease whose session never appeared in the events (no archived
	// event of that round yet) is still a provable round: the queue round
	// proves its start from the dispatch lease, a team round reads unproven
	// because a claim stamp is never a start fact. Either way the lease's
	// own timing stays with the round.
	if liveSession != "" && bySession[liveSession] == nil {
		facts := p.RunFacts{Session: liveSession}
		if liveQueue {
			if start := runOpenStart(l); !start.IsZero() {
				facts.Start = &p.FirstStart{StartedAt: start.UTC(), Kind: p.StartQueue, Session: liveSession}
			} else {
				facts.StartMissing = p.StartMissingUnproven
			}
		} else {
			facts.StartMissing = p.StartMissingUnproven
		}
		if liveSeconds != nil {
			facts.Seconds = liveSeconds
		}
		report.Runs = append(report.Runs, facts)
		executed = true
	}

	// Issue-level first start: the earliest provable round start. Without
	// one, the missing reason states why — an unreadable archive scope
	// outranks the weaker reasons because neither a start nor its absence
	// was scannable.
	var first *p.FirstStart
	for i := range report.Runs {
		if s := report.Runs[i].Start; s != nil && (first == nil || s.StartedAt.Before(first.StartedAt)) {
			first = s
		}
	}
	report.FirstStart = first
	switch {
	case first != nil:
		report.StartMissing = ""
	case len(gaps) > 0:
		report.StartMissing = p.StartMissingArchive
	case executed:
		report.StartMissing = p.StartMissingUnproven
	default:
		report.StartMissing = p.StartMissingUnstarted
	}

	// The caller's read gaps pass through: a partial event read must stay
	// visible even when a start fact was found in the readable part.
	if len(gaps) > 0 {
		report.Gaps = append(report.Gaps, gaps...)
	}
	return report
}
