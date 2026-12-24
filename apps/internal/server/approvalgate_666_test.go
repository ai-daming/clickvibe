package server

// The pre-approval hosted-CI gate (#666): a candidate that still owes a
// human approval first waits for the hosted CI when the platform's merge
// gate would judge one. The pass opens the approval hold and only then
// sends the approval notice; the failure enters the existing CI-fix loop
// with no approval notice; a transient gate-read failure backs off on the
// persisted schedule and survives a restart. A host without a CI-verdict
// gate keeps the old direct-to-approval behaviour, and the synthesized
// merge-queue candidate takes the same gate before its fresh approval.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// gateHost adds the read-only CI verdict the real platform host reports
// before any merge write. verdict "" passes; "pending" and "failed" are
// the typed verdicts; transientN counts remaining typed transient faults.
type gateHost struct {
	*fixture
	verdict     string
	pendingText string
	transientN  int
	reads       int
}

func (g *gateHost) CIVerdict(ctx context.Context, pr p.PR) error {
	g.reads++
	if g.transientN > 0 {
		g.transientN--
		return waitErr("github verify merge state: gh: HTTP 429: rate limit exceeded")
	}
	switch g.verdict {
	case "pending":
		if g.pendingText != "" {
			return pendingCIError{job: "merge state", text: g.pendingText}
		}
		return checkError("pending")
	case "failed":
		return checkError("failed")
	case "forbidden":
		// A deterministic permission refusal: a 403 frame without any
		// rate-limit statement classifies as a permanent refusal.
		return errors.New("github verify merge state: gh: HTTP 403: resource not accessible by integration")
	}
	return nil
}

func gate(t *testing.T, s *Server, f *fixture) *gateHost {
	t.Helper()
	h := &gateHost{fixture: f, verdict: "pending"}
	s.hosts["demo"] = h
	return h
}

func addFeedback(f *fixture, id, text string) {
	if f.comments == nil {
		f.comments = map[string][]p.Comment{}
	}
	f.comments[id] = append(f.comments[id], p.Comment{Role: "user", Text: text})
}

// Put a pending gate on its last scheduled poll for tests of paused candidates.
func exhaustApprovalGate(t *testing.T, s *Server, j p.Job) {
	t.Helper()
	ctx, pr, id := t.Context(), j.Project, j.Issue.ID
	d := readDecisionOr(t, ctx, pr, id)
	if d.Wait == nil || !d.Wait.isCI() || !d.Wait.Approval || d.Delivery == nil || d.Delivery.Pending != "gate" {
		t.Fatalf("expected a pending approval gate: %+v", d)
	}
	d.Wait.Count = maxCIWaitCount
	if err := d.save(ctx, pr, id); err != nil {
		t.Fatal(err)
	}
	advanceClock(t, s, d.Wait.Next.Sub(s.now())+time.Second)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d = readDecisionOr(t, ctx, pr, id)
	if d.Hold != "paused" || d.Wait == nil || d.Wait.Count != maxCIWaitCount+1 || d.Delivery == nil || d.Delivery.Pending != "gate" {
		t.Fatalf("expected the exhausted gate to pause with its receipt: %+v", d)
	}
}

// A manual candidate whose hosted CI is still running rests in the checks
// wait, never at the approval hold: approving is refused, and the pass —
// on the persisted backoff schedule, not on an extra poll — opens the
// approval hold that the human then grants.
func TestApprovalGateWaitsForCIPassBeforeApproval(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "blocked" || d.Delivery.Pending != "gate" || d.Wait == nil || d.Wait.Kind != "checks" || d.Wait.Fault {
		t.Fatalf("the pending CI holds the candidate before approval: %+v", d)
	}
	if !strings.Contains(d.Detail, "人工审批") || !strings.Contains(d.Detail, "已查询 1 次") || strings.Contains(d.Detail, "自动合入") || strings.Contains(d.Detail, "复检") {
		t.Fatalf("the gate wait names the approval that follows the pass: %q", d.Detail)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Approval != nil {
		t.Fatalf("pending hosted checks exposed approval context: %+v", it.Approval)
	}
	if reply := it.Reply(); !strings.Contains(reply, "人工审批") || strings.Contains(reply, "自动合入") || strings.Contains(reply, "复检") || strings.Count(reply, "正在等待 CI 检查完成") != 1 {
		t.Fatalf("the rendered gate wait keeps the approval wording once: %q", reply)
	}
	if d.Delivery.Authorized {
		t.Fatal("the candidate is not approved yet")
	}
	// No approval exists while the CI runs: the approve effect is refused.
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err == nil {
		t.Fatal("an approve during the CI wait must be refused")
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
	// Still pending: the due pass re-reads and keeps waiting, one read per
	// scheduled poll.
	before := h.reads
	s.now = func() time.Time { return time.Now().Add(time.Minute) }
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if h.reads != before+1 {
		t.Fatalf("the due pass re-reads the verdict once: %d -> %d", before, h.reads)
	}
	if d, _ := readDecision(ctx, pr, j.Issue.ID); d.Hold != "blocked" {
		t.Fatalf("a pending verdict keeps the candidate waiting: %+v", d)
	}
	// The CI passes: the same scheduled pass opens the approval hold, and
	// the approval of the exact candidate merges without further waiting.
	h.verdict = ""
	s.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || d.Wait != nil || d.Delivery.Pending != "" {
		t.Fatalf("the CI pass opens the approval hold: %+v", d)
	}
	it, err = restart(t, s, pr).Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Approval == nil || it.Approval.CIStatus != "passed" ||
		it.Approval.Source != "首次交付" || !strings.Contains(it.Approval.Reason, "全局") ||
		it.Approval.ReapprovalReason != "" || it.Approval.Stats == nil {
		t.Fatalf("expected persisted facts for the candidate whose CI passed: %+v, %v", it.Approval, err)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.records != 1 || !f.issues[0].Closed {
		t.Fatalf("the approval of the exact candidate merges: %+v", f)
	}
}

// A failed hosted CI during the pre-approval wait enters the existing
// CI-fix loop: the round returns to the Lead with the diagnosis charged to
// the independent CI-fix budget, and no approval hold or notice ever fires.
func TestApprovalGateCIFailReturnsToFixWithoutApproval(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	gate(t, s, f).verdict = "failed"
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "" || d.Delivery != nil || d.CIFixes != 1 || d.Handoff == nil {
		t.Fatalf("a failed CI returns the round to the Lead without approval: %+v", d)
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
}

// A typed transient failure of the gate's own read arms the persisted
// backoff as an external fault — never as a healthy CI wait — and the
// recovered pass continues to the approval hold after a restart.
func TestApprovalGateTransientBacksOffAndSurvivesRestart(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, true)
	h := gate(t, s, f)
	h.transientN = 1
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "checks" || !d.Wait.Fault || d.Hold != "blocked" {
		t.Fatalf("a lost gate read arms the fault wait: %+v", d)
	}
	if !strings.Contains(d.Detail, "外部服务暂时不可用") {
		t.Fatalf("an external fault keeps the fault wording: %q", d.Detail)
	}
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	real := s2.now
	s2.now = func() time.Time { return real().Add(time.Minute) }
	h.verdict = ""
	if job, err := s2.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if d, _ = readDecision(ctx, pr, j.Issue.ID); d.Hold != "approval" {
		t.Fatalf("the recovered pass opens the approval hold: %+v", d)
	}
}

// A host without the CI-verdict gate keeps the old behaviour: a manual
// candidate rests at the approval hold straight after publication.
func TestApprovalGateSkippedWithoutHostGate(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || d.Wait != nil || d.Delivery.Pending != "" {
		t.Fatalf("no host gate, no wait: the candidate rests at approval: %+v", d)
	}
}

// A requirement that changed while the checks ran never reaches the
// approval hold stale: the pass re-reads the issue and returns the round
// to the Lead for one re-review against the new requirement.
func TestApprovalGateStaleIssueNeverReachesApproval(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	f.issues[0].Body = "changed requirement"
	h := s.hosts[pr.Name].(*gateHost)
	h.verdict = ""
	s.now = func() time.Time { return time.Now().Add(time.Minute) }
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "" || d.Delivery != nil || d.Handoff == nil {
		t.Fatalf("a stale candidate returns to the Lead: %+v", d)
	}
}

// When a synthesis needs human approval, hosted CI must pass before the
// Server requests approval of the exact synthesized head.
func TestQueueSynthesisAlsoWaitsForCIPass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		manual bool
	}{
		{name: "whole change", manual: true},
		{name: "protected path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testQueueSynthesisApprovalGate(t, tc.manual)
		})
	}
}

func testQueueSynthesisApprovalGate(t *testing.T, manual bool) {
	t.Helper()
	s, f, pr, root := setup(t, manual)
	if !manual {
		pr.ProtectedPaths = []string{"one.txt"}
		var err error
		s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
		if err != nil {
			t.Fatal(err)
		}
	}
	gate(t, s, f)
	candidateFile(t, pr, "one.txt", "one")
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatal(vj, err)
	}
	seedQueueFailures(t, pr, 2, vj.Base)
	syn := synth(t, pr, vj.Base, r.Head, j.Branch)
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, "opaque")
	if d.Hold != "blocked" || d.Wait == nil || d.Delivery.PR.Head != syn || d.Delivery.Authorized {
		t.Fatalf("the synthesized head waits for the hosted CI before approval: %+v", d)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: syn}); err == nil {
		t.Fatal("an approve during the CI wait must be refused")
	}
	h := s.hosts[pr.Name].(*gateHost)
	h.verdict = ""
	s.now = func() time.Time { return time.Now().Add(time.Minute) }
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if d, _ = readDecision(ctx, pr, "opaque"); d.Hold != "approval" || d.Wait != nil {
		t.Fatalf("the pass opens the approval hold for the synthesized head: %+v", d)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "approval" || !strings.Contains(it.Detail, "批准凭据") {
		t.Fatalf("the hold must expose the missing approval evidence after CI passes: %+v %v", it, err)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: "opaque", Head: syn}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the fresh approval of the exact synthesized head merges: %+v", f)
	}
}

// A gate wait that exhausts its polling budget pauses with the gate
// marker intact, and the resume re-enters the gate — never straight into
// the approval hold: while the CI is still pending the candidate waits on
// a fresh schedule, and only a pass on that schedule opens the approval.
func TestApprovalGatePauseKeepsGateAndResumeReenters(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	h := gate(t, s, f)
	h.pendingText = "GitHub 合并状态待定（mergeStateStatus=UNKNOWN）"
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	advanceClock(t, s, 73*time.Minute)
	for n := 1; n <= maxCIWaitCount; n++ {
		if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
			t.Fatal(err, job)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Wait == nil || !d.Wait.isCI() || !d.Wait.Approval || d.Wait.Count != n+1 {
			t.Fatalf("approval gate poll %d should count on the CI schedule: %+v", n, d.Wait)
		}
		advanceClock(t, s, waitBackoff(n+1, "checks")+time.Second)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "paused" || d.Delivery == nil || d.Delivery.Pending != "gate" || d.Wait == nil {
		t.Fatalf("the exhausted gate wait pauses with the gate marker intact: %+v", d)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	// Resume with the CI still pending: the gate re-reads and waits again —
	// no approval hold, no merge.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "已确认，继续等待 CI"}); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "blocked" || d.Delivery == nil || d.Delivery.Pending != "gate" || d.Wait == nil {
		t.Fatalf("the resumed gate re-reads a pending CI and waits again: %+v", d)
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
	// The pass on the fresh schedule opens the approval hold.
	h.verdict = ""
	advanceClock(t, s, 17*time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || d.Wait != nil || d.Delivery.Pending != "" {
		t.Fatalf("the pass after the resumed gate opens the approval hold: %+v", d)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the approval of the exact candidate merges: %+v", f)
	}
}

// An explicit human pause also keeps the pending gate marker: the resume
// re-enters the gate and waits again while the CI is still pending instead
// of opening the approval hold.
func TestApprovalGateHumanPauseKeepsGateAndResumeReenters(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "pause", Text: "暂停检查"}); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "paused" || d.Delivery == nil || d.Delivery.Pending != "gate" {
		t.Fatalf("a human pause keeps the pending gate marker: %+v", d)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "继续等待 CI"}); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "blocked" || d.Delivery == nil || d.Delivery.Pending != "gate" || d.Wait == nil {
		t.Fatalf("the resumed gate re-reads a pending CI and waits again: %+v", d)
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
	h.verdict = ""
	advanceClock(t, s, time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || d.Wait != nil || d.Delivery.Pending != "" {
		t.Fatalf("the pass after the paused gate's resume opens approval: %+v", d)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the approval of the exact candidate merges: %+v", f)
	}
}

// A gate that is still pending after the resume waits on a fresh schedule;
// when the later poll finds a failure it enters the repair loop with no
// approval notice.
func TestApprovalGateResumePendingThenFailureEntersRepair(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	exhaustApprovalGate(t, s, j)
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "paused" {
		t.Fatalf("the exhausted gate wait pauses: %+v", d)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "blocked" || d.Delivery == nil || d.Delivery.Pending != "gate" || d.Wait == nil {
		t.Fatalf("the resume re-enters the gate while CI is still pending: %+v", d)
	}
	h.verdict = "failed"
	advanceClock(t, s, time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "" || d.Delivery != nil || d.CIFixes != 1 || d.Handoff == nil || f.merges != 0 {
		t.Fatalf("the later failed poll returns the round to repair, never approval: %+v", d)
	}
}

// The classic-protection read ambiguity carries its desensitized,
// actionable reason into the wait, the polling pause and the resumed wait
// — never the generic merge-readiness text.
func TestApprovalGateUnreadableProtectionReasonSurvivesPause(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	const reason = "分支保护要求的必需检查尚未上报，且当前凭据无权读取经典分支保护的必需检查清单（该读取需要 admin 权限）；请核对凭据权限后恢复，或等待检查上报后自动继续"
	h := gate(t, s, f)
	h.pendingText = reason
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if !strings.Contains(d.Detail, reason) || strings.Contains(d.Detail, "合并状态尚未就绪") {
		t.Fatalf("the gate wait carries the actionable classic-protection reason: %q", d.Detail)
	}
	exhaustApprovalGate(t, s, j)
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "paused" || !strings.Contains(d.Detail, reason) || strings.Contains(d.Detail, "合并状态尚未就绪") {
		t.Fatalf("the polling pause keeps the actionable classic-protection reason: %q", d.Detail)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "已核对权限，继续"}); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "blocked" || !strings.Contains(d.Detail, reason) {
		t.Fatalf("the resumed wait still states the actionable reason: %q", d.Detail)
	}
}

// A resume whose gate re-read finds a failed CI enters the existing repair
// loop — the round returns to the Lead with its diagnosis, never an
// approval notice.
func TestApprovalGateResumeWithCIFailureEntersRepair(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	exhaustApprovalGate(t, s, j)
	h.verdict = "failed"
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "" || d.Delivery != nil || d.CIFixes != 1 || d.Handoff == nil {
		t.Fatalf("the resumed gate's failed verdict returns the round to repair: %+v", d)
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
}

// A candidate that went stale while its gate wait was paused never reaches
// the approval hold through the resume: an edited issue withdraws the round
// at the resume itself, and a moved base is caught by the gate's freshness
// re-verification and parked for one mechanical re-check.
func TestApprovalGateResumeStaleCandidatesNeverReachApproval(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	gate(t, s, f)
	ctx := t.Context()

	// An edited issue: the resume refuses the stale basis outright.
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	exhaustApprovalGate(t, s, j)
	f.issues[0].Body = "changed requirement"
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold == "approval" || d.Delivery != nil || f.merges != 0 {
		t.Fatalf("a stale issue never resumes into approval: %+v", d)
	}

	// An advanced base with an intact issue: the resumed gate passes the
	// CI re-read but its freshness check parks the candidate for one
	// mechanical re-verification instead of opening the approval hold.
	s2, f2, pr2, _ := setup(t, true)
	h2 := gate(t, s2, f2)
	j2, r2 := ready(t, s2)
	if err := s2.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	exhaustApprovalGate(t, s2, j2)
	h2.verdict = ""
	advance(t, f2, pr2, "base0", "0")
	if err := s2.Act(ctx, p.Action{Project: pr2.Name, Issue: j2.Issue.ID, Action: "resume", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
	d2, _ := readDecision(ctx, pr2, j2.Issue.ID)
	if d2.Hold != "queue" || d2.Lane == nil || d2.Delivery != nil || f2.merges != 0 {
		t.Fatalf("a base advanced behind the gate parks for re-verification, never into approval: %+v", d2)
	}
}

// The paused gate survives a restart: the resumed Server re-enters the
// gate through the persisted record, and the pass opens the approval hold.
func TestApprovalGatePauseSurvivesRestart(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, true)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	exhaustApprovalGate(t, s, j)
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	h.verdict = ""
	if err := s2.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || d.Wait != nil || d.Delivery.Pending != "" {
		t.Fatalf("the restarted resume re-enters the gate and the pass opens approval: %+v", d)
	}
	if err := s2.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the approval of the exact candidate merges after the restart: %+v", f)
	}
}

// A first gate read that refuses deterministically — a non-transient 403 —
// never lets a pause/resume bypass the CI gate: the refusal rests the
// candidate with the gate marker intact, so the resume re-enters the gate
// and only a real pass opens the approval hold.
func TestApprovalGate403RefusalKeepsGateAcrossPauseResume(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	h := gate(t, s, f)
	h.verdict = "forbidden"
	ctx := t.Context()
	j, r := ready(t, s)
	// The refusal surfaces to the caller with its real cause; the persisted
	// state below is what the contract rests on.
	if err := s.Finish(ctx, j.Claim, r); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("the refusal surfaces its real cause: %v", err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "needs_input" || d.Delivery == nil || d.Delivery.Pending != "gate" || d.Wait != nil {
		t.Fatalf("a deterministic gate-read refusal rests the candidate with the gate marker and no stale wait: %+v", d)
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
	// Pause and resume: the marker forces the gate re-read — still refused,
	// never an approval.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "pause", Text: "先暂停"}); err != nil {
		t.Fatal(err)
	}
	// The refusal surfaces from the re-read with its real cause.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "继续"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("the resumed gate re-read refuses again with its cause: %v", err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "needs_input" || d.Delivery == nil || d.Delivery.Pending != "gate" || d.Wait != nil || f.merges != 0 {
		t.Fatalf("the resume re-enters the gate instead of opening approval: %+v", d)
	}
	// The verdict clears: the same resume path finally opens the approval.
	h.verdict = ""
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "pause", Text: "再暂停"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || d.Wait != nil || d.Delivery.Pending != "" {
		t.Fatalf("the cleared verdict lets the resumed gate open approval: %+v", d)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the approval of the exact candidate merges: %+v", f)
	}
}

// Human feedback that arrives while a gated candidate sits paused keeps
// its power to invalidate: the resume never re-certifies the candidate's
// read baseline ahead of the gate, so the stale candidate is withdrawn —
// never carried into approval by the CI pass. Without new feedback the
// same resume re-enters the gate and the pass opens the approval.
func TestApprovalGateResumeWithFeedbackDuringPauseInvalidates(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "pause", Text: "暂停一下"}); err != nil {
		t.Fatal(err)
	}
	// Control: resume without new feedback re-enters the gate and the pass
	// opens the approval — the candidate's freshness survived the pause.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "继续等待"}); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "blocked" || d.Delivery == nil || d.Delivery.Pending != "gate" {
		t.Fatalf("a resume without new feedback re-enters the gate: %+v", d)
	}
	h.verdict = ""
	advanceClock(t, s, time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "approval" || d.Delivery == nil {
		t.Fatalf("the untouched candidate reaches approval on the CI pass: %+v", d)
	}
	if err := s.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: j.Issue.ID, Head: r.Head}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || !f.issues[0].Closed {
		t.Fatalf("the approval merges: %+v", f)
	}

	// The F7 path: feedback arrives while the gate wait of a fresh round
	// sits paused and the CI then passes; the resume must withdraw the stale
	// candidate instead of re-certifying it into the gate's approval.
	s2, f2, pr2, _ := setup(t, true)
	h2 := gate(t, s2, f2)
	ctx2 := t.Context()
	j2, r2 := ready(t, s2)
	if err := s2.Finish(ctx2, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	if err := s2.Act(ctx2, p.Action{Project: pr2.Name, Issue: j2.Issue.ID, Action: "pause", Text: "暂停一下"}); err != nil {
		t.Fatal(err)
	}
	addFeedback(f2, j2.Issue.ID, "需求变了，请改用另一种方案")
	h2.verdict = ""
	if err := s2.Act(ctx2, p.Action{Project: pr2.Name, Issue: j2.Issue.ID, Action: "resume", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
	d2, _ := readDecision(ctx2, pr2, j2.Issue.ID)
	if d2.Hold == "approval" || d2.Delivery != nil || f2.merges != 0 || d2.Handoff == nil || d2.Handoff.Reason != commentArrived {
		t.Fatalf("feedback that arrived during the pause invalidates the candidate: %+v", d2)
	}
}

// A deterministic refusal discovered by a due gate re-read — not only the
// first publish-time read — also rests with the gate marker and clears the
// spent wait, and the resumed gate still never opens an approval.
func TestApprovalGateRecoveryRefusalRestsWithGateMarker(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	h.verdict = "forbidden"
	advanceClock(t, s, time.Minute)
	if job, err := s.Claim(ctx); err == nil || !strings.Contains(err.Error(), "403") || job.Claim != "" {
		t.Fatalf("the due gate re-read surfaces its deterministic refusal: %v %+v", err, job)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "needs_input" || d.Delivery == nil || d.Delivery.Pending != "gate" || d.Wait != nil || f.merges != 0 {
		t.Fatalf("the deterministic recovery refusal rests with the gate marker and no wait: %+v", d)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "pause", Text: "先暂停"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "继续"}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("the resumed gate re-read refuses again with its cause: %v", err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "needs_input" || d.Delivery == nil || d.Delivery.Pending != "gate" || f.merges != 0 {
		t.Fatalf("the resumed recovery gate never opens approval on a refusal: %+v", d)
	}
}

// Polling exhaustion is the other path into a paused gate: feedback that
// arrives while it is paused invalidates the candidate on resume even when
// the hosted CI would pass, exactly like an explicit human pause.
func TestApprovalGatePollingPauseWithFeedbackInvalidates(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	exhaustApprovalGate(t, s, j)
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold != "paused" || d.Delivery == nil || d.Delivery.Pending != "gate" || d.Wait == nil {
		t.Fatalf("the exhausted gate wait pauses with the gate marker: %+v", d)
	}
	addFeedback(f, j.Issue.ID, "暂停期间补充新要求")
	h.verdict = ""
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", Text: "继续"}); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if d.Hold == "approval" || d.Delivery != nil || d.Handoff == nil || d.Handoff.Reason != commentArrived || f.merges != 0 {
		t.Fatalf("feedback during the automatic pause invalidates the candidate on resume: %+v", d)
	}
}

// Feedback that arrives while the gate is actively waiting is caught by the
// resumed gate's own freshness check on the pass, never carried into
// approval.
func TestApprovalGateFeedbackDuringActiveWaitReturnsToLead(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	h := gate(t, s, f)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	addFeedback(f, j.Issue.ID, "等待 CI 期间的新反馈")
	h.verdict = ""
	advanceClock(t, s, time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Hold == "approval" || d.Delivery != nil || d.Handoff == nil || d.Handoff.Reason != commentArrived || f.merges != 0 {
		t.Fatalf("feedback during the active gate wait returns the stale candidate to the Lead: %+v", d)
	}
}
