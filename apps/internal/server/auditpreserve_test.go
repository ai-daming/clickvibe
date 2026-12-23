package server

// Failure-path tests for the shared durable audit preservation and
// recovery facility (#706): every audit write says whether it is archived,
// preserved pending or unpreserved; an archive failure keeps the exact
// canonical fact across restart; recovery replays only the audit record,
// idempotently even after a crash between archive success and spool
// cleanup; and the public gap view stays bounded, redacted and scope-true.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func auditTestEvent(issue, reqID string) p.Event {
	return p.Event{
		Project: "demo", Issue: issue, Candidate: "head-1",
		Role: "connector", Agent: "feishu", Kind: "channel", To: "reply_segment",
		Text: "channel reply",
		Audit: &p.Audit{
			Source: "feishu", Entry: "reply_segment", Actor: "feishu:ou_a",
			RequestID: reqID, MessageID: "om_1", Version: "v1",
			Outcome: "sent", Reason: "token=secret-value", Effect: "segment 1/1",
		},
	}
}

// blockArchiveDir makes one issue's online event directory unwritable in
// a portable way: a regular file occupies the directory path so MkdirAll
// fails, while the server's temp and spool roots stay usable.
func blockArchiveDir(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func unblockArchiveDir(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestAuditPreserveArchivedUnpreservedAndCancelled(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()

	e := auditTestEvent("opaque", "req-ok")
	// A canceled request must not skip its audit fact: local archive
	// writes ignore caller cancellation.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	res := s.PreserveAudit(canceled, e)
	if res.Outcome != p.AuditArchived || res.EventID == "" || res.Diagnostic != "" {
		t.Fatalf("canceled request audit result = %+v, want archived", res)
	}
	if st := s.AuditPreservationStatus(ctx); !st.Complete || st.Pending != 0 || len(st.Gaps) != 0 {
		t.Fatalf("archived audit leaves no gap: %+v", st)
	}
	es := manualAuditLogs(t, s, pr.Name, "opaque", "channel")
	if len(es) != 1 || es[0].ID != res.EventID || es[0].Audit == nil {
		t.Fatalf("archived audit not queryable once: %+v", es)
	}
	if !strings.Contains(es[0].Audit.Reason, "[redacted]") || strings.Contains(es[0].Audit.Reason, "secret-value") {
		t.Fatalf("archived audit not redacted: %+v", es[0].Audit)
	}

	// Exact replay (even with a later clock) is archived/deduped, never a
	// second record; legacy RecordAudit stays nil for that receipt.
	replay := e
	replay.Time = time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	if res := s.PreserveAudit(ctx, replay); res.Outcome != p.AuditArchived || res.EventID == "" {
		t.Fatalf("replay result = %+v, want archived", res)
	}
	replay.ID = es[0].ID
	if err := s.RecordAudit(ctx, replay); err != nil {
		t.Fatalf("archived replay through RecordAudit: %v", err)
	}
	if es = manualAuditLogs(t, s, pr.Name, "opaque", "channel"); len(es) != 1 {
		t.Fatalf("replay duplicated audit: %+v", es)
	}

	// Same ID with a differing authored fact is unpreserved and loud; it
	// never overwrites or creates a pending duplicate.
	conflict := e
	conflict.ID = es[0].ID
	conflict.Audit = &p.Audit{Source: "feishu", Entry: "reply_segment", RequestID: "req-ok", Outcome: "failed"}
	res = s.PreserveAudit(ctx, conflict)
	if res.Outcome != p.AuditUnpreserved || !strings.Contains(res.Diagnostic, "conflict") {
		t.Fatalf("conflict result = %+v, want unpreserved conflict", res)
	}
	if err := s.RecordAudit(ctx, conflict); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("legacy record conflict must fail: %v", err)
	}
	// Invalid scope/ID validation is unpreserved, not a silent pending.
	if res := s.PreserveAudit(ctx, p.Event{Issue: "opaque", Kind: "channel"}); res.Outcome != p.AuditUnpreserved || res.Diagnostic == "" {
		t.Fatalf("invalid scope result = %+v", res)
	}
	if st := s.AuditPreservationStatus(ctx); !st.Complete || st.Pending != 0 {
		t.Fatalf("failed/conflicting writes must not leave pending: %+v", st)
	}
}

func TestAuditPreservePendingRestartRecoverAndReplay(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	issue := "opaque"
	blocker := s.logdir(pr.Name, issue)
	blockArchiveDir(t, blocker)

	e := auditTestEvent(issue, "req-pending")
	res := s.PreserveAudit(ctx, e)
	if res.Outcome != p.AuditPreservedPending || res.EventID == "" || res.Diagnostic == "" {
		t.Fatalf("blocked archive result = %+v, want preserved_pending", res)
	}
	if strings.Contains(res.Diagnostic, "secret-value") || strings.Contains(res.Diagnostic, root) {
		t.Fatalf("pending diagnostic leaked secret/path: %q", res.Diagnostic)
	}
	st := s.AuditPreservationStatus(ctx)
	if st.Complete || st.Pending != 1 || len(st.Gaps) != 1 || st.Truncated {
		t.Fatalf("pending status = %+v, want one gap", st)
	}
	gap := st.Gaps[0]
	if gap.Scope != pr.Name+"#"+issue || gap.EventID != res.EventID || gap.Reason == "" {
		t.Fatalf("pending gap identity = %+v", gap)
	}
	if strings.Contains(gap.Reason, "secret-value") || strings.Contains(gap.Reason, root) || len([]rune(gap.Reason)) > auditGapReasonMax {
		t.Fatalf("pending gap reason not bounded/redacted: %q", gap.Reason)
	}

	// Exact replay while still blocked is one pending record; a differing
	// same-ID fact is refused without overwriting the preserved original.
	replay := e
	replay.Time = time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	if r := s.PreserveAudit(ctx, replay); r.Outcome != p.AuditPreservedPending || r.EventID != res.EventID {
		t.Fatalf("pending replay result = %+v", r)
	}
	conflict := e
	conflict.ID = res.EventID
	conflict.Audit = &p.Audit{Source: "feishu", Entry: "reply_segment", RequestID: "req-pending", Outcome: "failed"}
	if r := s.PreserveAudit(ctx, conflict); r.Outcome != p.AuditUnpreserved || !strings.Contains(r.Diagnostic, "conflict") {
		t.Fatalf("pending conflict result = %+v", r)
	}
	if st := s.AuditPreservationStatus(ctx); st.Pending != 1 {
		t.Fatalf("replay/conflict changed pending count: %+v", st)
	}

	// A restarted process still sees the preserved fact as readable: its
	// canonical event, ID, time and redacted payload survive the restart
	// while the archive is still unavailable.
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	st = s2.AuditPreservationStatus(ctx)
	if st.Pending != 1 || len(st.Gaps) != 1 || st.Gaps[0].EventID != res.EventID || st.Gaps[0].Scope != pr.Name+"#"+issue {
		t.Fatalf("restart lost pending fact: %+v", st)
	}
	raw, err := os.ReadFile(s2.auditSpoolPath(res.EventID))
	if err != nil {
		t.Fatal(err)
	}
	var rec preservedAudit
	if err = json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Event.ID != res.EventID || rec.Event.Audit == nil ||
		rec.Event.Audit.RequestID != "req-pending" || rec.Event.Audit.MessageID != "om_1" ||
		strings.Contains(rec.Event.Audit.Reason, "secret-value") || !strings.Contains(rec.Event.Audit.Reason, "[redacted]") ||
		rec.Event.Candidate != "head-1" || rec.Event.Project != pr.Name || rec.Event.Issue != issue {
		t.Fatalf("restarted pending fact not intact/redacted: %+v", rec.Event)
	}

	// Restoring the archive lets recovery supplement exactly one record.
	unblockArchiveDir(t, blocker)
	st = s2.RecoverAuditPreservation(ctx)
	if !st.Complete || st.Pending != 0 || len(st.Gaps) != 0 {
		t.Fatalf("recovery left gaps: %+v", st)
	}
	if _, err := os.Stat(s2.auditSpoolPath(res.EventID)); !os.IsNotExist(err) {
		t.Fatalf("recovered spool file still present: %v", err)
	}
	es := manualAuditLogs(t, s2, pr.Name, issue, "channel")
	if len(es) != 1 || es[0].ID != res.EventID || es[0].Audit == nil ||
		es[0].Audit.MessageID != "om_1" || es[0].Audit.RequestID != "req-pending" ||
		es[0].Candidate != "head-1" || strings.Contains(es[0].Audit.Reason, "secret-value") ||
		!strings.Contains(es[0].Audit.Reason, "[redacted]") {
		t.Fatalf("recovered audit content = %+v", es)
	}
	// Replays after recovery stay archived and write no second record.
	if r := s2.PreserveAudit(ctx, e); r.Outcome != p.AuditArchived || r.EventID != res.EventID {
		t.Fatalf("post-recovery replay = %+v", r)
	}
	if es = manualAuditLogs(t, s2, pr.Name, issue, "channel"); len(es) != 1 {
		t.Fatalf("post-recovery replay duplicated: %+v", es)
	}
}

func TestAuditRecoveryAfterArchiveSuccessButSpoolCleanupMissed(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	issue := "opaque"
	blocker := s.logdir(pr.Name, issue)
	blockArchiveDir(t, blocker)

	e := auditTestEvent(issue, "req-cleanup")
	res := s.PreserveAudit(ctx, e)
	if res.Outcome != p.AuditPreservedPending {
		t.Fatalf("preserve result = %+v", res)
	}
	raw, err := os.ReadFile(s.auditSpoolPath(res.EventID))
	if err != nil {
		t.Fatal(err)
	}
	var rec preservedAudit
	if err = json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	// Simulate the crash window where the archive write succeeded but the
	// pending copy was not cleaned up: the same canonical fact is now in
	// the authoritative archive while the spool file is still present.
	unblockArchiveDir(t, blocker)
	if err := s.writeAudit(rec.Event); err != nil {
		t.Fatal(err)
	}
	if st := s.AuditPreservationStatus(ctx); st.Pending != 1 || st.Complete {
		t.Fatalf("leftover pending copy must stay visible: %+v", st)
	}
	// Recovery recognizes the archived original, dedupes it, and only then
	// removes the pending copy.
	if st := s.RecoverAuditPreservation(ctx); st.Pending != 0 || !st.Complete {
		t.Fatalf("recovery after archive success failed: %+v", st)
	}
	if _, err := os.Stat(s.auditSpoolPath(res.EventID)); !os.IsNotExist(err) {
		t.Fatalf("spool copy not cleaned after archive confirmation: %v", err)
	}
	es := manualAuditLogs(t, s, pr.Name, issue, "channel")
	if len(es) != 1 || es[0].ID != res.EventID || es[0].Audit == nil || es[0].Audit.RequestID != "req-cleanup" {
		t.Fatalf("archive/cleanup recovery duplicated or lost fact: %+v", es)
	}
	// Further recovery rounds and replays are no-ops.
	for range 2 {
		if st := s.RecoverAuditPreservation(ctx); st.Pending != 0 || !st.Complete {
			t.Fatalf("repeat recovery changed state: %+v", st)
		}
	}
	if r := s.PreserveAudit(ctx, e); r.Outcome != p.AuditArchived || r.EventID != res.EventID {
		t.Fatalf("replay after cleanup = %+v", r)
	}
	if es = manualAuditLogs(t, s, pr.Name, issue, "channel"); len(es) != 1 {
		t.Fatalf("replay after cleanup duplicated: %+v", es)
	}
}

func TestAuditRecoveryArchiveDedupeAndConflictStayIdempotent(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := finishIssue(t, s, f)
	issue := j.Issue.ID
	base := s.now()
	ev := p.Event{
		ID: "audit-archived-1", Project: pr.Name, Issue: issue,
		Role: "connector", Agent: "feishu", Kind: "channel", To: "route",
		Audit: &p.Audit{Source: "feishu", Entry: "feishu_route",
			RequestID: "req-arch", MessageID: "om_arch", Outcome: "routed"},
	}
	if res := s.PreserveAudit(ctx, ev); res.Outcome != p.AuditArchived || res.EventID != ev.ID {
		t.Fatalf("initial archive result = %+v", res)
	}
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(ctx)
	if n := onlineEventCount(t, s, pr.Name, issue); n != 0 {
		t.Fatalf("audit event not packed into issue archive: %d", n)
	}

	// Archive temporarily unwritable: the same archived event is preserved
	// pending, then recovery dedupes against the archive without writing a
	// resurrected online copy.
	dir := s.logdir(pr.Name, issue)
	blockArchiveDir(t, dir)
	res := s.PreserveAudit(ctx, ev)
	if res.Outcome != p.AuditPreservedPending || res.EventID != ev.ID {
		t.Fatalf("archived replay while blocked = %+v", res)
	}
	unblockArchiveDir(t, dir)
	if st := s.RecoverAuditPreservation(ctx); st.Pending != 0 || !st.Complete {
		t.Fatalf("archive dedupe recovery failed: %+v", st)
	}
	if n := onlineEventCount(t, s, pr.Name, issue); n != 0 {
		t.Fatalf("recovery wrote online copy over archive: %d", n)
	}
	es := manualAuditLogs(t, s, pr.Name, issue, "channel")
	if len(es) != 1 || es[0].ID != ev.ID || es[0].Audit == nil || es[0].Audit.MessageID != "om_arch" {
		t.Fatalf("archive dedupe changed history: %+v", es)
	}

	// A differing same-ID fact preserved while blocked stays a loud,
	// bounded gap on recovery; the archived original is never overwritten.
	blockArchiveDir(t, dir)
	conflict := ev
	conflict.Audit = &p.Audit{Source: "feishu", Entry: "feishu_route",
		RequestID: "req-arch", MessageID: "om_arch", Outcome: "failed"}
	res = s.PreserveAudit(ctx, conflict)
	if res.Outcome != p.AuditPreservedPending || res.EventID != ev.ID {
		t.Fatalf("conflicting pending = %+v", res)
	}
	unblockArchiveDir(t, dir)
	st := s.RecoverAuditPreservation(ctx)
	if st.Pending != 1 || st.Complete || len(st.Gaps) != 1 ||
		!strings.Contains(st.Gaps[0].Reason, "conflict") {
		t.Fatalf("conflict recovery must stay visible as gap: %+v", st)
	}
	es = manualAuditLogs(t, s, pr.Name, issue, "channel")
	if len(es) != 1 || es[0].ID != ev.ID || es[0].Audit == nil || es[0].Audit.Outcome != "routed" {
		t.Fatalf("conflict recovery overwrote archive: %+v", es)
	}
}

func TestAuditRecordAuditLegacyReportsPreservedPending(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	blocker := s.logdir(pr.Name, "opaque")
	blockArchiveDir(t, blocker)
	e := auditTestEvent("opaque", "req-legacy-pending")
	if err := s.RecordAudit(ctx, e); err == nil || !strings.Contains(err.Error(), "保全待补") {
		t.Fatalf("legacy RecordAudit on blocked archive = %v, want preserved-pending error", err)
	}
	if st := s.AuditPreservationStatus(ctx); st.Pending != 1 || st.Complete {
		t.Fatalf("legacy RecordAudit did not preserve the fact: %+v", st)
	}
	unblockArchiveDir(t, blocker)
	if st := s.RecoverAuditPreservation(ctx); st.Pending != 0 || !st.Complete {
		t.Fatalf("legacy preserved fact not recovered: %+v", st)
	}
	if es := manualAuditLogs(t, s, pr.Name, "opaque", "channel"); len(es) != 1 || es[0].Audit == nil || es[0].Audit.RequestID != "req-legacy-pending" {
		t.Fatalf("legacy preserved fact not archived once: %+v", es)
	}
}

func TestAuditPreserveBothWritesFailIsExplicitUnpreserved(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	ctx := t.Context()
	issue := "opaque"
	blocker := s.logdir(pr.Name, issue)
	blockArchiveDir(t, blocker)
	// Make the spool directory unusable as well: neither the archive nor
	// durable preservation can hold the fact.
	spoolDir := s.auditSpoolDir()
	if err := os.RemoveAll(spoolDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(spoolDir, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := auditTestEvent(issue, "req-both-fail")
	res := s.PreserveAudit(ctx, e)
	if res.Outcome != p.AuditUnpreserved || res.EventID == "" || res.Diagnostic == "" {
		t.Fatalf("both-fail result = %+v, want unpreserved", res)
	}
	if strings.Contains(res.Diagnostic, "secret-value") || strings.Contains(res.Diagnostic, root) {
		t.Fatalf("unpreserved diagnostic leaked secret/path: %q", res.Diagnostic)
	}
	if err := s.RecordAudit(ctx, e); err == nil {
		t.Fatal("legacy RecordAudit must report the unpreserved fact")
	}
	st := s.AuditPreservationStatus(ctx)
	if st.Complete || st.Diagnostic == "" || st.Pending != 0 {
		t.Fatalf("unreadable spool status = %+v", st)
	}
	if strings.Contains(st.Diagnostic, root) || len([]rune(st.Diagnostic)) > 420 {
		t.Fatalf("spool status diagnostic not bounded/redacted: %q", st.Diagnostic)
	}
}

func TestAuditPreserveUnroutedScopesAndBoundedGaps(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	ctx := t.Context()
	auditlog := filepath.Join(root, auditLogDirName)
	blockArchiveDir(t, auditlog)

	const total = 25
	firstID := ""
	for i := 0; i < total; i++ {
		e := p.Event{
			Role: "connector", Agent: "feishu", Kind: "channel", To: "feishu_webhook",
			Text: "ignored foreign chat",
			Audit: &p.Audit{
				Source: "feishu", Entry: "feishu_webhook",
				RequestID: fmt.Sprintf("evt-%02d", i), Outcome: "ignored",
				Reason: "token=secret-value", Effect: "no route",
			},
		}
		res := s.PreserveAudit(ctx, e)
		if res.Outcome != p.AuditPreservedPending || res.EventID == "" {
			t.Fatalf("unrouted preserve %d = %+v", i, res)
		}
		if i == 0 {
			firstID = res.EventID
		}
	}
	st := s.AuditPreservationStatus(ctx)
	if st.Pending != total || st.Complete || len(st.Gaps) != auditGapLimit || !st.Truncated {
		t.Fatalf("bounded gap status = %+v", st)
	}
	for _, gap := range st.Gaps {
		if gap.Scope != "*" || gap.EventID == "" {
			t.Fatalf("unrouted gap invented scope: %+v", gap)
		}
		if strings.Contains(gap.Reason, "secret-value") || strings.Contains(gap.Reason, root) ||
			len([]rune(gap.Reason)) > auditGapReasonMax {
			t.Fatalf("unrouted gap reason not bounded/redacted: %q", gap.Reason)
		}
	}

	// A corrupt spool record is a visible bounded gap, never silently
	// skipped or allowed to abort recovery of the valid records.
	if err := os.WriteFile(filepath.Join(s.auditSpoolDir(), strings.Repeat("f", 64)+".json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	st = s.AuditPreservationStatus(ctx)
	if st.Pending != total+1 || len(st.Gaps) != auditGapLimit || !st.Truncated {
		t.Fatalf("corrupt spool record not visible: %+v", st)
	}

	unblockArchiveDir(t, auditlog)
	st = s.RecoverAuditPreservation(ctx)
	if st.Pending != 1 || st.Complete || len(st.Gaps) != 1 || st.Gaps[0].Reason != "审计保全记录损坏" {
		t.Fatalf("recovery should leave only the corrupt record visible: %+v", st)
	}
	es, err := s.LogsQuery(ctx, p.LogQuery{Kind: "channel"})
	if err != nil || len(es) != total {
		t.Fatalf("recovered unrouted events = %d %v", len(es), err)
	}
	for _, e := range es {
		if e.Project != "" || e.Issue != "" {
			t.Fatalf("unrouted audit invented scope: %+v", e)
		}
		if e.Audit != nil && (strings.Contains(e.Audit.Reason, "secret-value") || !strings.Contains(e.Audit.Reason, "[redacted]")) {
			t.Fatalf("recovered audit not redacted: %+v", e.Audit)
		}
	}
	if es := manualAuditLogs(t, s, pr.Name, "opaque", "channel"); len(es) != 0 {
		t.Fatalf("issue query claimed unrouted audit: %+v", es)
	}
	replay := p.Event{
		ID: firstID, Role: "connector", Agent: "feishu", Kind: "channel", To: "feishu_webhook",
		Text: "ignored foreign chat",
		Audit: &p.Audit{
			Source: "feishu", Entry: "feishu_webhook",
			RequestID: "evt-00", Outcome: "ignored", Reason: "token=secret-value", Effect: "no route",
		},
	}
	replay.Time = time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	if r := s.PreserveAudit(ctx, replay); r.Outcome != p.AuditArchived || r.EventID != firstID {
		t.Fatalf("recovered unrouted replay = %+v", r)
	}
	if es, err := s.LogsQuery(ctx, p.LogQuery{Kind: "channel"}); err != nil || len(es) != total {
		t.Fatalf("replay duplicated unrouted audit: %d %v", len(es), err)
	}
}

func TestAuditPreserveProjectOnlyScopeStaysUnresolvedIssue(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	ctx := t.Context()
	auditlog := filepath.Join(root, auditLogDirName)
	blockArchiveDir(t, auditlog)
	e := p.Event{
		Project: pr.Name, Role: "connector", Agent: "feishu", Kind: "channel", To: "feishu_route",
		Audit: &p.Audit{Source: "feishu", Entry: "feishu_route", RequestID: "evt-proj", Outcome: "received"},
	}
	res := s.PreserveAudit(ctx, e)
	if res.Outcome != p.AuditPreservedPending {
		t.Fatalf("project-only preserve = %+v", res)
	}
	st := s.AuditPreservationStatus(ctx)
	if st.Pending != 1 || len(st.Gaps) != 1 || st.Gaps[0].Scope != pr.Name {
		t.Fatalf("project-only gap scope = %+v", st)
	}
	unblockArchiveDir(t, auditlog)
	if st := s.RecoverAuditPreservation(ctx); st.Pending != 0 || !st.Complete {
		t.Fatalf("project-only recovery = %+v", st)
	}
	es, err := s.LogsQuery(ctx, p.LogQuery{Project: pr.Name, Kind: "channel"})
	if err != nil || len(es) != 1 || es[0].Project != pr.Name || es[0].Issue != "" {
		t.Fatalf("project-only recovered event = %+v %v", es, err)
	}
	if es := manualAuditLogs(t, s, pr.Name, "opaque", "channel"); len(es) != 0 {
		t.Fatalf("issue query claimed project-only audit: %+v", es)
	}
	// An unknown project remains a validation refusal, never a preserved
	// or invented route.
	if res := s.PreserveAudit(ctx, p.Event{Project: "nope", Kind: "channel"}); res.Outcome != p.AuditUnpreserved {
		t.Fatalf("unknown project result = %+v", res)
	}
}
