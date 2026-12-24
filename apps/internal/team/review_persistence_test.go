package team

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// recordingDisabled hides the review recorder and history reader behind the
// plain Sink interface, the way an older or incomplete sink behaves.
type recordingDisabled struct {
	p.Sink
}

// scriptedReviewSink is a simulated Server with authoritative review history
// and a scripted first write/read failure. It records exactly what the Server
// committed, so the Team's reconciliation is checked against real facts.
type scriptedReviewSink struct {
	*memSink
	mu           sync.Mutex
	attempts     int
	failFirst    bool
	appendBefore bool // the first write commits before its response is lost
	readFails    int
}

func (s *scriptedReviewSink) RecordReview(ctx context.Context, r p.Review) error {
	s.mu.Lock()
	s.attempts++
	first := s.attempts == 1 && s.failFirst
	appendBefore := s.appendBefore
	s.mu.Unlock()
	if first {
		if appendBefore {
			if err := s.memSink.RecordReview(ctx, r); err != nil {
				return err
			}
		}
		return errors.New("response lost after dispatch")
	}
	return s.memSink.RecordReview(ctx, r)
}

func (s *scriptedReviewSink) ReviewRounds(ctx context.Context) ([]p.Review, error) {
	s.mu.Lock()
	if s.readFails > 0 {
		s.readFails--
		s.mu.Unlock()
		return nil, errors.New("review history unavailable")
	}
	s.mu.Unlock()
	return s.memSink.ReviewRounds(ctx)
}

func (s *scriptedReviewSink) recorded() []p.Review {
	s.memSink.mu.Lock()
	defer s.memSink.mu.Unlock()
	return append([]p.Review(nil), s.memSink.reviewRounds...)
}

func (s *scriptedReviewSink) writes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts
}

// TestMissingReviewRecorderFailsClosed: formal review recording has no
// switch. A sink without ReviewRecorder cannot report a round as written, and
// the Team never marks an unconfirmed round recorded, publishes, or skips to
// a later round.
func TestMissingReviewRecorderFailsClosed(t *testing.T) {
	for _, r := range []p.Review{
		{Round: 1, Decision: p.DecisionInvite, Message: "brief",
			Head: "cand", Base: "base", Digest: "digest",
			Assignments: []p.ReviewAssignment{{Member: "r1", Reviewer: "builtin", Guidance: "g1"}}},
		{Round: 1, Decision: "approve", Message: "ok", Head: "cand", Base: "base", Digest: "digest",
			Reviewer: "builtin", Guidance: "g1"},
		{Round: 1, Decision: "changes", Message: "fix", Head: "cand", Base: "base", Digest: "digest",
			Reviewer: "builtin", Guidance: "g1"},
		{Round: 1, Decision: "wait", Message: "need log", Head: "cand", Base: "base", Digest: "digest",
			Reviewer: "builtin", Guidance: "g1"},
		{Round: 1, Decision: p.DecisionReset, Message: "systemic rework", Member: "lead",
			Head: "cand", Base: "base", Digest: "digest",
			Findings: []p.Finding{{ID: "F1", Severity: p.SeverityReset, Title: "same rule fails"}}},
	} {
		inner := &memSink{}
		tm := &team{sink: recordingDisabled{Sink: inner}, inbox: map[string][]msg{}}
		recovered, err := tm.persistRoundConfirmed(context.Background(), r)
		if err == nil || recovered {
			t.Fatalf("%s %s: missing recorder must fail closed, got recovered=%v err=%v", r.Decision, r.Message, recovered, err)
		}
		if reviewErrorOutcomeUnknown(err) {
			t.Fatalf("%s: missing recorder is known not written, not unknown: %v", r.Decision, err)
		}
		if !strings.Contains(err.Error(), "no review recorder") || !strings.Contains(err.Error(), fmt.Sprintf("round %d", r.Round)) {
			t.Fatalf("%s: diagnostic must name the capability and round: %v", r.Decision, err)
		}
		if len(tm.roundsSnapshot()) != 0 || len(inner.reviewRounds) != 0 {
			t.Fatalf("%s: an unwritten round entered local or Server history", r.Decision)
		}
	}

	t.Run("approval without recorder never publishes or counts", func(t *testing.T) {
		repo, bin, dir := parallelFixture(t)
		j := baseJob(repo)
		j.Base = headSHA(t, repo)
		j.Branch = "clickvibe/no-recorder-approval"
		lead := fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
			`{"name":"cv_review","arguments":{}}`,
			`{"name":"cv_needs_input","arguments":{"summary":"stop here"}}`,
		})
		worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
			`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		})
		review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
			`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		})
		inner := &memSink{repo: repo}
		r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, recordingDisabled{Sink: inner})
		assertAsked(t, inner, r, err, "stop here")
		if hasPublish(inner) {
			t.Fatal("an approval that was never recorded must not publish")
		}
		if !inner.hasEvent("note", "could not be recorded") || !inner.hasEvent("note", "no review recorder") {
			t.Fatalf("the missing recorder gap must reach the lead: %v", inner.kinds())
		}
		if inner.hasEvent("decision", "approve: ok") {
			t.Fatalf("an unpersisted conclusion must not be logged as a recorded decision: %v", inner.kinds())
		}
		if len(inner.reviewRounds) != 0 {
			t.Fatalf("nothing may be recorded: %+v", inner.reviewRounds)
		}
	})

	t.Run("invitation without recorder starts no session", func(t *testing.T) {
		repo, bin, dir := parallelFixture(t)
		j := baseJob(repo)
		j.Base = headSHA(t, repo)
		j.Digest = "no-recorder-invite-digest"
		j.Branch = "clickvibe/no-recorder-invite"
		lead := fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
			`{"name":"cv_review","arguments":{"reviewers":[{"id":"r1"}],"summary":"invite"}}`,
			`{"name":"cv_needs_input","arguments":{"summary":"stop here"}}`,
		})
		worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
			`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		})
		reviewer := fakeModelIn(t, bin, "r1", "", []string{
			`{"name":"cv_approve","arguments":{"summary":"must not run"}}`,
		})
		inner := &memSink{repo: repo}
		r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, recordingDisabled{Sink: inner})
		if err == nil || errors.Is(err, context.Canceled) {
			assertAsked(t, inner, r, err, "stop here")
			if !inner.hasEvent("note", "could not be recorded") || !inner.hasEvent("tool_error", "no review recorder") {
				t.Fatalf("the invitation failure must reach the lead: %v", inner.kinds())
			}
		} else if !strings.Contains(err.Error(), "invitation of the review roster") || !strings.Contains(err.Error(), "no review recorder") {
			t.Fatalf("an invitation that cannot be recorded must fail the review with its round and cause: %v", err)
		}
		if n := modelTurns(inner, "r1"); n != 0 {
			t.Fatalf("no invited session may start before the invitation is recorded: %d sessions", n)
		}
		if len(inner.reviewRounds) != 0 || hasPublish(inner) {
			t.Fatal("nothing may be recorded or published without the invitation")
		}
	})
}

// TestUnknownReviewWriteOutcomeReconcilesWithServerFacts: a failed record
// write is checked against the Server's authoritative history before any
// retry. A committed write whose response was lost is adopted once, a missing
// write is re-submitted only after confirming its absence and next round
// order, and a recoverable accepted approval still publishes once without
// duplicating or dropping the record.
func TestUnknownReviewWriteOutcomeReconcilesWithServerFacts(t *testing.T) {
	for _, tc := range []struct {
		name         string
		appendBefore bool
		readFails    int
		wantAttempts int
	}{
		{"response lost after commit adopts the recorded round", true, 0, 1},
		{"write failed before commit retries the exact round once", false, 0, 2},
		{"recovered pending approval publishes after the first read fails", true, 1, 1},
		{"failed write recovered after an unavailable read is re-submitted once", false, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, bin, dir := parallelFixture(t)
			j := baseJob(repo)
			j.Base = headSHA(t, repo)
			j.Branch = "clickvibe/review-recover"
			lead := fakeModelIn(t, bin, "lead", "", []string{
				`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
				`{"name":"cv_review","arguments":{}}`,
				`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
			})
			worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
				`{"name":"cv_done","arguments":{"summary":"did it"}}`,
			})
			review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
				`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
			})
			sink := &scriptedReviewSink{
				memSink:      &memSink{repo: repo},
				failFirst:    true,
				appendBefore: tc.appendBefore,
				readFails:    tc.readFails,
			}
			r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
			if err != nil || r.Status != "ready" || r.Head == "" {
				t.Fatalf("the recovered approval must publish: r=%+v err=%v kinds=%v", r, err, sink.kinds())
			}
			rec := sink.recorded()
			if len(rec) != 1 || rec[0].Round != 1 || rec[0].Decision != "approve" || !sameReview(rec[0], r.Review) {
				t.Fatalf("exactly the accepted approval is recorded once and delivers: %+v result=%+v", rec, r.Review)
			}
			if got := sink.writes(); got != tc.wantAttempts {
				t.Fatalf("record attempts: got %d want %d (check facts before retrying, never duplicate)", got, tc.wantAttempts)
			}
			if n := len(publishes(sink.memSink)); n != 1 {
				t.Fatalf("exactly one publish: %d", n)
			}
			if !sink.hasEvent("note", "confirmed recorded") || !sink.hasEvent("note", "round 1") {
				t.Fatalf("the recovered round must be reported with its round: %v", sink.kinds())
			}
		})
	}
}

// TestRecoveredChangesContinuesOrderAndFindings: a changes conclusion whose
// write response was lost is recovered from the Server history, so the next
// round continues the same numbering and the tracked finding is resolved
// rather than duplicated or lost.
func TestRecoveredChangesContinuesOrderAndFindings(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/recover-changes"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"needs a guard","findings":[{"severity":"blocker","title":"missing guard"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"guard added","findings":[{"id":"F1","severity":"blocker","title":"missing guard","status":"resolved","basis":"guard inspected on this candidate"}]}}`,
	})
	sink := &scriptedReviewSink{memSink: &memSink{repo: repo}, failFirst: true, appendBefore: true}
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("the recovered changes round must continue to delivery: %+v %v %v", r, err, sink.kinds())
	}
	rec := sink.recorded()
	if len(rec) != 2 {
		t.Fatalf("rounds stay consecutive with no duplicate: %+v", rec)
	}
	if rec[0].Round != 1 || rec[0].Decision != "changes" || len(rec[0].Findings) != 1 || rec[0].Findings[0].ID != "F1" {
		t.Fatalf("the recovered changes round keeps its finding: %+v", rec[0])
	}
	if rec[1].Round != 2 || rec[1].Decision != "approve" || len(rec[1].Findings) != 1 || rec[1].Findings[0].ID != "F1" || rec[1].Findings[0].Status != p.StatusResolved {
		t.Fatalf("the next round continues the recovered history: %+v", rec[1])
	}
	if r.Review.Round != 2 || sink.writes() != 2 {
		t.Fatalf("second round publishes once without retrying the recovered first write: result round %d writes %d", r.Review.Round, sink.writes())
	}
}

// TestPersistRoundRecoversEveryRecordKind: invitation, reset and every
// reviewer decision share the same write-confirmation path and preserve their
// original fields and candidate binding when recovered from the Server.
func TestPersistRoundRecoversEveryRecordKind(t *testing.T) {
	t.Parallel()
	records := []p.Review{
		{Round: 1, Decision: p.DecisionInvite, Message: "brief", Head: "cand", Base: "base", Digest: "d1",
			Assignments: []p.ReviewAssignment{{Member: "r1", Reviewer: "builtin", Guidance: "g1"}}},
		{Round: 1, Decision: "approve", Message: "ok", Head: "cand", Base: "base", Digest: "d1",
			Member: "r1", Invite: 1, Reviewer: "builtin", Guidance: "g1"},
		{Round: 1, Decision: "changes", Message: "fix", Head: "cand", Base: "base", Digest: "d1",
			Reviewer: "builtin", Guidance: "g1",
			Findings: []p.Finding{{ID: "F1", Severity: p.SeverityBlocker, Title: "broken"}}},
		{Round: 1, Decision: "wait", Message: "need log", Head: "cand", Base: "base", Digest: "d1",
			Reviewer: "builtin", Guidance: "g1"},
		{Round: 1, Decision: p.DecisionReset, Message: "rework", Member: "lead",
			Head: "cand", Base: "base", Digest: "d1",
			Findings: []p.Finding{{ID: "F1", Severity: p.SeverityReset, Title: "same rule"}}},
	}
	for _, r := range records {
		for _, appendBefore := range []bool{true, false} {
			name := r.Decision + "/response-lost"
			if !appendBefore {
				name = r.Decision + "/not-written"
			}
			t.Run(name, func(t *testing.T) {
				sink := &scriptedReviewSink{memSink: &memSink{}, failFirst: true, appendBefore: appendBefore}
				tm := &team{sink: sink, inbox: map[string][]msg{}}
				recovered, err := tm.persistRoundConfirmed(context.Background(), r)
				if err != nil || !recovered {
					t.Fatalf("recovery: recovered=%v err=%v", recovered, err)
				}
				rec := sink.recorded()
				if len(rec) != 1 || !sameReview(rec[0], r) {
					t.Fatalf("the exact record is stored once: %+v", rec)
				}
				wantWrites := 1
				if !appendBefore {
					wantWrites = 2
				}
				if sink.writes() != wantWrites {
					t.Fatalf("write attempts: got %d want %d", sink.writes(), wantWrites)
				}
			})
		}
	}
}

// TestRecoveredInvitationPreservesOrganizationAndBindings: an invitation
// whose write response was lost is adopted from the Server history before any
// session starts, so the invited member, formal assignment, round and exact
// candidate binding survive and the conclusion answers the recovered round.
func TestRecoveredInvitationPreservesOrganizationAndBindings(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "recovered-invite-digest"
	j.Branch = "clickvibe/recovered-invite"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"r1"}],"summary":"invite the reviewer"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	r1 := fakeModelIn(t, bin, "r1", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &scriptedReviewSink{memSink: &memSink{repo: repo}, failFirst: true, appendBefore: true}
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: r1, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("the invitation recovered from the Server must run and publish: %+v %v %v", r, err, sink.kinds())
	}
	rec := sink.recorded()
	if len(rec) != 2 {
		t.Fatalf("invitation and conclusion are recorded once each: %+v", rec)
	}
	inv := rec[0]
	if inv.Round != 1 || inv.Decision != p.DecisionInvite || inv.Head != r.Head || inv.Base != j.Base || inv.Digest != j.Digest || len(inv.Assignments) != 1 {
		t.Fatalf("recovered invitation keeps its round and candidate binding: %+v", inv)
	}
	a := inv.Assignments[0]
	if a.Member != "r1" || a.Kind != "" || a.Reviewer != "builtin" || a.Guidance == "" {
		t.Fatalf("recovered invitation keeps its assignment: %+v", a)
	}
	con := rec[1]
	if con.Round != 2 || con.Decision != "approve" || con.Member != "r1" || con.Invite != inv.Round || con.Reviewer != a.Reviewer || con.Guidance != a.Guidance {
		t.Fatalf("the conclusion answers the recovered invitation round: %+v", con)
	}
	if con.Head != inv.Head || con.Base != inv.Base || con.Digest != inv.Digest {
		t.Fatalf("the conclusion binds the invited candidate exactly: %+v", con)
	}
	if r.Review.Round != 2 || sink.writes() != 2 {
		t.Fatalf("publishes the recovered round without duplicate invocation writes: result %d writes %d", r.Review.Round, sink.writes())
	}
	if !sink.hasEvent("note", "confirmed recorded") || !sink.hasEvent("note", "round 1") {
		t.Fatalf("the recovered invitation must be reported with its round: %v", sink.kinds())
	}
}

type rejectedWriteError struct{ error }

func (rejectedWriteError) WriteRejected() bool { return true }

type rejectingReviewSink struct {
	*memSink
	writes, reads int
}

func (s *rejectingReviewSink) RecordReview(context.Context, p.Review) error {
	s.writes++
	return rejectedWriteError{error: errors.New("review round 1 is out of order")}
}

func (s *rejectingReviewSink) ReviewRounds(context.Context) ([]p.Review, error) {
	s.reads++
	return nil, nil
}

// TestDefinitiveRecordRejectionIsNotUnknown: a write the Server definitively
// refused before applying is reported as not recorded without an unnecessary
// authoritative read or retry.
func TestDefinitiveRecordRejectionIsNotUnknown(t *testing.T) {
	t.Parallel()
	sink := &rejectingReviewSink{memSink: &memSink{}}
	tm := &team{sink: sink, inbox: map[string][]msg{}}
	r := p.Review{Round: 1, Decision: "approve", Message: "ok", Head: "cand", Base: "base", Digest: "d1",
		Reviewer: "builtin", Guidance: "g1"}
	recovered, err := tm.persistRoundConfirmed(context.Background(), r)
	if err == nil || recovered {
		t.Fatalf("definitive rejection must fail closed: recovered=%v err=%v", recovered, err)
	}
	if reviewErrorOutcomeUnknown(err) {
		t.Fatalf("a definitive refusal is known not written: %v", err)
	}
	if sink.writes != 1 || sink.reads != 0 {
		t.Fatalf("no read or retry after definitive refusal: writes=%d reads=%d", sink.writes, sink.reads)
	}
	if !strings.Contains(err.Error(), "round 1 was not recorded") || !strings.Contains(err.Error(), "out of order") {
		t.Fatalf("the affected round and cause must stay visible: %v", err)
	}
}

// TestFormalRecordToolAcceptanceBoundary: a formal tool call succeeds only
// after the Server confirms the exact record. Without a recorder the tool
// returns an error (never "recorded"), leaves nothing accepted in Team memory
// and exposes the gap to the Lead — the Reviewer must restate the conclusion
// instead of the next claim trusting a local memory record.
func TestFormalRecordToolAcceptanceBoundary(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"approve", "reset"} {
		t.Run(kind, func(t *testing.T) {
			inner := &memSink{}
			tm := &team{
				sink: recordingDisabled{Sink: inner}, inbox: map[string][]msg{},
				job:  p.Job{Base: "base", Digest: "digest", Issue: p.Issue{ID: "1"}},
				base: "cand",
			}
			var m *member
			var args string
			if kind == "approve" {
				m = &member{id: "review", role: "reviewer"}
				tm.members = map[string]*member{"review": m}
				args = `{"summary":"looks good"}`
			} else {
				m = &member{id: "lead", role: "lead"}
				tm.members = map[string]*member{"lead": m}
				args = `{"summary":"systemic rework","findings":[{"severity":"reset","title":"same rule fails"}]}`
			}
			sess := newSession(t.Context(), tm, m, false)
			sess.cand = "cand"
			_, err := sess.invoke("cv_"+kind, []byte(args))
			if err == nil || !strings.Contains(err.Error(), "no review recorder") {
				t.Fatalf("missing recorder must refuse acceptance at the tool boundary: %v", err)
			}
			if sess.next.Action != kind || sess.next.recorded != nil || sess.next.recordErr == nil {
				t.Fatalf("tool boundary state: %+v", sess.next)
			}
			if len(tm.roundsSnapshot()) != 0 || len(inner.reviewRounds) != 0 {
				t.Fatalf("an unconfirmed conclusion entered history: local=%+v server=%+v", tm.roundsSnapshot(), inner.reviewRounds)
			}
			if !tm.reviewGapFailed() {
				t.Fatal("the unconfirmed conclusion must stay a visible gap")
			}
			if !inner.hasEvent("note", "could not be recorded") || !inner.hasEvent("note", "no review recorder") {
				t.Fatalf("the gap must reach the Lead with round and cause: %v", inner.kinds())
			}
			if inner.hasEvent("decision", kind) {
				t.Fatalf("an unaccepted conclusion must not be logged as a decision: %v", inner.kinds())
			}
		})
	}
}
