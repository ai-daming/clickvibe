package server

// Tests for the #832 runtime start projection: a real Team start event is
// the only Team start fact, a queue round's start is its dispatch lease,
// a missing start is a stated reason, and the settled totals stay with the
// existing decision/lease writers.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func startFact(id, session, at string) p.Event {
	return p.Event{ID: id, Time: at, Agent: "team", Role: "system", Kind: "start", Text: "branch base", Session: session}
}

func t0(m int) time.Time {
	return time.Date(2026, 7, 14, 14, m, 0, 0, time.UTC)
}

// The issue-clock example: 14:00 start, 14:08 waiting, 14:20 resume — the
// settled 10 minutes stay in decision.RunSeconds and the projection never
// re-derives or duplicates them. The first start is the real 14:00 Team
// start, not a claim or a lease stamp.
func TestProjectStartTeamStartAndSettledClock(t *testing.T) {
	events := []p.Event{startFact("ev-1", "sess-a", t0(0).Format(time.RFC3339Nano))}
	d := &decision{RunSeconds: 600}
	report := projectRuntimeStarts(events, d, nil, nil, t0(22))
	if report.FirstStart == nil || report.FirstStart.Kind != p.StartTeam ||
		!report.FirstStart.StartedAt.Equal(t0(0)) || report.FirstStart.Session != "sess-a" {
		t.Fatalf("first start not the 14:00 team start: %+v", report.FirstStart)
	}
	if report.StartMissing != "" {
		t.Fatalf("proven start marked missing: %q", report.StartMissing)
	}
	if len(report.Runs) != 1 {
		t.Fatalf("rounds: %+v", report.Runs)
	}
	run := report.Runs[0]
	if run.Session != "sess-a" || run.Start == nil || run.StartMissing != "" {
		t.Fatalf("round facts: %+v", run)
	}
	// The per-round split is not recorded once settled: no fabricated
	// seconds, and the total stays the decision's alone.
	if run.Seconds != nil {
		t.Fatalf("settled round invented per-round seconds: %+v", *run.Seconds)
	}
	if d.RunSeconds != 600 {
		t.Fatalf("projection mutated the decision total: %d", d.RunSeconds)
	}
}

func TestRunSecondsLegacyDecisionKeepsUnknownRoundAlongsideMeasuredZero(t *testing.T) {
	var d decision
	if err := json.Unmarshal([]byte(`{"run_seconds":600,"run_settled":"legacy-token"}`), &d); err != nil {
		t.Fatal(err)
	}
	l := &lease{Started: true, RunTracked: true, RunAt: t0(20), Until: t0(25), Job: p.Job{Claim: "new-claim"}}
	if !applyLeaseRun(&d, l, t0(20).Add(500*time.Millisecond)) {
		t.Fatal("new session did not settle")
	}
	events := []p.Event{startFact("legacy", "legacy-session", t0(0).Format(time.RFC3339Nano))}
	report := projectRuntimeStarts(events, &d, l, nil, t0(22))
	if d.RunSeconds != 600 || !report.RunHistoryIncomplete || len(report.Runs) != 2 || report.Runs[0].Seconds != nil ||
		report.Runs[1].Seconds == nil || *report.Runs[1].Seconds != 0 {
		t.Fatalf("legacy and measured zero must stay distinct: total=%d, rounds=%+v", d.RunSeconds, report.Runs)
	}
}

// A live lease contributes the round's per-round seconds (closed segments
// plus the open segment) while the start time still comes only from the
// archived Team start event.
func TestProjectStartLiveLeaseRoundSeconds(t *testing.T) {
	// The archived start event carries the same non-secret session marker
	// the lease's claim derives.
	sess := p.RunSession("claim-a")
	events := []p.Event{startFact("ev-1", sess, t0(0).Format(time.RFC3339Nano))}
	l := &lease{Started: true, RunSeconds: 480, RunAt: t0(20), RunTracked: true,
		Until: t0(120), Job: p.Job{Claim: "claim-a"}}
	report := projectRuntimeStarts(events, &decision{}, l, nil, t0(22))
	if len(report.Runs) != 1 || report.Runs[0].Seconds == nil {
		t.Fatalf("live round lost lease timing: %+v", report.Runs)
	}
	if got := *report.Runs[0].Seconds; got != 600 { // 480 closed + 14:20→14:22 open
		t.Fatalf("round seconds: got %d, want 600", got)
	}
	// A paused round (open Lead question) keeps its closed seconds but has
	// no open segment.
	l.QuestionID = "q1"
	l.RunAt = time.Time{}
	if got := *projectRuntimeStarts(events, &decision{}, l, nil, t0(22)).Runs[0].Seconds; got != 480 {
		t.Fatalf("paused round seconds: got %d, want 480", got)
	}
}

// A team round whose lease is live but whose start event is outside the
// provided event scope stays unproven: the claim stamp is never a start.
func TestProjectStartLiveTeamLeaseWithoutStartEvent(t *testing.T) {
	l := &lease{Started: true, RunAt: t0(5), RunTracked: true, Until: t0(120),
		Job: p.Job{Claim: "claim-a"}}
	report := projectRuntimeStarts(nil, &decision{}, l, nil, t0(22))
	if report.FirstStart != nil {
		t.Fatalf("claim stamp became a start: %+v", report.FirstStart)
	}
	if report.StartMissing != p.StartMissingUnproven {
		t.Fatalf("missing reason: %q", report.StartMissing)
	}
	if len(report.Runs) != 1 || report.Runs[0].StartMissing != p.StartMissingUnproven {
		t.Fatalf("round facts: %+v", report.Runs)
	}
}

// A re-claim starts a new session: two runs in recorded order, the issue's
// first start is the earliest proven start.
func TestProjectStartReclaimRounds(t *testing.T) {
	events := []p.Event{
		startFact("ev-1", "sess-a", t0(0).Format(time.RFC3339Nano)),
		startFact("ev-2", "sess-b", t0(30).Format(time.RFC3339Nano)),
	}
	report := projectRuntimeStarts(events, &decision{RunSeconds: 900}, nil, nil, t0(60))
	if report.FirstStart == nil || report.FirstStart.Session != "sess-a" {
		t.Fatalf("first start: %+v", report.FirstStart)
	}
	if len(report.Runs) != 2 || report.Runs[0].Session != "sess-a" || report.Runs[1].Session != "sess-b" {
		t.Fatalf("rounds: %+v", report.Runs)
	}
	if report.Runs[1].Start == nil || !report.Runs[1].Start.StartedAt.Equal(t0(30)) {
		t.Fatalf("reclaim round start: %+v", report.Runs[1])
	}
	// Duplicate start events of one run collapse to the earliest fact.
	dup := append(events, startFact("ev-3", "sess-a", t0(1).Format(time.RFC3339Nano)))
	report = projectRuntimeStarts(dup, &decision{}, nil, nil, t0(60))
	if len(report.Runs) != 2 || !report.Runs[0].Start.StartedAt.Equal(t0(0)) {
		t.Fatalf("duplicate start not collapsed: %+v", report.Runs)
	}
}

// A merge-queue verification round executes mechanically from its dispatch
// lease: the lease's executing start is the round's proven start. It stays
// a per-round fact in Runs — the issue-level first start is reserved for a
// real Team start, so a queue-only issue has no FirstStart.
func TestProjectStartQueueVerification(t *testing.T) {
	l := &lease{RunAt: t0(3), RunTracked: true, Until: t0(120),
		Job: p.Job{Claim: "claim-q", Queue: &p.QueueVerify{}}}
	report := projectRuntimeStarts(nil, &decision{}, l, nil, t0(5))
	if report.FirstStart != nil || report.StartMissing != p.StartMissingUnproven {
		t.Fatalf("queue dispatch became the issue first start: %+v %+q", report.FirstStart, report.StartMissing)
	}
	if len(report.Runs) != 1 || report.Runs[0].Seconds == nil {
		t.Fatalf("queue round facts: %+v", report)
	}
	q := report.Runs[0].Start
	if q == nil || q.Kind != p.StartQueue || !q.StartedAt.Equal(t0(3)) || q.Session != p.RunSession("claim-q") {
		t.Fatalf("queue round start: %+v", q)
	}
}

// A queue round before a later real Team start: the dispatch start stays
// in Runs, the Team start proves the issue's first start.
func TestProjectStartQueueRoundThenTeamStart(t *testing.T) {
	l := &lease{RunAt: t0(3), RunTracked: true, Until: t0(120),
		Job: p.Job{Claim: "claim-q", Queue: &p.QueueVerify{}}}
	events := []p.Event{startFact("ev-1", "sess-a", t0(10).Format(time.RFC3339Nano))}
	report := projectRuntimeStarts(events, &decision{}, l, nil, t0(22))
	if report.FirstStart == nil || report.FirstStart.Kind != p.StartTeam ||
		!report.FirstStart.StartedAt.Equal(t0(10)) || report.FirstStart.Session != "sess-a" {
		t.Fatalf("first start: %+v", report.FirstStart)
	}
	if len(report.Runs) != 2 || report.Runs[0].Start == nil || report.Runs[0].Start.Kind != p.StartTeam ||
		report.Runs[1].Start == nil || report.Runs[1].Start.Kind != p.StartQueue {
		t.Fatalf("rounds: %+v", report.Runs)
	}
	if report.StartMissing != "" {
		t.Fatalf("proven start marked missing: %q", report.StartMissing)
	}
}

// Claim admission, the Runner's launch record and queue dispatch events are
// never Team start facts, and a legacy start without a session marker still
// proves its start.
func TestProjectStartEvidenceClasses(t *testing.T) {
	events := []p.Event{
		{ID: "ev-c", Time: t0(1).Format(time.RFC3339Nano), Agent: "runner", Role: "system", Kind: "start", Text: "runner up"},
		{ID: "ev-d", Time: t0(2).Format(time.RFC3339Nano), Agent: "server", Role: "system", Kind: "claim", Text: "claimed"},
		startFact("ev-1", "", t0(4).Format(time.RFC3339Nano)),
	}
	report := projectRuntimeStarts(events, &decision{}, nil, nil, t0(60))
	if report.FirstStart == nil || !report.FirstStart.StartedAt.Equal(t0(4)) || report.FirstStart.Session != "" {
		t.Fatalf("non-team event became a start, or legacy start lost: %+v", report.FirstStart)
	}
}

// Missing reasons: nothing executed reads unstarted; executed-but-no-start
// reads unproven; an unreadable scope reads archive-unreadable with the
// gaps carried through, even when a readable part proved a start.
func TestProjectStartMissingReasons(t *testing.T) {
	if r := projectRuntimeStarts(nil, &decision{}, nil, nil, t0(1)); r.StartMissing != p.StartMissingUnstarted || r.FirstStart != nil {
		t.Fatalf("nothing executed: %+v", r)
	}
	if r := projectRuntimeStarts(nil, &decision{RunSeconds: 300}, nil, nil, t0(1)); r.StartMissing != p.StartMissingUnproven {
		t.Fatalf("settled without start: %q", r.StartMissing)
	}
	gaps := []p.LogGap{{Scope: "archive", Reason: "segment unreadable"}}
	r := projectRuntimeStarts(nil, &decision{RunSeconds: 300}, nil, gaps, t0(1))
	if r.StartMissing != p.StartMissingArchive || len(r.Gaps) != 1 || r.Gaps[0].Scope != "archive" {
		t.Fatalf("archive gap: %+v", r)
	}
	// A start proven from the readable part still keeps the gap visible.
	r = projectRuntimeStarts([]p.Event{startFact("ev-1", "s", t0(0).Format(time.RFC3339Nano))},
		&decision{}, nil, gaps, t0(1))
	if r.FirstStart == nil || r.StartMissing != "" || len(r.Gaps) != 1 {
		t.Fatalf("partial read hid the gap: %+v", r)
	}
	// A corrupted start event time proves the class, not the instant —
	// even with no decision or live lease, the recorded Team start event
	// proves execution, so the issue reads unproven, never unstarted.
	broken := startFact("ev-1", "s", "not-a-time")
	r = projectRuntimeStarts([]p.Event{broken}, &decision{RunSeconds: 60}, nil, nil, t0(1))
	if r.FirstStart != nil || r.StartMissing != p.StartMissingUnproven {
		t.Fatalf("corrupt time: %+v %+q", r.FirstStart, r.StartMissing)
	}
	if len(r.Runs) != 1 || r.Runs[0].StartMissing != p.StartMissingUnproven {
		t.Fatalf("corrupt-time round: %+v", r.Runs)
	}
	r = projectRuntimeStarts([]p.Event{broken}, &decision{}, nil, nil, t0(1))
	if r.StartMissing != p.StartMissingUnproven {
		t.Fatalf("corrupt time without decision or lease: %q", r.StartMissing)
	}
}

// When the first round's start time is known missing, a re-claim round's
// proven start must not masquerade as the issue's first start; the
// re-claim round keeps its own start fact in Runs. When both rounds have
// proven starts, the earliest is the first start.
func TestProjectStartFirstRoundMissingTimeKeepsReclaimOutOfFirstStart(t *testing.T) {
	events := []p.Event{
		startFact("ev-1", "sess-a", "not-a-time"),
		startFact("ev-2", "sess-b", t0(30).Format(time.RFC3339Nano)),
	}
	report := projectRuntimeStarts(events, &decision{RunSeconds: 900}, nil, nil, t0(60))
	if report.FirstStart != nil || report.StartMissing != p.StartMissingUnproven {
		t.Fatalf("reclaim start impersonated the first start: %+v %+q", report.FirstStart, report.StartMissing)
	}
	if len(report.Runs) != 2 || report.Runs[0].Start != nil || report.Runs[0].StartMissing != p.StartMissingUnproven ||
		report.Runs[1].Start == nil || !report.Runs[1].Start.StartedAt.Equal(t0(30)) {
		t.Fatalf("reclaim round facts: %+v", report.Runs)
	}

	both := []p.Event{
		startFact("ev-1", "sess-a", t0(0).Format(time.RFC3339Nano)),
		startFact("ev-2", "sess-b", t0(30).Format(time.RFC3339Nano)),
	}
	report = projectRuntimeStarts(both, &decision{}, nil, nil, t0(60))
	if report.FirstStart == nil || report.FirstStart.Session != "sess-a" || report.StartMissing != "" {
		t.Fatalf("first start: %+v %+q", report.FirstStart, report.StartMissing)
	}
}

// Start events of the same run can arrive out of chronological order in
// the archive: the run's start is the earliest valid time, and one broken
// event next to a valid one does not hide the valid instant.
func TestProjectStartSameSessionOutOfOrderTakesEarliest(t *testing.T) {
	events := []p.Event{
		startFact("ev-2", "sess-a", t0(10).Format(time.RFC3339Nano)),
		startFact("ev-1", "sess-a", t0(0).Format(time.RFC3339Nano)),
	}
	report := projectRuntimeStarts(events, &decision{}, nil, nil, t0(60))
	if report.FirstStart == nil || !report.FirstStart.StartedAt.Equal(t0(0)) {
		t.Fatalf("start not earliest of out-of-order events: %+v", report.FirstStart)
	}

	mixed := []p.Event{
		startFact("ev-1", "sess-a", "also-broken"),
		startFact("ev-2", "sess-a", t0(10).Format(time.RFC3339Nano)),
		startFact("ev-3", "sess-a", t0(5).Format(time.RFC3339Nano)),
	}
	report = projectRuntimeStarts(mixed, &decision{}, nil, nil, t0(60))
	if report.FirstStart == nil || !report.FirstStart.StartedAt.Equal(t0(5)) {
		t.Fatalf("broken event hid the valid instant: %+v", report.FirstStart)
	}
}

// The report marshals with the protocol field names and empty facts stay
// omitted, so the next wave's list and detail assembly can embed it as-is.
func TestProjectStartWireShape(t *testing.T) {
	start := t0(0).Format(time.RFC3339Nano)
	r := projectRuntimeStarts([]p.Event{startFact("ev-1", "sess-a", start)}, &decision{}, nil, nil, t0(1))
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"first_start":{`, `"kind":"team-start"`, `"started_at":"`, `"runs":[{`, `"session":"sess-a"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("wire missing %s in %s", want, data)
		}
	}
	empty := projectRuntimeStarts(nil, &decision{}, nil, nil, t0(1))
	data, err = json.Marshal(empty)
	if err != nil {
		t.Fatalf("marshal empty: %v", err)
	}
	if strings.Contains(string(data), "first_start") || strings.Contains(string(data), "runs") {
		t.Fatalf("absent facts leaked: %s", data)
	}
}

// A valid archived CLI launch summary proves execution even without a Team
// start event or any timing: the issue reads unproven, never unstarted, and
// the launch's own session stays a run association without inventing a
// start instant from the call.
func TestProjectStartCliLaunchWithoutStartIsUnproven(t *testing.T) {
	summary := `{"version":1,"session":"sess-launch","member":"w1","role":"worker","launch":1,"attempt":1,"instance":"inst-1","cli":"codex","started_at":"2026-07-14T14:00:00Z","ended_at":"2026-07-14T14:01:00Z"}`
	events := []p.Event{{ID: "journal-1", Agent: "w1", Role: "worker", Kind: p.JournalKind, Text: summary}}
	report := projectRuntimeStarts(events, &decision{}, nil, nil, t0(60))
	if report.FirstStart != nil || report.StartMissing != p.StartMissingUnproven {
		t.Fatalf("CLI launch without start: %+v %q", report.FirstStart, report.StartMissing)
	}
	if len(report.Runs) != 1 || report.Runs[0].Session != "sess-launch" ||
		report.Runs[0].Start != nil || report.Runs[0].StartMissing != p.StartMissingUnproven ||
		report.Runs[0].Seconds != nil {
		t.Fatalf("launch session association lost or start fabricated: %+v", report.Runs)
	}

	// A later real Team start of the same session fills that same round.
	withStart := append(events, startFact("ev-start", "sess-launch", t0(0).Format(time.RFC3339Nano)))
	report = projectRuntimeStarts(withStart, &decision{}, nil, nil, t0(60))
	if len(report.Runs) != 1 || report.Runs[0].Start == nil ||
		!report.Runs[0].Start.StartedAt.Equal(t0(0)) || report.StartMissing != "" {
		t.Fatalf("Team start did not fill the launch round: %+v %q", report.Runs, report.StartMissing)
	}

	// A producer spool or an unparseable body is not a CLI launch fact.
	for _, ev := range []p.Event{
		{ID: "journal-tool", Kind: p.JournalKind, Text: `{"version":1,"kind":"tool","session":"sess-tool"}`},
		{ID: "journal-bad", Kind: p.JournalKind, Text: `{`},
	} {
		report = projectRuntimeStarts([]p.Event{ev}, &decision{}, nil, nil, t0(60))
		if report.FirstStart != nil || report.StartMissing != p.StartMissingUnstarted || len(report.Runs) != 0 {
			t.Fatalf("non-launch journal %s read as execution: %+v", ev.ID, report)
		}
	}
}

// A settled round marker proves execution even when its recorded seconds
// rounded down to zero; it never becomes a start or a session marker.
func TestProjectStartSettledZeroSecondIsUnproven(t *testing.T) {
	report := projectRuntimeStarts(nil, &decision{RunSettled: "claim-round-token"}, nil, nil, t0(60))
	if report.FirstStart != nil || report.StartMissing != p.StartMissingUnproven {
		t.Fatalf("settled zero-second round read as unstarted: %+v %q", report.FirstStart, report.StartMissing)
	}
	if len(report.Runs) != 0 {
		t.Fatalf("settled token leaked as a run association: %+v", report.Runs)
	}
}

// A CLI-only round with reliable time evidence strictly earlier than a
// later re-claim's Team start proves execution ran before it: that Team
// start stays its own round's fact and can never be the issue's first
// start — the issue reads unproven, and the call's time never fills a
// start instant. Evidence after the start, or no reliable evidence at all,
// leaves the proven Team start the issue's first start.
func TestProjectStartEarlierCliLaunchKeepsReclaimOutOfFirstStart(t *testing.T) {
	cli := func(id, text string) p.Event {
		return p.Event{ID: id, Agent: "w1", Role: "worker", Kind: p.JournalKind, Text: text}
	}
	start := startFact("ev-b", "sess-b", t0(20).Format(time.RFC3339Nano))

	// The A-round launch provably ended at 14:00, before B's 14:20 start.
	ended := `{"version":1,"session":"sess-a","member":"w1","role":"worker","launch":1,"attempt":1,"instance":"inst-1","cli":"codex","started_at":"2026-07-14T13:58:00Z","ended_at":"2026-07-14T14:00:00Z"}`
	report := projectRuntimeStarts([]p.Event{cli("journal-a", ended), start}, &decision{}, nil, nil, t0(60))
	if report.FirstStart != nil || report.StartMissing != p.StartMissingUnproven {
		t.Fatalf("reclaim start impersonated the first start past earlier CLI calls: %+v %q", report.FirstStart, report.StartMissing)
	}
	if len(report.Runs) != 2 {
		t.Fatalf("rounds: %+v", report.Runs)
	}
	bySess := map[string]p.RunFacts{report.Runs[0].Session: report.Runs[0], report.Runs[1].Session: report.Runs[1]}
	if a := bySess["sess-a"]; a.Start != nil || a.StartMissing != p.StartMissingUnproven {
		t.Fatalf("CLI-only round grew a start: %+v", a)
	}
	if b := bySess["sess-b"]; b.Start == nil || !b.Start.StartedAt.Equal(t0(20)) || b.Start.Kind != p.StartTeam {
		t.Fatalf("B round lost its own proven start: %+v", b)
	}

	// A started time alone also proves the call existed before B's start,
	// even when no ended time was recorded.
	startedOnly := `{"version":1,"session":"sess-a","member":"w1","role":"worker","launch":1,"attempt":1,"instance":"inst-1","cli":"codex","started_at":"2026-07-14T14:10:00Z"}`
	report = projectRuntimeStarts([]p.Event{cli("journal-a", startedOnly), start}, &decision{}, nil, nil, t0(60))
	if report.FirstStart != nil || report.StartMissing != p.StartMissingUnproven {
		t.Fatalf("earlier started call did not block the reclaim start: %+v %q", report.FirstStart, report.StartMissing)
	}
	// When a call began before B but ended after it, the started instant
	// is still reliable evidence that execution preceded B's start.
	crossing := `{"version":1,"session":"sess-a","member":"w1","role":"worker","launch":1,"attempt":1,"instance":"inst-1","cli":"codex","started_at":"2026-07-14T14:10:00Z","ended_at":"2026-07-14T14:30:00Z"}`
	report = projectRuntimeStarts([]p.Event{cli("journal-a", crossing), start}, &decision{}, nil, nil, t0(60))
	if report.FirstStart != nil || report.StartMissing != p.StartMissingUnproven {
		t.Fatalf("earlier crossing call did not block the reclaim start: %+v %q", report.FirstStart, report.StartMissing)
	}
	// A launch whose only reliable instants lie after B's start does not
	// disqualify it.
	after := `{"version":1,"session":"sess-a","member":"w1","role":"worker","launch":1,"attempt":1,"instance":"inst-1","cli":"codex","started_at":"2026-07-14T14:25:00Z","ended_at":"2026-07-14T14:30:00Z"}`
	report = projectRuntimeStarts([]p.Event{cli("journal-a", after), start}, &decision{}, nil, nil, t0(60))
	if report.FirstStart == nil || !report.FirstStart.StartedAt.Equal(t0(20)) || report.StartMissing != "" {
		t.Fatalf("later launch stripped the proven first start: %+v %q", report.FirstStart, report.StartMissing)
	}
	// Unparseable evidence is not reliable evidence.
	broken := `{"version":1,"session":"sess-a","member":"w1","role":"worker","launch":1,"attempt":1,"instance":"inst-1","cli":"codex","ended_at":"nope"}`
	report = projectRuntimeStarts([]p.Event{cli("journal-a", broken), start}, &decision{}, nil, nil, t0(60))
	if report.FirstStart == nil || !report.FirstStart.StartedAt.Equal(t0(20)) || report.StartMissing != "" {
		t.Fatalf("unreliable evidence stripped the proven first start: %+v %q", report.FirstStart, report.StartMissing)
	}
}

// A null body or an empty object is no CLI launch fact: it proves no
// execution and associates no round.
func TestProjectStartEmptyJournalIsNotALaunch(t *testing.T) {
	start := startFact("ev-b", "sess-b", t0(20).Format(time.RFC3339Nano))
	for _, text := range []string{`null`, `{}`, `{"version":1}`} {
		ev := p.Event{ID: "journal-empty", Session: "sess-ambient", Agent: "w1", Role: "worker", Kind: p.JournalKind, Text: text}
		report := projectRuntimeStarts([]p.Event{ev}, &decision{}, nil, nil, t0(60))
		if report.FirstStart != nil || report.StartMissing != p.StartMissingUnstarted || len(report.Runs) != 0 {
			t.Fatalf("empty journal %q read as a launch: %+v", text, report)
		}
		// Beside a proven Team start an empty body neither adds a round
		// nor disqualifies that start.
		report = projectRuntimeStarts([]p.Event{ev, start}, &decision{}, nil, nil, t0(60))
		if report.FirstStart == nil || !report.FirstStart.StartedAt.Equal(t0(20)) ||
			report.StartMissing != "" || len(report.Runs) != 1 {
			t.Fatalf("empty journal %q disturbed a proven start: %+v", text, report)
		}
	}
}
