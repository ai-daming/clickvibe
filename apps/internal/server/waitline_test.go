package server

// The user-visible wait line and the gates around it: the persisted backoff
// renders its absolute next retry with count and reason, never a human
// to-do — even when the retry is already due but the scheduling pass has
// not run yet, and even when the record still carries an approval or
// needs_input marker from the interrupted step. The first retry of every
// waitable failure — hosted CI included — backs off a positive interval, a
// manual approve cannot bypass a running backoff, a human resume clears the
// exhausted budget, the recovery window accumulates real time across
// restarts, and a recovered step never passes its expired window to the
// next independent failure.

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The first retry of any kind is a positive backoff: the failure was just
// observed live, so even the hosted-CI wait never re-drives in the same
// breath.
func TestWaitBackoffFirstRetryIsAlwaysPositive(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"checks", "merge", "publish", "review", "model", "claim", "queue", "remote"} {
		if waitBackoff(1, kind) <= 0 {
			t.Fatalf("the first retry of %q must back off a positive interval", kind)
		}
	}
}

// The wait line names the absolute next retry, the attempt count and the
// reason, and states that no human action is needed.
func TestWaitLineShowsAbsoluteNextTime(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	w := &waitPublish{fixture: f, fail: 1}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil {
		t.Fatal("the wait is armed")
	}
	// The line itself carries no clock time — a bare host-timezone time has
	// read as the user's local time. The moment travels on Item.WaitNext and
	// Reply renders it in the display zone.
	want := d.Wait.Next.Format("2006-01-02 15:04:05")
	line := waitLine(d.Wait)
	if strings.Contains(line, want) || strings.Contains(line, "将于") {
		t.Fatalf("the wait line embeds no clock time: %q", line)
	}
	if !strings.Contains(line, "第 1 次") || !strings.Contains(line, "网络连接暂时失败") || !strings.Contains(line, "无需人工介入") {
		t.Fatalf("count, the transient summary and the automatic nature stay queryable: %q", line)
	}
	if strings.Contains(line, "no such host") {
		t.Fatalf("a matched transient cause renders as the summary, not the raw English error: %q", line)
	}
	// An unmatched cause keeps the stored redacted diagnostic verbatim —
	// the summary replaces only the common transient wordings.
	plain := &extWait{Kind: "remote", Count: 1, Reason: "retry budget: merge chain exceeded the recovery window"}
	if got := waitLine(plain); !strings.Contains(got, "retry budget: merge chain exceeded the recovery window") {
		t.Fatalf("an unmatched cause stays verbatim: %q", got)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "blocked" || it.WaitKind == "" || it.WaitNext == nil || !it.WaitNext.Equal(d.Wait.Next) {
		t.Fatalf("the item carries the structured next retry: %+v err=%v", it, err)
	}
	reply := it.Reply()
	if !strings.Contains(reply, d.Wait.Next.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00")) || !strings.Contains(reply, "+08:00") || !strings.Contains(reply, "无需人工介入") {
		t.Fatalf("the reply renders the next retry in the display zone: %q (next=%v)", reply, *it.WaitNext)
	}
	if !strings.Contains(reply, "网络连接暂时失败") || !strings.Contains(reply, "暂") {
		t.Fatalf("the reply shows the short transient summary in place of the raw error: %q", reply)
	}
	if strings.Contains(reply, "约") && strings.Contains(reply, "后自动重试") {
		t.Fatalf("the line must not promise a relative duration that drifts from the record: %q", reply)
	}
}

// A wait that is already due but not yet re-scheduled still reads as an
// automatic wait: the approval hold it interrupted never flashes as a
// human to-do in between.
func TestDueWaitReadsBlockedNotApproval(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	w := &waitPublish{fixture: f, fail: 1}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || d.Wait == nil {
		t.Fatalf("the publish wait holds the approval marker: %+v", d)
	}
	// Advance the clock past the wait's next retry without running a
	// scheduling pass: due, but nothing re-scheduled it yet.
	advanceClock(t, s, waitBackoff(1, "publish")+time.Minute)
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "blocked" {
		t.Fatalf("a due-but-unscheduled wait never reads as a human to-do: %+v", it)
	}
	if !strings.Contains(it.Detail, "自动") || !strings.Contains(it.Detail, "第 1 次") {
		t.Fatalf("the automatic wait line stays queryable: %q", it.Detail)
	}
}

// An automatic reconciliation wait on a record that still carries the
// needs_input marker of an in-flight write reads as an automatic wait,
// never as a question to the human; and the backoff gates the recovery
// pass, so the remote is not re-read before the wait is due.
func TestNeedsInputReconciliationWaitReadsBlocked(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}
	fl := &flakyLookup{gated: &gated{fixture: f}, failAt: 1}
	s.hosts[pr.Name] = fl
	ctx := t.Context()
	d := decision{Hold: "needs_input", Detail: "Checking merge",
		Delivery: &delivery{Pending: "merge", PR: p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil || d.Wait.Count != 1 {
		t.Fatalf("the lost reconciliation read armed the backoff: %+v", d.Wait)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "blocked" || !strings.Contains(it.Detail, "无需人工介入") {
		t.Fatalf("an automatic reconciliation wait is not a question to the human: %+v", it)
	}
	if fl.lookups != 1 {
		t.Fatalf("the backoff gates the recovery read until it is due: %d", fl.lookups)
	}
}

// A manual approve cannot borrow the approval hold of an automatic wait to
// re-drive the delivery outside the backoff schedule; the due pass still
// completes the chain on its own.
func TestApproveDuringAutoWaitIsRefused(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	w := &waitPublish{fixture: f, fail: 1}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Hold != "approval" {
		t.Fatalf("the publish wait is armed: %+v", d)
	}
	before := w.publishes
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: d.Delivery.PR.Head, RequestID: "early-1"}); err == nil {
		t.Fatal("a manual approve must not bypass a running automatic backoff")
	}
	if w.publishes != before {
		t.Fatalf("the refused approve drove nothing: %d", w.publishes)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil {
		t.Fatal("the refused approve left the wait intact")
	}
	// The automatic schedule continues and completes the delivery.
	advanceClock(t, s, waitBackoff(1, "publish")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if w.publishes != before+1 || f.merges != 1 || f.closes != 1 {
		t.Fatalf("the due pass completed the delivery: publishes=%d %+v", w.publishes, f)
	}
}

// A human resume of an exhausted wait clears the old budget: the record no
// longer carries the spent wait, and the next failure arms a fresh chain.
func TestResumeClearsExhaustedWaitBudget(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	d := decision{Hold: "paused", Detail: "自动等待 6 次后仍未恢复，已暂停等待人工处理。",
		Wait: &extWait{Kind: "model", Reason: "限流", Count: 6, First: s.now().Add(-time.Hour), Next: s.now()}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: "opaque", Action: "resume", Text: "已恢复", RequestID: "resume-wait"}); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait != nil {
		t.Fatalf("the resume clears the spent wait budget: %+v", d.Wait)
	}
	if d.Hold != "" {
		t.Fatalf("the resumed issue is claimable again: %+v", d)
	}
}

// The recovery window accumulates real time from the first failure: a
// restart that idles past the window pushes the next observed failure of
// the same chain into the pause, instead of looping forever across
// restarts.
func TestWaitWindowAccumulatesAcrossRestartDowntime(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	h := &waitGet{fixture: f, failNext: 1}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Wait == nil || d.Wait.Count != 1 {
		t.Fatalf("the transient claim read armed the backoff: %+v", d.Wait)
	}
	// The Server restarts after an hour of downtime: the same chain's
	// accumulated time is past the window, so the next observed failure
	// pauses instead of arming another retry.
	down := s.now().Add(time.Hour + time.Minute)
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	real := s.now
	s2.now = func() time.Time { return down }
	_ = real
	h.failNext = 1
	if _, err := s2.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "paused" {
		t.Fatalf("downtime past the recovery window pauses the chain: %+v", d)
	}
	if !strings.Contains(d.Detail, "人工") {
		t.Fatalf("the pause names the human handoff: %q", d.Detail)
	}
}

// A recovered step never passes its expired window to the next independent
// failure: the checks chain accumulates while the same gate read keeps
// failing — an ambiguous read serves the checks verdict — and the genuine
// stage boundary (the merge landed, the post-merge read fails) arms a fresh
// chain with its own count and first-failure time.
func TestChecksRecoveryThenMergeFailureArmsFreshChain(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &mergeReadThenLostGet{waitMergeGate: &waitMergeGate{gated: &gated{fixture: f, state: "pending"}}}
	s.hosts[pr.Name] = gate
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Count != 1 || d.Wait.Kind != "checks" {
		t.Fatalf("the pending checks armed the wait: %+v", d.Wait)
	}
	first := d.Wait.First
	// The due pass re-drives the gate; CI is still pending, the chain grows.
	advanceClock(t, s, waitBackoff(1, "checks")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Count != 2 {
		t.Fatalf("the second pending observation stays in the chain: %+v", d.Wait)
	}
	// Now CI passes and the merge lands, but the post-merge read fails: a
	// new stage's failure with a fresh count and a fresh first-failure
	// time — the recovered checks never pass their window to it.
	gate.state = ""
	gate.fail = 1
	advanceClock(t, s, waitBackoff(2, "checks")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.merges != 1 {
		t.Fatalf("the merge landed before the lost post-merge read: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Count != 1 || d.Wait.Kind != "merge" {
		t.Fatalf("the post-merge read failure arms a fresh merge chain: %+v", d.Wait)
	}
	if !d.Wait.First.After(first) {
		t.Fatalf("the fresh chain starts at the new failure, not the old first time: %+v", d.Wait)
	}
	// The due pass completes the delivery and clears the wait.
	advanceClock(t, s, waitBackoff(1, "merge")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.closes != 1 {
		t.Fatalf("the delivery completed on its own: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait != nil {
		t.Fatalf("a completed delivery clears the wait: %+v", d.Wait)
	}
}

// mergeReadThenLostGet adds a lost post-merge read to the hosted-CI gate
// fixture: the merge landed, the read that drives the close phase fails.
type mergeReadThenLostGet struct {
	*waitMergeGate
	fail int
}

func (m *mergeReadThenLostGet) Get(ctx context.Context, id string) (p.Issue, error) {
	if m.fail > 0 && m.pr.Merged {
		m.fail--
		return p.Issue{}, waitErr("gh: HTTP 429: rate limit exceeded")
	}
	return m.fixture.Get(ctx, id)
}

// A manual-approval project's publish whose read failed transiently also
// recovers automatically: the due pass re-drives the idempotent publish and
// records the review, then stops at the human approval gate — the merge
// still waits for the exact candidate's approval.
func TestManualPublishTransientAutoRecoversToApprovalGate(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	w := &waitPublish{fixture: f, fail: 1}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Hold != "approval" || d.Delivery.Authorized {
		t.Fatalf("the manual candidate waits with its publish receipt: %+v", d)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "blocked" {
		t.Fatalf("the automatic wait is not a human to-do: %+v %v", it, err)
	}
	// The due pass recovers the publish on its own and stops at the gate.
	advanceClock(t, s, waitBackoff(1, "publish")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if w.publishes != 2 || f.records != 1 || f.merges != 0 {
		t.Fatalf("the publish recovered without the human: publishes=%d %+v", w.publishes, f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait != nil || d.Hold != "approval" || d.Delivery.Authorized {
		t.Fatalf("the recovered candidate rests at the human gate: %+v", d)
	}
	it, err = s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "approval" {
		t.Fatalf("the human approval gate is visible again: %+v %v", it, err)
	}
	// The exact candidate's approval merges it.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head, RequestID: "manual-1"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the exact approval completed the delivery: %+v", f)
	}
}

// waitMergeGate is a hosted-CI gate fixture whose pending/failed state
// lives on the embedded gated fixture; merges otherwise pass through.
type waitMergeGate struct {
	*gated
}

func (g *waitMergeGate) Merge(ctx context.Context, pr p.PR) error {
	if g.state != "" {
		return checkError(g.state)
	}
	return g.gated.Merge(ctx, pr)
}

// waitGet fails the next Get read with a typed transient cause.
type waitGet struct {
	*fixture
	failNext int
	gets     int
}

func (w *waitGet) Get(ctx context.Context, id string) (p.Issue, error) {
	w.gets++
	if w.failNext > 0 {
		w.failNext--
		return p.Issue{}, waitErr("gh: HTTP 503: Service Unavailable")
	}
	return w.fixture.Get(ctx, id)
}
