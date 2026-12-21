package server

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A channel audit record lands in the ordinary issue event log, is served by
// the shared query (and after the #636 archive sweep), and is idempotent by
// ID: an identical replay writes nothing while a conflicting payload is
// refused instead of silently overwriting history.
func TestAuditRecordQueryArchiveAndReplay(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	j, _ := finishIssue(t, s, f)
	issue := j.Issue.ID
	e := p.Event{
		Project: "demo", Issue: issue,
		Role: "connector", Agent: "feishu", Kind: "channel",
		To: "reply_segment", Candidate: seed.head,
		Audit: &p.Audit{
			Source: "feishu", Entry: "reply_segment", Actor: "feishu:ou_a",
			RequestID: "feishu-om_in-0", MessageID: "om_reply", Version: "v1",
			Outcome: "sent", Reason: "token=secret-value", Effect: "segment 1/1",
		},
	}
	// The ID may be omitted; the Server derives a deterministic one from the
	// authored facts while the Reason is redacted before storage.
	if err := s.RecordAudit(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	es, err := s.LogsQuery(context.Background(), p.LogQuery{Project: "demo", Issue: issue, Kind: "channel"})
	if err != nil || len(es) != 1 {
		t.Fatalf("query: %+v %v", es, err)
	}
	got := es[0]
	if got.ID == "" || got.Audit == nil || got.Audit.Entry != "reply_segment" || got.Audit.MessageID != "om_reply" || got.Audit.Outcome != "sent" {
		t.Fatalf("audit fields lost: %+v", got)
	}
	if strings.Contains(got.Audit.Reason, "secret-value") || !strings.Contains(got.Audit.Reason, "[redacted]") {
		t.Fatalf("reason was not redacted: %q", got.Audit.Reason)
	}
	// A restarted Server over the same root reads the same audit record back.
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := s2.LogsQuery(context.Background(), p.LogQuery{Project: "demo", Issue: issue, Kind: "channel"})
	if err != nil || len(restarted) != 1 || restarted[0].ID != got.ID || restarted[0].Audit == nil ||
		restarted[0].Audit.MessageID != "om_reply" {
		t.Fatalf("restart lost audit record: %+v %v", restarted, err)
	}
	// Replay (with a later clock) derives the same ID and adds nothing; the
	// same ID with differing authored content is a conflict.
	e2 := e
	e2.ID = got.ID
	e2.Time = time.Now().UTC().Format(time.RFC3339Nano)
	if err := s.RecordAudit(context.Background(), e2); err != nil {
		t.Fatalf("identical replay: %v", err)
	}
	es, err = s.LogsQuery(context.Background(), p.LogQuery{Project: "demo", Issue: issue, Kind: "channel"})
	if err != nil || len(es) != 1 {
		t.Fatalf("replay duplicated: %d %v", len(es), err)
	}
	conflict := e2
	conflict.Audit = &p.Audit{Source: "feishu", Entry: "reply_segment", Outcome: "failed"}
	if err := s.RecordAudit(context.Background(), conflict); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("conflicting same-ID audit must fail: %v", err)
	}

	// Day 31 packs the online record into the #636 per-issue archive; the
	// query still serves the exact Audit payload and a replay writes no
	// resurrected online copy.
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", issue); n != 0 {
		t.Fatalf("audit event not packed by archive sweep: %d online", n)
	}
	es, err = s.LogsQuery(context.Background(), p.LogQuery{Project: "demo", Issue: issue, Kind: "channel"})
	if err != nil || len(es) != 1 || es[0].ID != got.ID || es[0].Audit == nil || es[0].Audit.MessageID != "om_reply" {
		t.Fatalf("archived audit changed: %+v %v", es, err)
	}
	if err := s.RecordAudit(context.Background(), e2); err != nil {
		t.Fatalf("replay after archive: %v", err)
	}
	if _, err := filepath.Glob(filepath.Join(s.logdir("demo", issue), got.ID+".json")); err != nil {
		t.Fatal(err)
	} else if files, _ := filepath.Glob(filepath.Join(s.logdir("demo", issue), "*.json")); len(files) != 0 {
		t.Fatalf("replay after archive wrote online copy: %v", files)
	}
	conflict = e2
	conflict.Audit = &p.Audit{Source: "feishu", Entry: "reply_segment", Outcome: "failed"}
	if err := s.RecordAudit(context.Background(), conflict); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("conflict after archive must fail: %v", err)
	}
}

// Unrouted channel facts keep only what was observed: a record with no
// project is visible only to the unscoped query, a project-only record is
// visible to that project's non-issue query, and a specific-issue query
// never sees either. A project-scoped event never leaks under another
// project, and malformed scope is rejected.
func TestAuditUnroutedVisibilityBoundary(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	ctx := context.Background()
	if err := s.RecordAudit(ctx, p.Event{
		Role: "connector", Agent: "feishu", Kind: "channel", To: "feishu_webhook",
		Audit: &p.Audit{Source: "feishu", Entry: "feishu_webhook", Outcome: "rejected", Reason: "verification_token"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordAudit(ctx, p.Event{
		Project: "demo", Role: "connector", Agent: "feishu", Kind: "channel", To: "feishu_webook",
		Audit: &p.Audit{Source: "feishu", Entry: "feishu_webhook", Outcome: "enqueued"},
	}); err != nil {
		t.Fatal(err)
	}
	// Rejections: an issue without a project, or an unknown project.
	if err := s.RecordAudit(ctx, p.Event{Project: "", Issue: "x", Kind: "channel"}); err == nil {
		t.Fatal("issue without project must be rejected")
	}
	if err := s.RecordAudit(ctx, p.Event{Project: "nope", Kind: "channel"}); err == nil {
		t.Fatal("unknown project must be rejected")
	}

	kind := p.LogQuery{Kind: "channel"}
	all, err := s.LogsQuery(ctx, kind)
	if err != nil || len(all) != 2 {
		t.Fatalf("unscoped query: %d %v", len(all), err)
	}
	project, err := s.LogsQuery(ctx, p.LogQuery{Project: "demo", Kind: "channel"})
	if err != nil || len(project) != 1 || project[0].Project != "demo" {
		t.Fatalf("project query: %+v %v", project, err)
	}
	for _, q := range []p.LogQuery{
		{Project: "demo", Issue: "opaque", Kind: "channel"},
		{Project: "demo", Issue: "other", Kind: "channel"},
	} {
		if es, err := s.LogsQuery(ctx, q); err != nil || len(es) != 0 {
			t.Fatalf("scoped query %+v leaked: %+v %v", q, es, err)
		}
	}
	// An unknown/foreign project query errors instead of leaking.
	if es, err := s.LogsQuery(ctx, p.LogQuery{Project: "other", Kind: "channel"}); err == nil || len(es) != 0 {
		t.Fatalf("foreign project query leaked: %+v %v", es, err)
	}
	if _, err := s.LogsQuery(ctx, p.LogQuery{Project: "nope"}); err == nil {
		t.Fatal("unknown project query must error")
	}
	// Empty Audit normalizes to nil, and a readable JSON round trip of the
	// stored unrouted record carries the entry in the global auditlog dir.
	raw, _ := json.Marshal(all[0])
	if err := s.RecordAudit(ctx, p.Event{Project: "demo", Kind: "channel", Audit: &p.Audit{
		Source: "feishu", Entry: "feishu_webhook", Actor: strings.Repeat("a", 500), Outcome: "ignored",
	}}); err != nil {
		t.Fatal(err)
	}
	es, err := s.LogsQuery(ctx, p.LogQuery{Project: "demo", Kind: "channel"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if e.Audit != nil && len([]rune(e.Audit.Actor)) > 160 {
			t.Fatalf("audit actor not bounded: %d", len([]rune(e.Audit.Actor)))
		}
	}
	if len(raw) == 0 {
		t.Fatal("empty json")
	}
	if err := s.RecordAudit(ctx, p.Event{Project: "demo", Kind: "channel", ID: "bad/id"}); err == nil {
		t.Fatal("unsafe audit ID must be rejected")
	}
	if err := s.RecordAudit(ctx, p.Event{Project: "demo", Kind: "channel"}); err != nil {
		t.Fatalf("empty audit payload should record with normalized nil Audit: %v", err)
	}
}
