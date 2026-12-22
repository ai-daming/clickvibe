package server

// The two faces of a checks-kind wait (#663): a genuine hosted-CI pending
// verdict reads as a normal CI wait, while a transient external read
// failure of the same interrupted step — the stage whose pending marker is
// "checks" — reads as the external fault it is. Each uses its own count
// and keeps the same short checks backoff.

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ciFaultGate is the hosted-CI gate fixture whose Lookup read can fail
// transiently: the shape of a rate limit seen while the due pass re-drives
// the checks stage, before any write and with no fresh CI verdict.
type ciFaultGate struct {
	*pendingCIGate
	lookupFail int
}

func (g *ciFaultGate) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	if g.lookupFail > 0 {
		g.lookupFail--
		return p.PR{}, waitErr("gh: HTTP 429: rate limit exceeded")
	}
	return g.pendingCIGate.Lookup(ctx, id, branch)
}

// A transient external read failure while the interrupted stage is the
// checks wait arms the same kind and schedule but presents the fault
// wording — never the normal-CI sentence — and a later genuine pending
// verdict presents the CI wait again.
func TestExternalFaultOnChecksStageRendersFaultNotCIWait(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &ciFaultGate{pendingCIGate: &pendingCIGate{gated: &gated{fixture: f, state: "pending"},
		err: pendingCIError{job: "apps", text: "必需检查 “apps” 尚未上报或仍在运行"}}}
	s.hosts[pr.Name] = gate
	now := time.Now()
	s.now = func() time.Time { return now }
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	// The genuine pending verdict: the normal-CI line, no fault wording.
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "checks" || d.Wait.Fault {
		t.Fatalf("the genuine pending verdict armed a plain checks wait: %+v", d.Wait)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "blocked" {
		t.Fatalf("the CI wait reads as a blocked automatic wait: %+v %v", it, err)
	}
	reply := it.Reply()
	if !strings.Contains(reply, "正在等待 CI 检查完成") || strings.Contains(reply, "外部服务暂时不可用") {
		t.Fatalf("the genuine verdict reads as a normal CI wait: %q", reply)
	}
	// Run enough normal polls that sharing the fault budget would pause
	// on the very first transient read error.
	for n := 1; n <= maxWaitCount; n++ {
		now = d.Wait.Next
		if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
			t.Fatal(err, job)
		}
		d = readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Wait == nil || !d.Wait.isCI() || d.Wait.Count != n+1 {
			t.Fatalf("normal poll %d: %+v", n, d.Wait)
		}
	}
	gate.lookupFail = 1
	now = d.Wait.Next
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold == "paused" || d.Wait == nil || d.Wait.Kind != "checks" || !d.Wait.Fault || d.Wait.Count != 1 {
		t.Fatalf("the first fault starts its own count: hold=%q wait=%+v", d.Hold, d.Wait)
	}
	if back := d.Wait.Next.Sub(now); back != waitBackoff(1, "checks") {
		t.Fatalf("the fault uses the first checks delay: got %s, want %s", back, waitBackoff(1, "checks"))
	}
	it, err = s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "blocked" {
		t.Fatalf("the faulted wait still reads as an automatic wait: %+v %v", it, err)
	}
	reply = it.Reply()
	if !strings.Contains(reply, "无需人工介入") || !strings.Contains(reply, "正在自动退避重试") || !strings.Contains(reply, "将于") {
		t.Fatalf("the external fault names the automatic retry and its display-zone moment: %q", reply)
	}
	if strings.Contains(reply, "正在等待 CI 检查完成") || strings.Contains(reply, "自动合入") || strings.Contains(reply, "复检") {
		t.Fatalf("a lost external read never masquerades as a healthy CI wait: %q", reply)
	}
	// The next due pass re-drives the gate and CI is pending again: the
	// genuine verdict returns the normal-CI line in the same chain.
	now = d.Wait.Next
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || !d.Wait.isCI() || d.Wait.Count != maxWaitCount+2 {
		t.Fatalf("the recovered read resumes the existing CI poll count: %+v", d.Wait)
	}
	it, err = s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	reply = it.Reply()
	if !strings.Contains(reply, "正在等待 CI 检查完成") || strings.Contains(reply, "外部服务暂时不可用") {
		t.Fatalf("the genuine verdict reads as a normal CI wait again: %q", reply)
	}
	gate.lookupFail = maxWaitCount + 1
	for n := 1; n <= maxWaitCount+1; n++ {
		now = d.Wait.Next
		if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
			t.Fatal(err, job)
		}
		d = readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Wait == nil || d.Wait.Kind != "checks" || !d.Wait.Fault ||
			d.Wait.Count != n || (d.Hold == "paused") != (n > maxWaitCount) {
			t.Fatalf("checks fault %d: hold=%q wait=%+v", n, d.Hold, d.Wait)
		}
	}
	if f.merges != 0 {
		t.Fatalf("the merge write never ran: %d merges", f.merges)
	}
}

// waitLine itself keeps the two wordings apart on the persisted record.
func TestWaitLineDistinguishesFaultedChecksWait(t *testing.T) {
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
	fault := *d.Wait
	fault.Kind, fault.Count, fault.Fault = "checks", 1, true
	line := waitLine(&fault)
	if !strings.Contains(line, "外部服务暂时不可用") || strings.Contains(line, "正在等待 CI 检查完成") {
		t.Fatalf("a faulted checks wait shows the fault wording: %q", line)
	}
	ci := fault
	ci.Fault = false
	line = waitLine(&ci)
	if !strings.Contains(line, "正在等待 CI 检查完成") || !strings.Contains(line, "已查询 1 次") || strings.Contains(line, "外部服务暂时不可用") || strings.Contains(line, "复检") {
		t.Fatalf("a genuine checks wait shows the query wording: %q", line)
	}
	// A record persisted before the fault field existed carries no fault
	// mark — the zero value above — and keeps the CI wording, so stored
	// waits stay readable across the upgrade.
}

// refusedMergeStateError is a typed draft refusal, the shape the real
// GitHub adapter reports for a PR still in draft.
type refusedMergeStateError struct{}

func (refusedMergeStateError) Error() string {
	return "github verify merge state: required check merge state PR is a draft"
}
func (refusedMergeStateError) CIState() string { return "failed" }
func (refusedMergeStateError) CIJob() string   { return "merge state" }
func (refusedMergeStateError) CIRefusalText() string {
	return "PR 仍是草稿，需在 GitHub 上退出草稿后才能合入"
}

// refusedGate serves the typed refusal on the merge call.
type refusedGate struct {
	*gated
}

func (g *refusedGate) Merge(ctx context.Context, pr p.PR) error {
	return refusedMergeStateError{}
}

// The repository's own refusal reaches the user as the Chinese stage, cause
// and action, with the bounded English verdict kept as the diagnosis — and
// it never charges a CI-fix round.
func TestMergeStateRefusalReadsChineseStageWithDiagnosis(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	s.hosts[pr.Name] = &refusedGate{gated: &gated{fixture: f}}
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.CIFixes != 0 || d.Hold != "" {
		t.Fatalf("a refusal is neither a CI fix nor a hold: %+v", d)
	}
	if !strings.Contains(d.Detail, "托管门禁拒绝合入") || !strings.Contains(d.Detail, "退出草稿") {
		t.Fatalf("the refusal names the Chinese stage, cause and action: %q", d.Detail)
	}
	if !strings.Contains(d.Detail, "PR is a draft") {
		t.Fatalf("the bounded English verdict stays as the diagnosis: %q", d.Detail)
	}
}
