package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// manualAuditLogs reads one issue's audit records of a kind through the
// ordinary query path, so the tests assert what a console/export reader sees.
func manualAuditLogs(t *testing.T, s *Server, project, issue, kind string) []p.Event {
	t.Helper()
	es, err := s.LogsQuery(context.Background(), p.LogQuery{Project: project, Issue: issue, Kind: kind})
	if err != nil {
		t.Fatal(err)
	}
	return es
}

// A successful approval and a stale-candidate refusal are distinguishable:
// the refusal names its cause and the candidate it was compared against,
// the accepted decision names the seen head and its entry/actor/request id.
func TestManualAuditApproveAcceptedVsStaleDistinct(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatal("manual gate merged before approval")
	}
	stale := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: "stalehead",
		Source: "web", Actor: "web:basic:alice", RequestID: "req-stale"}
	if err := s.Act(ctx, stale); err == nil || !strings.Contains(err.Error(), "approval requires") {
		t.Fatalf("stale approval must refuse: %v", err)
	}
	es := manualAuditLogs(t, s, pr.Name, j.Issue.ID, "approve")
	if len(es) != 1 {
		t.Fatalf("stale approval audit count = %d, want 1: %+v", len(es), es)
	}
	e := es[0]
	if e.Role != "human" || e.Agent != "operator" || e.Candidate != "stalehead" || e.Audit == nil {
		t.Fatalf("stale audit identity: %+v", e)
	}
	if e.Audit.Source != "web" || e.Audit.Actor != "web:basic:alice" || e.Audit.RequestID != "req-stale" ||
		e.Audit.Entry != "web_actions" || e.Audit.Outcome != "rejected" {
		t.Fatalf("stale audit facts: %+v", e.Audit)
	}
	if !strings.Contains(e.Audit.Reason, "approval requires") || !strings.Contains(e.Audit.Effect, r.Head) {
		t.Fatalf("stale refusal must name its reason and current candidate: %+v", e.Audit)
	}

	ok := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-ok"}
	if err := s.Act(ctx, ok); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("accepted approval must deliver once: %+v", f)
	}
	es = manualAuditLogs(t, s, pr.Name, j.Issue.ID, "approve")
	if len(es) != 2 {
		t.Fatalf("approval audit count = %d, want 2: %+v", len(es), es)
	}
	var accepted, rejected *p.Event
	for i := range es {
		switch es[i].Audit.Outcome {
		case "accepted":
			accepted = &es[i]
		case "rejected":
			rejected = &es[i]
		}
	}
	if accepted == nil || rejected == nil || accepted.ID == rejected.ID {
		t.Fatalf("accepted/rejected must be distinct records: %+v", es)
	}
	if accepted.Candidate != r.Head || accepted.Text != r.Head || accepted.Audit.RequestID != "req-ok" ||
		accepted.Audit.Outcome != "accepted" || !strings.Contains(accepted.Audit.Effect, r.Head) {
		t.Fatalf("accepted approval facts: %+v %+v", accepted, accepted.Audit)
	}
	if rejected.Audit.Outcome != "rejected" || rejected.Audit.RequestID != "req-stale" {
		t.Fatalf("rejected record lost: %+v", rejected.Audit)
	}
}

// A repeated Web reply with the same request id keeps one audit record and
// one comment (the real host dedupes the comment by request id; the
// fixture also proves the audit receipt is not duplicated).
func TestManualAuditReplaySameRequestIsOneRecord(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "请补一个回归测试",
		RequestID: "req-reply-1", Source: "web", Actor: "web:basic:alice"}
	if err := s.auditAction(a, "accepted", "", "补充要求已记录；答复已投递"); err != nil {
		t.Fatal(err)
	}
	if err := s.auditAction(a, "accepted", "", "补充要求已记录；答复已投递"); err != nil {
		t.Fatal(err)
	}
	es := manualAuditLogs(t, s, pr.Name, j.Issue.ID, "reply")
	if len(es) != 1 {
		t.Fatalf("replayed audit must be one receipt: %+v", es)
	}
	// The same ID with a differing authored fact is a loud conflict, never
	// a silent replacement.
	if err := s.auditAction(a, "accepted", "", "另一结果"); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("conflicting replay must fail: %v", err)
	}
}

// Body decisions bind the seen proposal version: a stale digest records a
// rejection without a body write, accept/reject record the reason and the
// exact effect, and a lost write receipt is visible as unknown until the
// read-back reconciliation completes it without a second write.
func TestManualAuditBodyDecisionStaleAndLostReceipt(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")

	stale := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "adopt_body", Digest: "stale-digest",
		RequestID: "req-body-stale", Source: "web", Actor: "web:basic:alice"}
	if err := s.Act(ctx, stale); err == nil || !strings.Contains(err.Error(), "提案已更新") {
		t.Fatalf("stale proposal must refuse: %v", err)
	}
	if f.edits != 0 {
		t.Fatalf("stale proposal wrote the body: %d", f.edits)
	}
	es := manualAuditLogs(t, s, pr.Name, j.Issue.ID, "adopt_body")
	if len(es) != 1 || es[0].Audit == nil || es[0].Audit.Outcome != "rejected" ||
		es[0].Audit.Version != "stale-digest" || es[0].Audit.RequestID != "req-body-stale" ||
		es[0].Audit.Source != "web" || es[0].Audit.Actor != "web:basic:alice" ||
		es[0].Audit.Entry != "web_body" || !strings.Contains(es[0].Audit.Effect, openProposalID(t, s, pr, j.Issue.ID)) {
		t.Fatalf("stale body decision audit: %+v %+v", es, es[0].Audit)
	}

	// A lost write receipt: the edit lands, its response is lost, read-back
	// confirms it, and the audit carries both the instruction and the
	// verified applied outcome — one write, no blind retry.
	f.loseEdit = true
	id := openProposalID(t, s, pr, j.Issue.ID)
	adoptReq := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "adopt_body", Digest: id,
		RequestID: "req-body-adopt", Source: "web", Actor: "web:basic:alice"}
	if err := s.Act(ctx, adoptReq); err != nil {
		t.Fatal(err)
	}
	if f.edits != 1 {
		t.Fatalf("lost receipt must not rewrite blindly: edits=%d", f.edits)
	}
	es = manualAuditLogs(t, s, pr.Name, j.Issue.ID, "adopt_body")
	var outcomes []string
	for _, e := range es {
		if e.Audit != nil && e.Audit.RequestID == "req-body-adopt" {
			outcomes = append(outcomes, e.Audit.Outcome)
		}
	}
	if strings.Join(outcomes, ",") != "accepted,applied" {
		t.Fatalf("lost receipt history = %v, want accepted,applied", outcomes)
	}
	if got, _ := f.Get(ctx, j.Issue.ID); got.Body != "new body" {
		t.Fatalf("body not applied: %q", got.Body)
	}
	f.loseEdit = false

	// A rejection decision records the proposer's own reason and leaves the
	// body unchanged; its seen version is the proposal token it bound.
	cur, _ := f.Get(ctx, j.Issue.ID)
	propose(t, s, j.Claim, digest(cur), "work", "body to reject")
	rejID := openProposalID(t, s, pr, j.Issue.ID)
	rej := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reject_body", Digest: rejID,
		Text: "理由：范围超出本轮", RequestID: "req-body-reject", Source: "feishu",
		Actor: "feishu:ou_a", MessageID: "om_card_1"}
	if err := s.Act(ctx, rej); err != nil {
		t.Fatal(err)
	}
	es = manualAuditLogs(t, s, pr.Name, j.Issue.ID, "reject_body")
	if len(es) != 1 {
		t.Fatalf("reject body audit count = %d: %+v", len(es), es)
	}
	e := es[0]
	if e.Audit.Outcome != "accepted" || e.Audit.Version != rejID || e.Audit.Version != e.Text ||
		!strings.Contains(e.Audit.Reason, "范围超出本轮") || e.Audit.Source != "feishu" ||
		e.Audit.Entry != "feishu_card" || e.Audit.Actor != "feishu:ou_a" || e.Audit.MessageID != "om_card_1" ||
		!strings.Contains(e.Audit.Effect, "拒绝") {
		t.Fatalf("reject body audit: %+v %+v", e, e.Audit)
	}
	if got, _ := f.Get(ctx, j.Issue.ID); got.Body != "new body" {
		t.Fatalf("rejection changed the body: %q", got.Body)
	}
}

// Unresolved body write outcomes stay visible as unknown and the next
// explicit confirmation reconciles by reading the actual body, never by a
// second write.
func TestManualAuditBodyDecisionUnknownThenReconciled(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "reconciled body")
	f.loseEdit = true
	f.failGetAfterEdit = true // the write lands, the confirming read fails once
	id := openProposalID(t, s, pr, j.Issue.ID)
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "adopt_body", Digest: id,
		RequestID: "req-unknown", Source: "web", Actor: "web:basic:alice"}
	if err := s.Act(ctx, a); err == nil || !strings.Contains(err.Error(), "未确认") {
		t.Fatalf("unconfirmed write must surface: %v", err)
	}
	if f.edits != 1 {
		t.Fatalf("edits = %d, want 1", f.edits)
	}
	es := manualAuditLogs(t, s, pr.Name, j.Issue.ID, "adopt_body")
	var unknown *p.Event
	for i := range es {
		if es[i].Audit != nil && es[i].Audit.Outcome == "unknown" {
			unknown = &es[i]
		}
	}
	if unknown == nil || unknown.Audit.Reason == "" || !strings.Contains(unknown.Audit.Effect, "核对") {
		t.Fatalf("unknown outcome must be visible with cause and next check: %+v", es)
	}
	// Confirm again with a fresh request: the read-back sees the body
	// applied, completes bookkeeping, and never writes a second time.
	f.failGetAfterEdit = false
	f.loseEdit = false
	confirm := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "adopt_body", Digest: id,
		RequestID: "req-confirm", Source: "web", Actor: "web:basic:alice"}
	if err := s.Act(ctx, confirm); err != nil {
		t.Fatal(err)
	}
	if f.edits != 1 {
		t.Fatalf("reconciliation wrote the body again: edits=%d", f.edits)
	}
	es = manualAuditLogs(t, s, pr.Name, j.Issue.ID, "adopt_body")
	foundApplied := false
	for _, e := range es {
		if e.Audit != nil && e.Audit.RequestID == "req-confirm" && e.Audit.Outcome == "applied" {
			foundApplied = true
		}
	}
	if !foundApplied {
		t.Fatalf("the confirmation's verified outcome is recorded: %+v", es)
	}
}

// Unrouted channel records carry only known facts (no inferred project or
// issue), stay out of issue-scoped queries, surface in the global query,
// and their archive-scoped replays/conflicts follow the shared entry.
func TestAuditEntryScopeAndRedaction(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	ctx := t.Context()
	ev := p.Event{
		Role: "connector", Agent: "feishu", Kind: "channel",
		Text: "ignored foreign chat",
		Audit: &p.Audit{
			Source: "feishu", Entry: "feishu_webhook", Actor: "\x00feishu:ou_x\n",
			RequestID: "evt-1", MessageID: "om_1", Outcome: "ignored",
			Reason: "token=secret-value\nunauthorized", Effect: "no route; next check none",
		},
	}
	before := *ev.Audit
	if err := s.RecordAudit(ctx, ev); err != nil {
		t.Fatal(err)
	}
	// The caller's payload is not mutated by the server's normalization.
	if *ev.Audit != before {
		t.Fatalf("caller audit payload was rewritten: %+v", ev.Audit)
	}
	// Replay with a different time dedupes by the authored facts.
	replay := ev
	replay.Time = time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	if err := s.RecordAudit(ctx, replay); err != nil {
		t.Fatal(err)
	}
	all, err := s.LogsQuery(ctx, p.LogQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var got *p.Event
	for i := range all {
		if all[i].Role == "connector" && all[i].Agent == "feishu" {
			if got != nil {
				t.Fatalf("unrouted replay duplicated: %+v", all)
			}
			got = &all[i]
		}
	}
	if got == nil || got.Project != "" || got.Issue != "" || got.Audit == nil {
		t.Fatalf("unrouted audit missing or invented scope: %+v", got)
	}
	if got.Audit.Actor != "feishu:ou_x" || strings.Contains(got.Audit.Reason, "secret-value") ||
		!strings.Contains(got.Audit.Reason, "unauthorized") || strings.ContainsAny(got.Audit.Actor, "\x00\n") {
		t.Fatalf("unrouted audit not normalized/redacted: %+v", got.Audit)
	}
	// Issue-scoped and project-scoped queries never claim the unrouted fact.
	if es := manualAuditLogs(t, s, pr.Name, "opaque", "channel"); len(es) != 0 {
		t.Fatalf("issue query claimed unrouted record: %+v", es)
	}
	if es, err := s.LogsQuery(ctx, p.LogQuery{Project: pr.Name}); err != nil || len(es) != 0 {
		t.Fatalf("project query claimed unknown-project record: %v %+v", err, es)
	}
	// A known-project-only record is visible to that project's unscoped
	// query but still not to any issue query.
	partial := p.Event{Project: pr.Name, Role: "connector", Agent: "feishu", Kind: "channel",
		Audit: &p.Audit{Source: "feishu", Outcome: "received", RequestID: "evt-2"}}
	if err := s.RecordAudit(ctx, partial); err != nil {
		t.Fatal(err)
	}
	if es, err := s.LogsQuery(ctx, p.LogQuery{Project: pr.Name}); err != nil || len(es) != 1 {
		t.Fatalf("project query missing known-project fact: %v %+v", err, es)
	}
	if es := manualAuditLogs(t, s, pr.Name, "opaque", "channel"); len(es) != 0 {
		t.Fatalf("issue query claimed project-only record: %+v", es)
	}
	// Invalid identifiers/scope are rejected before any record is written.
	if err := s.RecordAudit(ctx, p.Event{Issue: "x", Kind: "channel"}); err == nil {
		t.Fatal("issue without project must be refused")
	}
	if err := s.RecordAudit(ctx, p.Event{ID: "../x", Kind: "channel"}); err == nil {
		t.Fatal("unsafe event ID must be refused")
	}
	// Records survive restart through the ordinary archive root.
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: &fixture{}}, false)
	if err != nil {
		t.Fatal(err)
	}
	all2, err := s2.LogsQuery(ctx, p.LogQuery{})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range all2 {
		if e.Role == "connector" && e.Agent == "feishu" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("restart lost unrouted audit records: %d %+v", n, all2)
	}
	// The legacy audit entry stays in the same top-level layout that the
	// archive sweep and online name rule accept.
	if _, err := os.Stat(filepath.Join(root, "auditlog")); err != nil {
		t.Fatalf("unrouted audit directory missing: %v", err)
	}
}

// A scoped audit record travels through the normal archive lifecycle and
// an archived replay is still a receipt, never a duplicate or a rewrite.
func TestAuditScopedArchiveReplay(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := finishIssue(t, s, f)
	base := s.now()
	ev := p.Event{ID: "audit-route-1", Role: "connector", Agent: "feishu", Kind: "channel", Project: pr.Name, Issue: j.Issue.ID,
		Text: "route", Audit: &p.Audit{Source: "feishu", Actor: "feishu:ou_a", RequestID: "evt-route",
			MessageID: "om_route", Outcome: "routed"}}
	if _, err := s.LogsQuery(ctx, p.LogQuery{Project: pr.Name, Issue: j.Issue.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordAudit(ctx, ev); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(ctx)
	if n := onlineEventCount(t, s, pr.Name, j.Issue.ID); n != 0 {
		t.Fatalf("audit record stayed online after archive: %d", n)
	}
	if err := s.RecordAudit(ctx, ev); err != nil {
		t.Fatalf("archived replay must dedupe: %v", err)
	}
	if n := onlineEventCount(t, s, pr.Name, j.Issue.ID); n != 0 {
		t.Fatalf("archived replay wrote an online copy: %d", n)
	}
	conflict := ev
	conflict.Audit = &p.Audit{Source: "feishu", Actor: "feishu:ou_a", RequestID: "evt-route",
		MessageID: "om_route", Outcome: "failed"}
	if err := s.RecordAudit(ctx, conflict); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("archived conflicting replay must fail: %v", err)
	}
}
