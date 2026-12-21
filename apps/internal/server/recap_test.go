package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// recapAt records one team event at a fixed clock, the way a Team would —
// the recorded time is kept exactly as given.
func recapAt(t *testing.T, s *Server, claim string, at time.Time, e p.Event) {
	t.Helper()
	e.Time = at.UTC().Format(time.RFC3339Nano)
	if err := s.Log(t.Context(), claim, e); err != nil {
		t.Fatal(err)
	}
}

// recapWant is one expected recap: every metric position with nil = the
// null-unknown the display must carry.
type recapWant struct {
	lead, worker, reviewer                       *int
	rounds, watchdogs, rotations, breaks, drifts *int
}

func checkRecap(t *testing.T, got recapReport, want recapWant) {
	t.Helper()
	ms := func(got, want *int, role string) {
		if (got == nil) != (want == nil) || (got != nil && want != nil && *got != *want) {
			t.Fatalf("phase_ms.%s: got %s want %s", role, showInt(got), showInt(want))
		}
	}
	ms(got.PhaseMS.Lead, want.lead, "lead")
	ms(got.PhaseMS.Worker, want.worker, "worker")
	ms(got.PhaseMS.Reviewer, want.reviewer, "reviewer")
	count := func(got, want *int, name string) {
		if (got == nil) != (want == nil) || (got != nil && want != nil && *got != *want) {
			t.Fatalf("%s: got %s want %s", name, showInt(got), showInt(want))
		}
	}
	count(got.ModelRounds, want.rounds, "model_rounds")
	count(got.WatchdogTerminations, want.watchdogs, "watchdog_terminations")
	count(got.ContextRotations, want.rotations, "context_rotations")
	count(got.CircuitBreaks, want.breaks, "circuit_breaks")
	count(got.QueueDrifts, want.drifts, "queue_drifts")
}

func showInt(v *int) string {
	if v == nil {
		return "null"
	}
	return fmt.Sprintf("%d", *v)
}

// recapEvents walks one recorded model round per role — the worker's
// oversized payload split into two input and two output chunks counts as
// exactly one round — plus one dangling lead invocation whose output was
// never recorded, one output with no open input, and a broken-clock event.
func recapEvents(t *testing.T, s *Server, claim string) {
	t.Helper()
	session := p.RunSession(claim)
	t0 := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	recapAt(t, s, claim, t0, p.Event{ID: "mi1", Agent: "lead", Role: "lead", Kind: "model_in", Session: session})
	recapAt(t, s, claim, t0.Add(2*time.Second), p.Event{ID: "mo1", Agent: "lead", Role: "lead", Kind: "model_out", Session: session})
	recapAt(t, s, claim, t0.Add(10*time.Second), p.Event{ID: "mi2", Agent: "dev", Role: "worker", Kind: "model_in", To: "part 1/2", Session: session})
	recapAt(t, s, claim, t0.Add(10*time.Second).Add(time.Millisecond), p.Event{ID: "mi3", Agent: "dev", Role: "worker", Kind: "model_in", To: "part 2/2", Session: session})
	recapAt(t, s, claim, t0.Add(10*time.Second).Add(2*time.Millisecond), p.Event{ID: "mo2", Agent: "dev", Role: "worker", Kind: "model_out", To: "part 1/2", Session: session})
	recapAt(t, s, claim, t0.Add(13*time.Second), p.Event{ID: "mo3", Agent: "dev", Role: "worker", Kind: "model_out", To: "part 2/2", Session: session})
	recapAt(t, s, claim, t0.Add(20*time.Second), p.Event{ID: "mi4", Agent: "review", Role: "reviewer", Kind: "model_in", Session: session})
	recapAt(t, s, claim, t0.Add(20*time.Second).Add(500*time.Millisecond), p.Event{ID: "mo4", Agent: "review", Role: "reviewer", Kind: "model_out", Session: session})
	recapAt(t, s, claim, t0.Add(30*time.Second), p.Event{ID: "mi5", Agent: "lead", Role: "lead", Kind: "model_in", Session: session})   // never answered
	recapAt(t, s, claim, t0.Add(31*time.Second), p.Event{ID: "mo5", Agent: "dev", Role: "worker", Kind: "model_out", Session: session}) // no open input
	recapAt(t, s, claim, t0.Add(40*time.Second), p.Event{ID: "note1", Agent: "dev", Role: "worker", Kind: "note", Text: "context rotated", Session: session})
}

// TestRecapPhaseAndGuardrails: the recap derives phase durations from
// actually paired model events per role — multi-part chunks are one round,
// a dangling input or an unpaired output measures nothing — and counts the
// explicit guardrail event kinds only; a rotation note never becomes a
// rotation. All six metric keys stay in the JSON, null when unknown.
func TestRecapPhaseAndGuardrails(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	session := p.RunSession(j.Claim)
	recapEvents(t, s, j.Claim)
	t0 := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	recapAt(t, s, j.Claim, t0.Add(50*time.Second), p.Event{ID: "h1", Agent: "team", Role: "system", Kind: "halt", Session: session})
	recapAt(t, s, j.Claim, t0.Add(51*time.Second), p.Event{ID: "w1", Agent: "team", Role: "system", Kind: "watchdog", Session: session})
	recapAt(t, s, j.Claim, t0.Add(52*time.Second), p.Event{ID: "cr1", Agent: "dev", Role: "worker", Kind: "context_rotation", Session: session})

	w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
	if w.Code != 200 {
		t.Fatalf("collaboration: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	three := 3000
	two := 2000
	half := 500
	four := 4
	one := 1
	checkRecap(t, rep.Recap, recapWant{
		lead: &two, worker: &three, reviewer: &half,
		rounds: &four, watchdogs: &one, rotations: &one, breaks: &one,
		drifts: nil, // the recorded decision carries no drift state
	})
	body := w.Body.String()
	for _, key := range []string{
		`"phase_ms":{"lead":2000,"worker":3000,"reviewer":500}`,
		`"model_rounds":4`, `"watchdog_terminations":1`,
		`"context_rotations":1`, `"circuit_breaks":1`, `"queue_drifts":null`,
	} {
		if !strings.Contains(body, key) {
			t.Fatalf("recap JSON must carry %s:\n%s", key, body)
		}
	}
}

// TestRecapHaltKindsOnly: the guardrail counters read exactly their
// recorded kinds — a halt event counts even without a run marker, and a
// note that merely says "context rotated" never counts as a rotation.
func TestRecapHaltKindsOnly(t *testing.T) {
	t.Parallel()
	es := []p.Event{
		{ID: "h1", Agent: "team", Role: "system", Kind: "halt"},
		{ID: "h2", Agent: "team", Role: "system", Kind: "halt", Session: "run-b"},
		{ID: "w1", Agent: "team", Role: "system", Kind: "watchdog"},
		{ID: "n1", Agent: "dev", Role: "worker", Kind: "note", Text: "context rotated"},
		{ID: "n2", Agent: "dev", Role: "worker", Kind: "note", Text: "watchdog killed the session"},
	}
	got := projectRecap(es, 0)
	two, one := 2, 1
	checkRecap(t, got, recapWant{watchdogs: &one, breaks: &two})
}

// TestRecapGuardrailZeroNeedsNewRunner: the three guardrail counters read
// 0 only when the archive proves a features-capable runner wrote it — a
// start event with Agent=runner, Role=runner and the non-empty run
// marker. An old trail stays unknown (its own start has a session too,
// and proves nothing), and a new start beside an old trail stays unknown:
// no trigger events in a mixed archive are never a guessed zero. Positive
// counts come only from the explicit kinds, wherever recorded.
func TestRecapGuardrailZeroNeedsNewRunner(t *testing.T) {
	t.Parallel()
	newStart := p.Event{ID: "s", Agent: "runner", Role: "runner", Kind: "start", Session: "run-n"}
	oldStart := p.Event{ID: "t", Agent: "team", Role: "system", Kind: "start", Session: "run-o"}
	zero := 0
	// a runner with the features ran alone: every counter is a real zero
	checkRecap(t, projectRecap([]p.Event{newStart}, 0),
		recapWant{watchdogs: &zero, rotations: &zero, breaks: &zero})
	// A live run records a Team start as well as the Runner start.
	teamStart := oldStart
	teamStart.Session = newStart.Session
	checkRecap(t, projectRecap([]p.Event{newStart, teamStart}, 0),
		recapWant{watchdogs: &zero, rotations: &zero, breaks: &zero})
	// an old trail: all three stay unknown
	checkRecap(t, projectRecap([]p.Event{oldStart}, 0), recapWant{})
	// old and new mixed, no triggers: still unknown
	checkRecap(t, projectRecap([]p.Event{oldStart, newStart}, 0), recapWant{})
	// no start at all: unknown
	checkRecap(t, projectRecap(nil, 0), recapWant{})
	// positives count wherever recorded, whatever wrote the archive
	one := 1
	got := projectRecap([]p.Event{
		{ID: "w", Agent: "team", Role: "system", Kind: "watchdog"},
		newStart,
	}, 0)
	checkRecap(t, got, recapWant{watchdogs: &one, rotations: &zero, breaks: &zero})
}

// TestRecapModelGuards: a member-less invocation still counts its round
// but measures nothing; a corrupted part marker skips its segment
// entirely; an in/out role mismatch never fabricates a duration.
func TestRecapModelGuards(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	rfc := func(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }
	es := []p.Event{
		// member-less in/out pair, same session: one round, no duration
		{ID: "a", Time: rfc(t0), Role: "worker", Kind: "model_in", Session: "run-a"},
		{ID: "b", Time: rfc(t0.Add(time.Second)), Role: "worker", Kind: "model_out", Session: "run-a"},
		// corrupted part markers: both segments are skipped outright
		{ID: "c", Time: rfc(t0.Add(10 * time.Second)), Agent: "x", Kind: "model_in", To: "part x/y", Session: "run-a"},
		{ID: "d", Time: rfc(t0.Add(11 * time.Second)), Agent: "x", Kind: "model_out", To: "1/2", Session: "run-a"},
		// in/out role mismatch for the same member: never a duration
		{ID: "e", Time: rfc(t0.Add(20 * time.Second)), Agent: "x", Role: "worker", Kind: "model_in", Session: "run-a"},
		{ID: "f", Time: rfc(t0.Add(21 * time.Second)), Agent: "x", Role: "lead", Kind: "model_out", Session: "run-a"},
		// one real worker pair keeps the bucket measurable
		{ID: "g", Time: rfc(t0.Add(30 * time.Second)), Agent: "x", Role: "worker", Kind: "model_in", Session: "run-a"},
		{ID: "h", Time: rfc(t0.Add(31 * time.Second)), Agent: "x", Role: "worker", Kind: "model_out", Session: "run-a"},
	}
	got := projectRecap(es, 0)
	// rounds: a (member-less), e and g — the corrupted c records none.
	three, thousand := 3, 1000
	checkRecap(t, got, recapWant{worker: &thousand, rounds: &three})
}

// TestRecapPairingGuards: pairings never cross members or runs — a output
// of another member or another run closes nothing — and events with a
// broken clock or without the run marker stay unknown instead of being
// guessed into a duration. (The fixture's unmarked pair e/f also carries
// no member, so it measures nothing either way.)
func TestRecapPairingGuards(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	rfc := func(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }
	es := []p.Event{
		// input of run-a/member-x, output of run-a/member-y: no pairing
		{ID: "a", Time: rfc(t0), Agent: "x", Role: "worker", Kind: "model_in", Session: "run-a"},
		{ID: "b", Time: rfc(t0.Add(time.Second)), Agent: "y", Role: "worker", Kind: "model_out", Session: "run-a"},
		// input of run-a, output of run-b for the same member: no pairing
		{ID: "c", Time: rfc(t0.Add(10 * time.Second)), Agent: "x", Role: "worker", Kind: "model_in", Session: "run-a"},
		{ID: "d", Time: rfc(t0.Add(11 * time.Second)), Agent: "x", Role: "worker", Kind: "model_out", Session: "run-b"},
		// unmarked pair: recorded by an old runner, unknowable
		{ID: "e", Time: rfc(t0.Add(20 * time.Second)), Agent: "x", Role: "worker", Kind: "model_in"},
		{ID: "f", Time: rfc(t0.Add(21 * time.Second)), Agent: "x", Role: "worker", Kind: "model_out"},
		// broken clock: unmeasurable, and it must not crash the derivation
		{ID: "g", Time: "not-a-time", Agent: "x", Role: "worker", Kind: "model_in", Session: "run-a"},
		// one real lead pair keeps the lead bucket alive
		{ID: "h", Time: rfc(t0.Add(30 * time.Second)), Agent: "lead", Role: "lead", Kind: "model_in", Session: "run-a"},
		{ID: "i", Time: rfc(t0.Add(31 * time.Second)), Agent: "lead", Role: "lead", Kind: "model_out", Session: "run-a"},
	}
	got := projectRecap(es, 0)
	// rounds: a and c open, e is unmarked (skipped), g has a broken clock
	// (skipped), h opens — exactly three rounds. The one real lead pair
	// measures 1000 ms into the lead bucket; everything else stays unknown.
	three, thousand := 3, 1000
	checkRecap(t, got, recapWant{lead: &thousand, rounds: &three})
}

// TestRecapLegacyArchiveUnknown: an archive from before the run markers
// and the guardrail kinds reports every metric as unknown — the keys stay
// in the JSON, carrying null, never an invented zero.
func TestRecapLegacyArchiveUnknown(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	t0 := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	recapAt(t, s, j.Claim, t0, p.Event{ID: "old-in", Agent: "dev", Role: "worker", Kind: "model_in"}) // no session marker
	recapAt(t, s, j.Claim, t0.Add(3*time.Second), p.Event{ID: "old-out", Agent: "dev", Role: "worker", Kind: "model_out"})
	recapAt(t, s, j.Claim, t0.Add(4*time.Second), p.Event{ID: "old-cmd", Agent: "dev", Role: "worker", Kind: "command"})

	w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
	if w.Code != 200 {
		t.Fatalf("collaboration: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	checkRecap(t, rep.Recap, recapWant{})
	body := w.Body.String()
	for _, key := range []string{
		`"phase_ms":{"lead":null,"worker":null,"reviewer":null}`,
		`"model_rounds":null`, `"watchdog_terminations":null`,
		`"context_rotations":null`, `"circuit_breaks":null`, `"queue_drifts":null`,
	} {
		if !strings.Contains(body, key) {
			t.Fatalf("legacy recap must stay unknown in %s:\n%s", key, body)
		}
	}
}

// TestRecapDriftsOnlyPositive: the recap reads the decision record's
// queue failure count back exactly — a positive count is known, zero and a
// negative stay unknown, never a fabricated number.
func TestRecapDriftsOnlyPositive(t *testing.T) {
	t.Parallel()
	for n := 1; n <= maxQueueDrifts; n++ {
		if got := projectRecap(nil, n).QueueDrifts; got == nil || *got != n {
			t.Fatalf("expected %d consecutive queue failures, got %v", n, got)
		}
	}
	if got := projectRecap(nil, 0).QueueDrifts; got != nil {
		t.Fatalf("zero queue failures must stay unknown, got %v", *got)
	}
	if got := projectRecap(nil, -1).QueueDrifts; got != nil {
		t.Fatalf("a negative queue failure count must stay unknown, got %v", *got)
	}
}

// TestRecapCompactedZeroUnknown: a compacted-phase source cannot prove a
// zero guardrail count — the old 210-day compaction stripped exactly the
// watchdog, context_rotation and halt kinds, so their absence there is a
// lost measurement. Even with a features-capable runner start, a trail
// that includes compacted records shows unknown, never a guessed zero;
// positive counts stay real, and a fully retained (compressed or online)
// trail still reads a confirmed zero. A compacted cycle reopened with a
// new online cycle stays unconfirmed for zero because one stripped cycle
// is enough to lose a trigger, while a trigger observed anywhere counts.
func TestRecapCompactedZeroUnknown(t *testing.T) {
	t.Parallel()
	compacted := func(e p.Event) p.Event {
		e.ArchivePhase = "compacted"
		return e
	}
	start := compacted(p.Event{ID: "s", Agent: "runner", Role: "runner", Kind: "start", Session: "run-a"})
	zero, one, nilInt := 0, 1, (*int)(nil)

	// compacted trail, runner proven, no triggers: unknown, never zero
	checkRecap(t, projectRecap([]p.Event{start}, 0),
		recapWant{watchdogs: nilInt, rotations: nilInt, breaks: nilInt})
	// positive trigger inside the compacted trail still counts
	watch := compacted(p.Event{ID: "w", Agent: "team", Role: "system", Kind: "watchdog", Session: "run-a"})
	checkRecap(t, projectRecap([]p.Event{start, watch}, 0),
		recapWant{watchdogs: &one, rotations: nilInt, breaks: nilInt})
	// a fully retained trail (online/compressed phase) confirms the zero
	retained := p.Event{ID: "s2", Agent: "runner", Role: "runner", Kind: "start", Session: "run-b"}
	checkRecap(t, projectRecap([]p.Event{retained}, 0),
		recapWant{watchdogs: &zero, rotations: &zero, breaks: &zero})
	// compacted cycle reopened with a new retained cycle, no triggers:
	// the stripped cycle could have lost one, so zero stays unconfirmed
	checkRecap(t, projectRecap([]p.Event{start, retained}, 0),
		recapWant{watchdogs: nilInt, rotations: nilInt, breaks: nilInt})
	// a trigger observed anywhere in the mixed trail counts once
	checkRecap(t, projectRecap([]p.Event{start, retained, watch}, 0),
		recapWant{watchdogs: &one, rotations: nilInt, breaks: nilInt})
}
