package server

// The delivery audit's own red lines: one human-visible delivery chain
// leaves one continuous, replay-safe history in the issue's event log —
// every external write attempt, its confirmation or unknown outcome, the
// hosted-CI verdicts, the waits, the merge, the close and the completion
// notice — and a lost response, a duplicate reconciliation pass or a
// restarted Server never writes a second record for the same fact, never
// a second write.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// deliveryAuditEvents returns the issue's delivery audit records, oldest
// first, exactly as any log query sees them.
func deliveryAuditEvents(t *testing.T, s *Server, pr p.Project, issue string) []p.Event {
	t.Helper()
	es, err := s.LogsQuery(context.Background(), p.LogQuery{Project: pr.Name, Issue: issue,
		Kind: deliveryKind})
	if err != nil {
		t.Fatal(err)
	}
	return es
}

// findAudit returns the first record whose stage/outcome pair matches.
func findAudit(es []p.Event, stageOutcome string) *p.Event {
	for i := range es {
		if es[i].To == stageOutcome {
			return &es[i]
		}
	}
	return nil
}

func countAudit(es []p.Event, stageOutcome string) int {
	n := 0
	for _, e := range es {
		if e.To == stageOutcome {
			n++
		}
	}
	return n
}

// A complete authorized delivery records the whole chain once: the
// publish, its confirmation, the review record, the merge, the close,
// the final delivery result and the completion notice — each external
// write with its request identity, candidate and bounded outcome, and
// no duplicate records anywhere.
func TestDeliveryAuditCompleteChainOnce(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the delivery writes once: merges=%d closes=%d", f.merges, f.closes)
	}
	es := deliveryAuditEvents(t, s, pr, j.Issue.ID)
	for _, stage := range []string{"publish/attempt", "publish/confirmed", "review/attempt", "review/confirmed",
		"merge/attempt", "merge/confirmed", "close/attempt", "close/confirmed", "deliver/confirmed"} {
		if n := countAudit(es, stage); n != 1 {
			t.Fatalf("stage %s recorded %d times, want exactly 1: %+v", stage, n, es)
		}
	}
	// Every record names the candidate it belongs to and a bounded,
	// non-empty outcome text.
	for _, e := range es {
		if e.Candidate != r.Head {
			t.Fatalf("record %s names another candidate: %q", e.To, e.Candidate)
		}
		if strings.TrimSpace(e.Text) == "" {
			t.Fatalf("record %s carries no outcome text", e.To)
		}
	}
	// The attempt and its confirmation both name the write they resolve:
	// the records tie the confirmed effect back to the same external write.
	a, c := findAudit(es, "merge/attempt"), findAudit(es, "merge/confirmed")
	if !strings.Contains(c.Text, "PR") || !strings.Contains(a.Text, "PR") {
		t.Fatalf("the records do not name their write: %q / %q", a.Text, c.Text)
	}
}

// A merge whose receipt is lost leaves the unknown state in the history:
// the attempt and the unconfirmed record are visible, and the recovery
// pass completes the chain by reading — one confirmed record, one merge
// write, and no duplicated audit entries from the re-driven pass.
func TestDeliveryAuditLostMergeReceiptReconcilesByRead(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	f.loseAck = true              // the merge lands but its receipt is lost
	f.failLookupOnceMerged = true // and the confirming lookup fails once
	if err := s.Finish(ctx, j.Claim, r); err == nil || !strings.Contains(err.Error(), "merge") {
		t.Fatalf("the unresolved merge must refuse: %v", err)
	}
	es := deliveryAuditEvents(t, s, pr, j.Issue.ID)
	if countAudit(es, "merge/attempt") != 1 || countAudit(es, "merge/unconfirmed") != 1 {
		t.Fatalf("the unknown receipt must be visible once: %+v", es)
	}
	// The reconciliation reads; it never merges again.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 {
		t.Fatalf("recovery must not merge twice: %d", f.merges)
	}
	es = deliveryAuditEvents(t, s, pr, j.Issue.ID)
	if countAudit(es, "merge/attempt") != 1 {
		t.Fatalf("the re-driven pass must not re-record the attempt: %+v", es)
	}
	if countAudit(es, "merge/confirmed") != 1 {
		t.Fatalf("the read-confirmed merge is recorded once: %+v", es)
	}
	if findAudit(es, "deliver/confirmed") == nil {
		t.Fatalf("the completed delivery is recorded: %+v", es)
	}
}

// A re-run of the reconciliation pass is a receipt, not news: replaying
// the recovery reads records nothing new.
func TestDeliveryAuditReplayRecordsNothingNew(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	before := deliveryAuditEvents(t, s, pr, j.Issue.ID)
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if err := s.recover(ctx, pr, p.Issue{ID: j.Issue.ID}, &d); err != nil {
		t.Fatal(err)
	}
	after := deliveryAuditEvents(t, s, pr, j.Issue.ID)
	// The write chain's records are a receipt, not news: the replayed
	// reconciliation pass never re-records any of them. (The completion
	// notice may legitimately gain its own records: the replay finds the
	// terminal notice still armed once the claim's lease is released.)
	count := func(es []p.Event) map[string]int {
		m := map[string]int{}
		for _, e := range es {
			m[e.To]++
		}
		return m
	}
	b, a := count(before), count(after)
	for stage, n := range b {
		if strings.HasPrefix(stage, "notify/") {
			continue
		}
		if a[stage] != n {
			t.Fatalf("stage %s: a receipt replay must not record new events (%d -> %d)", stage, n, a[stage])
		}
	}
}

// An expired candidate is refused visibly and differently from a
// delivered approval: the return carries its reason and no delivery
// result exists, while a successful delivery records deliver/confirmed.
func TestDeliveryAuditExpiredCandidateDistinctFromDelivered(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true) // the manual gate rests at approval after publish and review
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "approval" {
		t.Fatalf("expected the approval gate: %+v", d)
	}
	// The requirement moves after the review: the resting approval is
	// expired and the recovery refuses to deliver over it.
	for i := range f.issues {
		if f.issues[i].ID == j.Issue.ID {
			f.issues[i].Body = "changed requirement"
		}
	}
	if err := s.recover(ctx, pr, p.Issue{ID: j.Issue.ID}, &d); err != nil {
		t.Fatal(err)
	}
	es := deliveryAuditEvents(t, s, pr, j.Issue.ID)
	ref := findAudit(es, "return/refused")
	if ref == nil {
		t.Fatalf("the expired candidate's refusal must be recorded: %+v", es)
	}
	if !strings.Contains(ref.Text, "Issue 已更新") {
		t.Fatalf("the refusal names its reason: %q", ref.Text)
	}
	if findAudit(es, "deliver/confirmed") != nil {
		t.Fatalf("an expired approval must never read as a delivery: %+v", es)
	}
	if f.merges != 0 {
		t.Fatalf("the expired approval must not merge: %d", f.merges)
	}
}

// The delivery audit never fires an external write of its own: recording
// the chain of a failed publish leaves the host counters untouched, and
// the armed wait's record names the interrupted stage, the attempt
// number and the next automatic retry.
func TestDeliveryAuditWaitRecordsNoWrites(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	f.commentErr = waitErr("comments lost") // a typed transient read before anything writes
	// A typed transient read arms the persisted auto-wait instead of
	// failing the chain; Finish reports no error.
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("the audit adds no writes: %+v", f)
	}
	es := deliveryAuditEvents(t, s, pr, j.Issue.ID)
	if findAudit(es, "publish/attempt") != nil {
		t.Fatalf("no write was attempted, no attempt may be recorded: %+v", es)
	}
	var wait *p.Event
	for i := range es {
		if strings.HasSuffix(es[i].To, "/"+attemptWaiting) {
			wait = &es[i]
		}
	}
	if wait == nil {
		t.Fatalf("the armed wait must be recorded: %+v", es)
	}
	if !strings.Contains(wait.Text, "自动退避") {
		t.Fatalf("the wait record names the retry schedule: %q", wait.Text)
	}
}

// The completion-notice audit never overstates what the Server knows: a
// subscriber callback's return proves only that the handler finished — a
// send that fails silently still records exactly that settlement, never a
// confirmed delivery. The fast synchronous settle and the deferred
// asynchronous clear derive the same event id, so the same fact writes
// once, and the owed identifier still clears (#624 behaviour unchanged).
func TestDeliveryAuditNoticeCallbackEndIsNotADelivery(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	iss := p.Issue{ID: "aud-notify"}
	notice := hash(pr.Name+"/"+iss.ID, "finish")
	d := &decision{Delivery: &delivery{
		PR:     p.PR{Head: "head1", Branch: "b", Base: "base"},
		Review: p.Review{Round: 1},
	}, FinishNotice: notice}
	// A channel whose send fails silently: the callback returns without
	// ever delivering to any platform.
	s.OnIssueMessage(func(it p.Item, c p.Comment) {})
	if err := s.finishNotice(ctx, pr, iss, d); err != nil {
		t.Fatal(err)
	}
	es := deliveryAuditEvents(t, s, pr, iss.ID)
	if findAudit(es, "notify/confirmed") != nil {
		t.Fatalf("a returned callback is never a confirmed delivery: %+v", es)
	}
	end := findAudit(es, "notify/noted")
	if end == nil || !strings.Contains(end.Text, "回调结束") || strings.Contains(end.Text, "已送达") {
		t.Fatalf("the settlement must record the callback end, not a delivery: %+v", es)
	}
	if end.Audit == nil || end.Audit.RequestID != notice {
		t.Fatalf("the settlement ties to the stable notice id: %+v", end)
	}
	if d.FinishNotice != "" {
		t.Fatalf("the settled identifier still clears: %+v", d)
	}

	// The deferred settle records the same fact under the same id: a slow
	// callback blocked past the grace and released later writes no second
	// record and still clears the owed identifier.
	release := make(chan struct{})
	blocked := make(chan struct{})
	s.OnIssueMessage(func(it p.Item, c p.Comment) {
		close(blocked)
		<-release
	})
	d2 := &decision{Delivery: d.Delivery, FinishNotice: notice}
	if err := s.finishNotice(ctx, pr, iss, d2); err != nil {
		t.Fatal(err)
	}
	<-blocked
	if d2.FinishNotice != notice {
		t.Fatalf("the deferred notice stays owed while the callback runs: %+v", d2)
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for readDecisionOr(t, ctx, pr, iss.ID).FinishNotice != "" {
		if time.Now().After(deadline) {
			t.Fatal("the deferred clear never settled the owed identifier")
		}
		time.Sleep(5 * time.Millisecond)
	}
	es = deliveryAuditEvents(t, s, pr, iss.ID)
	if n := countAudit(es, "notify/noted"); n != 1 {
		t.Fatalf("the settlement is one deduplicated fact, got %d: %+v", n, es)
	}
	// The replayed emission under the same stable notice id stays the
	// same single attempt fact: no duplicate records anywhere.
	if n := countAudit(es, "notify/attempt"); n != 1 {
		t.Fatalf("the replayed emission dedupes to one attempt record, got %d: %+v", n, es)
	}
}

// The identity of one audit record separates genuinely different facts:
// a second review round of the same candidate, and a counted retry of
// the same stage within one round, each keep their own record, while an
// exact replay of the same call — same candidate, round, stage, outcome
// and attempt — writes once. The records also live in the issue's
// ordinary event directory, so a query that never names the delivery
// kind sees them as part of one history.
func TestDeliveryAuditRoundsAndAttemptsStayDistinct(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	prj := pr
	iss := p.Issue{ID: "aud-rounds"}
	mk := func(round, wait int) *decision {
		return &decision{Delivery: &delivery{
			PR:     p.PR{Head: "head1", Branch: "b", Base: "base"},
			Review: p.Review{Round: round},
		}, Wait: &extWait{Kind: "publish", Count: wait}}
	}
	write := func(d *decision) {
		s.auditDelivery(prj, iss, d, "publish", attemptRefused, "写入未发出：读失败")
	}
	write(mk(1, 0))
	write(mk(2, 0)) // a new review round of the same candidate
	write(mk(2, 1)) // a counted retry of the same stage in that round
	write(mk(2, 1)) // the exact replay of the last fact
	es := deliveryAuditEvents(t, s, prj, iss.ID)
	if len(es) != 3 {
		t.Fatalf("rounds and attempts must stay distinct and replays dedupe: %+v", es)
	}
	rounds := map[int]int{}
	for _, e := range es {
		if e.Candidate != "head1" || e.ReviewRound == 0 {
			t.Fatalf("every record names its candidate and round: %+v", e)
		}
		rounds[e.ReviewRound]++
	}
	if rounds[1] != 1 || rounds[2] != 2 {
		t.Fatalf("the two rounds each keep their records: %+v", rounds)
	}
	// Same directory and lifecycle as every other event: the ordinary
	// log query — no kind filter — sees the records beside the rest.
	all, err := s.LogsQuery(t.Context(), p.LogQuery{Project: prj.Name, Issue: iss.ID})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range all {
		if e.Kind == deliveryKind {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("the ordinary query shows the delivery history: %d", n)
	}
	dir := s.logdir(prj.Name, iss.ID)
	for _, e := range es {
		if _, err := os.Stat(filepath.Join(dir, e.ID+".json")); err != nil {
			t.Fatalf("record %s is a plain event file of the online directory: %v", e.ID, err)
		}
	}
}
