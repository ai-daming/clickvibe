package server

import (
	"encoding/json"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Runtime start projection (issue #832): one issue's provable first start
// and per-round run facts, assembled from records that already exist so the
// issue list, the dependency graph and the team detail view share one
// projection instead of re-deriving their own.
//
// Evidence rules, all inherited from the existing run clock (#677):
//   - A round's start is proven only by its archived Team start event
//     (Agent "team", Role "system", Kind "start"), taking the earliest
//     valid time when the same run recorded several. A claim admission,
//     the Runner's own launch record or a queue dispatch stamp never fills
//     a round's start — they are not start facts.
//   - The issue-level FirstStart is the earliest Team start, and only while
//     every recorded round before it already has a proven start: when the
//     first round's start time is known to be missing, a re-claim round's
//     start must not masquerade as the first one. A merge-queue round's
//     dispatch-lease start stays a per-round fact in Runs and never fills
//     the issue-level first start.
//   - A round's seconds come from the decision's measured session
//     contribution and any unsettled lease time for that session. Rounds
//     settled before the breakdown was recorded can lack a duration.
//   - A missing start is a stated reason, never a fabricated instant and
//     never a zero: unstarted (execution never entered), unproven
//     (execution happened but no usable start fact survived) or
//     archive-unreadable (the caller's read gaps say the scope could not
//     be scanned). A valid archived CLI launch summary or a non-empty
//     settled-round marker proves execution even at zero recorded seconds
//     — neither ever fills a start instant, and the launch summary's own
//     session stays its round association. When such a launch-only round
//     carries reliable time evidence strictly earlier than a later round's
//     proven Team start, that start stays the later round's own fact and
//     never becomes the issue's first start — the issue reads unproven,
//     never a call-time start.
//
// The caller hands in events already scoped to the project+issue, the
// issue's decision and live lease when available, and the bounded gaps its
// event read produced. This projection only fills FirstStart/StartMissing,
// Runs and Gaps; usage reads, member aggregation and endpoint wiring stay
// downstream.

// cliLaunchSession reports whether one already-scoped event is a valid
// archived CLI launch summary (not a producer spool and not unparseable),
// returning its proven session association and its earliest reliable time
// evidence (started or ended, whichever proves the launch existed first);
// nil when neither is a proven instant. A null body or an empty object is
// no launch fact: without any launch metadata it proves nothing. It reads
// only the event body the caller already supplied — never the archive.
func cliLaunchSession(ev p.Event) (string, *time.Time, bool) {
	if ev.Kind != p.JournalKind || ev.Text == "" {
		return "", nil, false
	}
	var sum p.JournalSummary
	if json.Unmarshal([]byte(ev.Text), &sum) != nil || sum.Kind != "" {
		return "", nil, false
	}
	if sum.Session == "" && sum.Member == "" && sum.Role == "" && sum.Instance == "" &&
		sum.Delegation == 0 && sum.Launch == 0 && sum.Attempt == 0 &&
		sum.CLI == "" && sum.Model == "" && sum.ArgvKey == "" && sum.NativeSource == "" &&
		sum.StartedAt == "" && sum.EndedAt == "" && sum.Outcome == "" && sum.Cause == "" &&
		len(sum.Files) == 0 && len(sum.Gaps) == 0 {
		return "", nil, false
	}
	var proof *time.Time
	for _, raw := range []string{sum.StartedAt, sum.EndedAt} {
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil || at.IsZero() {
			continue
		}
		at = at.UTC()
		if proof == nil || at.Before(*proof) {
			at := at
			proof = &at
		}
	}
	session := sum.Session
	if session == "" {
		session = ev.Session
	}
	return session, proof, true
}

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
	// Every round here is execution-proven by construction: a round exists
	// only because a Team start event, a valid CLI launch summary, the
	// lease or the settlement recorded it.
	type round struct {
		session  string
		start    *p.FirstStart
		startMis string
		// cliProof is a CLI-only round's earliest reliable time evidence:
		// the round provably existed by this instant. It never fills a
		// start — it only proves execution preceded a later round's Team
		// start when this instant lies before that start.
		cliProof   *time.Time
		seconds    *int
		incomplete bool
	}
	rounds := []*round{}
	bySession := map[string]*round{}
	addRound := func(session string) *round {
		if r := bySession[session]; r != nil {
			return r
		}
		r := &round{session: session}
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
			// round keeps its start fact class without a usable time until
			// another event of the same run proves one.
			r := addRound(ev.Session)
			if r.start == nil {
				r.startMis = p.StartMissingUnproven
			}
			continue
		}
		r := addRound(ev.Session)
		// The same run can record several start events (and their archived
		// order need not be chronological): the earliest valid time is that
		// run's first start.
		if r.start == nil {
			r.start = &p.FirstStart{StartedAt: at.UTC(), Kind: p.StartTeam, Session: ev.Session}
			r.startMis = ""
		} else if at.UTC().Before(r.start.StartedAt) {
			r.start.StartedAt = at.UTC()
		}
	}

	// The live lease's round: a team round whose start event may not be in
	// the provided scope yet, or the mechanical queue round that never has
	// one. The lease contributes the round's identity and its per-round
	// seconds — never a Team round's start time.
	if l != nil && leaseHasTiming(l) {
		r := addRound(p.RunSession(l.Job.Claim))
		if r.start == nil && l.Job.Queue != nil {
			// A queue round executes mechanically from its dispatch lease:
			// that lease's executing start is the round's proven start. It
			// stays a per-round fact — the issue-level first start is
			// reserved for a real Team start.
			if start := runOpenStart(l); !start.IsZero() {
				r.start = &p.FirstStart{StartedAt: start.UTC(), Kind: p.StartQueue, Session: p.RunSession(l.Job.Claim)}
			}
		}
	}

	// Archived CLI launch summaries prove execution without supplying a
	// start time. Their proven session association joins the round list
	// after the Team-start/lease rounds, so a launch never changes which
	// proven Team start is the issue's first start.
	for _, ev := range events {
		if session, proof, ok := cliLaunchSession(ev); ok {
			r := addRound(session)
			if r.start == nil && proof != nil && (r.cliProof == nil || proof.Before(*r.cliProof)) {
				r.cliProof = proof
			}
		}
	}

	// Settlement can prove a round even without an archived event (for
	// example, a queue verification). It never supplies a start instant.
	if d != nil {
		recorded := 0
		for _, settled := range d.RunRounds {
			recorded += settled.Seconds
			r := addRound(settled.Session)
			r.incomplete = settled.Incomplete
			report.RunHistoryIncomplete = report.RunHistoryIncomplete || r.incomplete
			if !r.incomplete {
				seconds := settled.Seconds
				r.seconds = &seconds
			}
		}
		report.RunHistoryIncomplete = report.RunHistoryIncomplete || recorded < d.RunSeconds ||
			(d.RunSettled != "" && len(d.RunRounds) == 0)
	}
	if l != nil && leaseHasTiming(l) && (d == nil || d.RunSettled != l.runToken()) {
		r := addRound(p.RunSession(l.Job.Claim))
		if !r.incomplete && (r.seconds != nil || l.RunID == "") {
			seconds := leaseRoundSeconds(l, now)
			if r.seconds != nil {
				seconds += *r.seconds
			}
			r.seconds = &seconds
		}
	}

	// Execution happened somewhere in this issue's history when the settled
	// total or settled-round marker, the live lease, an archived CLI launch
	// or any recorded round says so. A settled round rounded down to zero
	// seconds still proves it ran.
	executed := (d != nil && (d.RunSeconds > 0 || d.RunSettled != "")) ||
		(l != nil && leaseHasTiming(l)) || len(rounds) > 0

	for _, r := range rounds {
		facts := p.RunFacts{Session: r.session, Seconds: r.seconds}
		if r.start != nil {
			facts.Start = r.start
		} else {
			// The round is execution-proven by construction, so a missing
			// start always reads unproven — never unstarted.
			facts.StartMissing = r.startMis
			if facts.StartMissing == "" {
				facts.StartMissing = p.StartMissingUnproven
			}
		}
		report.Runs = append(report.Runs, facts)
	}

	// Issue-level first start: the earliest Team start among the rounds,
	// taken only while every recorded round before it already has a proven
	// start. When the first round's start time is known missing, a re-claim
	// round's start must not masquerade as the issue's first start; the
	// re-claim round keeps its own fact in Runs.
	var first *p.FirstStart
	for _, r := range rounds {
		if r.start == nil {
			// This round's start time is known missing, so no later round's
			// start can be the issue's first start.
			break
		}
		if r.start.Kind != p.StartTeam {
			// A queue round's dispatch start stays a per-round fact; it
			// neither fills nor blocks the issue-level Team start.
			continue
		}
		if first == nil || r.start.StartedAt.Before(first.StartedAt) {
			first = r.start
		}
	}
	// A CLI-only round with reliable time evidence strictly earlier than the
	// earliest Team start proves execution ran before it without a proven
	// start (any one provably earlier call is enough, so the round keeps its
	// earliest evidence): that Team start stays its own round's fact in Runs
	// and can never be the issue's first start — the issue reads unproven,
	// and the call's time never fills the start instant. With the earliest
	// start disqualified, no later one can qualify either.
	if first != nil {
		for _, r := range rounds {
			if r.start == nil && r.cliProof != nil && r.cliProof.Before(first.StartedAt) {
				first = nil
				break
			}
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
