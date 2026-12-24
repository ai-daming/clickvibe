package server

// Issue #646 evidence linkage: exact log filters for recorded audit message
// correlation, delegation and original digest; usage drill-down fields that
// point back to the archived journal/native original; collaboration approval
// and wait facts; and the owner-scoped exact archive key lookup.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

func ev646Get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.SetBasicAuth("admin", "pw")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func ev646Page(t *testing.T, h http.Handler, q url.Values) p.LogPage {
	t.Helper()
	rec := ev646Get(t, h, "/api/logs?"+q.Encode())
	if rec.Code != http.StatusOK {
		t.Fatalf("logs page %v answered %d: %s", q, rec.Code, rec.Body.String())
	}
	var page p.LogPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page %v: %v: %s", q, err, rec.Body.String())
	}
	return page
}

func ev646IDs(items []p.LogItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}

func ev646NDJSON(t *testing.T, rec *httptest.ResponseRecorder) []p.Event {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("export answered %d: %s", rec.Code, rec.Body.String())
	}
	var out []p.Event
	dec := json.NewDecoder(strings.NewReader(rec.Body.String()))
	for {
		var e p.Event
		if err := dec.Decode(&e); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("bad export NDJSON: %v", err)
		}
		out = append(out, e)
	}
	return out
}

// TestEvidence646LogFiltersExactAndSharedWithExport: the new exact filters
// match only recorded facts on index, legacy and export paths alike; old
// records missing the field stay visible unfiltered yet never match a
// filter asking for it, and a cursor cannot be replayed under another
// filter.
func TestEvidence646LogFiltersExactAndSharedWithExport(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	project, issue, claim := pr.Name, j.Issue.ID, j.Claim
	ctx := t.Context()
	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	rfc := func(d time.Duration) string { return base.Add(d).Format(time.RFC3339Nano) }
	cand := strings.Repeat("a", 40)
	digest := journalTestStage(t, s.artifactDir(project, issue), "staged original bytes for digest filter")

	// Written directly to the archive never having opened a page or debug
	// mode: the filter still finds the evidence later.
	auditID := "audit-approve-1"
	if err := s.RecordAudit(ctx, p.Event{
		ID: auditID, Project: project, Issue: issue, Agent: "operator", Role: "human",
		Kind: "approve", Time: rfc(0), Text: cand, Candidate: cand,
		Audit: &p.Audit{
			Source: "feishu", Entry: "card_action", Actor: "feishu:ou_a",
			RequestID: "om_card_1", MessageID: "om_card_1", Version: "v1",
			Outcome: "accepted", Effect: "approved",
		},
	}); err != nil {
		t.Fatal(err)
	}
	routeID := "audit-route-1"
	if err := s.RecordAudit(ctx, p.Event{
		ID: routeID, Project: project, Issue: issue, Agent: "feishu", Role: "connector",
		Kind: "feishu_route", Time: rfc(time.Second), Text: "routed",
		Audit: &p.Audit{
			Source: "feishu", Entry: "feishu_route", Actor: "feishu:ou_a",
			RequestID: "evt-1", MessageID: "om_source_1", Outcome: "routed",
			Effect: "root=om_root",
		},
	}); err != nil {
		t.Fatal(err)
	}
	cmdID := archived(claim, "cmd-d2")
	if err := s.Log(ctx, claim, p.Event{
		ID: "cmd-d2", Agent: "dev", Role: "worker", Kind: "command",
		Delegation: 2, Time: rfc(2 * time.Second), Text: "private command output",
	}); err != nil {
		t.Fatal(err)
	}
	toolID := archived(claim, "tool-call-bash")
	if err := s.Log(ctx, claim, p.Event{
		ID: "tool-call-bash", Agent: "dev", Role: "worker", Kind: "tool_call",
		To: "bash", Delegation: 2, Time: rfc(2*time.Second + time.Millisecond),
		Text: `{"command":"go test ./..."}`,
	}); err != nil {
		t.Fatal(err)
	}
	origID := archived(claim, "orig-b")
	if err := s.Log(ctx, claim, p.Event{
		ID: "orig-b", Agent: "dev", Role: "worker", Kind: p.OriginalKind,
		Delegation: 1, To: digest, Text: p.OriginalRel(digest),
		Time: rfc(3 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	legacyID := archived(claim, "legacy-note")
	if err := s.Log(ctx, claim, p.Event{
		ID: "legacy-note", Agent: "dev", Role: "worker", Kind: "note",
		Time: rfc(4 * time.Second), Text: "legacy record with no linkage fields",
	}); err != nil {
		t.Fatal(err)
	}

	h := journalTestHandler(t, s)
	scope := url.Values{"project": {project}, "issue": {issue}}

	// message_id reaches the channel approval receipt; the camelCase alias
	// reaches the source message route. Neither matches text or request id.
	page := ev646Page(t, h, plainURL(scope, "message_id", "om_card_1", "page", "1", "limit", "10"))
	if got := ev646IDs(page.Events); len(got) != 1 || got[0] != auditID || !page.Complete {
		t.Fatalf("message_id page = %v complete=%v incomplete=%+v", got, page.Complete, page.Incomplete)
	}
	page = ev646Page(t, h, plainURL(scope, "messageId", "om_source_1", "page", "1", "limit", "10"))
	if got := ev646IDs(page.Events); len(got) != 1 || got[0] != routeID {
		t.Fatalf("messageId alias page = %v", got)
	}
	if page := ev646Page(t, h, plainURL(scope, "message_id", "om_missing", "page", "1", "limit", "10")); len(page.Events) != 0 {
		t.Fatalf("unknown message_id matched: %v", ev646IDs(page.Events))
	}
	// Request correlation remains the separate call filter.
	if page := ev646Page(t, h, plainURL(scope, "call", "om_card_1", "page", "1", "limit", "10")); len(page.Events) != 1 || page.Events[0].ID != auditID {
		t.Fatalf("call filter changed: %v", ev646IDs(page.Events))
	}

	// delegation matches the recorded round only.
	page = ev646Page(t, h, plainURL(scope, "delegation", "2", "page", "1", "limit", "10"))
	if got := ev646IDs(page.Events); len(got) != 2 || got[0] != cmdID || got[1] != toolID {
		t.Fatalf("delegation page = %v", got)
	}
	if page := ev646Page(t, h, plainURL(scope, "delegation", "9", "page", "1", "limit", "10")); len(page.Events) != 0 {
		t.Fatalf("unrecorded delegation matched: %v", ev646IDs(page.Events))
	}

	// to selects a recorded tool/destination/stage exactly (tool output is
	// located by kind/to and q for the path/error text, never inferred).
	page = ev646Page(t, h, plainURL(scope, "to", "bash", "page", "1", "limit", "10"))
	if got := ev646IDs(page.Events); len(got) != 1 || got[0] != toolID {
		t.Fatalf("to filter page = %v", got)
	}
	if page := ev646Page(t, h, plainURL(scope, "to", "no-such-tool", "page", "1", "limit", "10")); len(page.Events) != 0 {
		t.Fatalf("unknown to matched: %v", ev646IDs(page.Events))
	}

	// digest matches the recorded original content digest; candidate still
	// means the candidate SHA only.
	page = ev646Page(t, h, plainURL(scope, "digest", digest, "page", "1", "limit", "10"))
	if got := ev646IDs(page.Events); len(got) != 1 || got[0] != origID {
		t.Fatalf("digest page = %v", got)
	}
	if page := ev646Page(t, h, plainURL(scope, "candidate", digest, "page", "1", "limit", "10")); len(page.Events) != 0 {
		t.Fatalf("candidate must not match a content digest: %v", ev646IDs(page.Events))
	}
	if page := ev646Page(t, h, plainURL(scope, "candidate", cand, "page", "1", "limit", "10")); len(page.Events) != 1 || page.Events[0].ID != auditID {
		t.Fatalf("candidate filter changed: %v", ev646IDs(page.Events))
	}

	// Old records stay visible without the new filter.
	all := ev646Page(t, h, plainURL(scope, "page", "1", "limit", "100"))
	if !all.Complete || len(all.Events) < 5 {
		t.Fatalf("unfiltered page must still see legacy records: complete=%v n=%d", all.Complete, len(all.Events))
	}
	foundLegacy := false
	for _, id := range ev646IDs(all.Events) {
		if id == legacyID {
			foundLegacy = true
		}
	}
	if !foundLegacy {
		t.Fatalf("legacy record missing from unfiltered page: %v", ev646IDs(all.Events))
	}

	// Export (NDJSON + manifest) uses the exact same selection and order.
	exportQ := plainURL(scope, "message_id", "om_card_1", "page", "1", "limit", "10")
	exported := ev646NDJSON(t, ev646Get(t, h, "/api/logs/export?"+exportQ.Encode()))
	if len(exported) != 1 || exported[0].ID != auditID || exported[0].Audit == nil ||
		exported[0].Audit.MessageID != "om_card_1" {
		t.Fatalf("export selection differs: %+v", exported)
	}
	manifestRec := ev646Get(t, h, "/api/logs/export/manifest?"+exportQ.Encode())
	if manifestRec.Code != http.StatusOK {
		t.Fatalf("manifest answered %d: %s", manifestRec.Code, manifestRec.Body.String())
	}
	var manifest p.LogExportManifest
	if err := json.Unmarshal(manifestRec.Body.Bytes(), &manifest); err != nil {
		t.Fatal(err)
	}
	if !manifest.Complete || len(manifest.Events) != 1 || manifest.Events[0].ID != auditID {
		t.Fatalf("manifest selection differs: %+v", manifest)
	}

	// Legacy in-process read path applies the same recorded-fact match.
	for _, tc := range []struct {
		q    p.LogQuery
		want []string
	}{
		{p.LogQuery{Project: project, Issue: issue, MessageID: "om_card_1"}, []string{auditID}},
		{p.LogQuery{Project: project, Issue: issue, Delegation: 2}, []string{cmdID, toolID}},
		{p.LogQuery{Project: project, Issue: issue, Digest: digest}, []string{origID}},
		{p.LogQuery{Project: project, Issue: issue, To: "bash"}, []string{toolID}},
		{p.LogQuery{Project: project, Issue: issue, MessageID: "om_none"}, nil},
	} {
		es, err := s.LogsQuery(ctx, tc.q)
		if err != nil {
			t.Fatalf("legacy LogsQuery %+v: %v", tc.q, err)
		}
		var got []string
		for _, e := range es {
			got = append(got, e.ID)
		}
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Fatalf("legacy LogsQuery %+v = %v, want %v", tc.q, got, tc.want)
		}
	}

	// A cursor pinned to one filter cannot be replayed under a new one.
	first := ev646Page(t, h, plainURL(scope, "page", "1", "limit", "1"))
	if first.NextCursor == "" {
		t.Fatal("expected a next cursor for newest-one page")
	}
	bad := plainURL(scope, "message_id", "om_card_1", "cursor", first.NextCursor)
	rec := ev646Get(t, h, "/api/logs?"+bad.Encode())
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), first.NextCursor) {
		t.Fatalf("cursor/filter mismatch must be a bounded 400 without echo: %d %s", rec.Code, rec.Body.String())
	}

	// Invalid delegation is a bounded client error that never echoes input.
	badInput := plainURL(scope, "delegation", "not-a-number-xyz", "page", "1")
	rec = ev646Get(t, h, "/api/logs?"+badInput.Encode())
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "not-a-number-xyz") {
		t.Fatalf("invalid delegation: %d %s", rec.Code, rec.Body.String())
	}
	// Auth and scope are unchanged for the new filters.
	if rec := ev646GetUnauthed(t, h, "/api/logs?"+plainURL(scope, "message_id", "om_card_1", "page", "1").Encode()); rec.Code != http.StatusUnauthorized {
		t.Fatalf("new filter without credentials: %d", rec.Code)
	}
	if page := ev646Page(t, h, plainURL(url.Values{"project": {project}, "issue": {"other-issue"}}, "message_id", "om_card_1", "page", "1")); len(page.Events) != 0 {
		t.Fatalf("foreign issue leaked through message_id: %v", ev646IDs(page.Events))
	}
}

func plainURL(base url.Values, kv ...string) url.Values {
	out := url.Values{}
	for k, vs := range base {
		out[k] = append([]string(nil), vs...)
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out.Set(kv[i], kv[i+1])
	}
	return out
}

func ev646GetUnauthed(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestEvidence646UsageDrilldownToArchivedOriginals: every usage detail can
// cite the exact archived journal event/digest or native attachment digest
// it came from; a missing provenance stays empty, never guessed; and the
// cited Team original is readable through the existing authenticated
// journal/artifact routes with verified bytes.
func TestEvidence646UsageDrilldownToArchivedOriginals(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	ctx := t.Context()
	project, issue, claim := pr.Name, j.Issue.ID, j.Claim
	adir := s.artifactDir(project, issue)
	base := time.Date(2026, 3, 1, 2, 0, 0, 0, time.UTC)

	// --- Team journal with usage.json staged as a real verified original ---
	u1 := factPtr()
	u1.NativeSessionID = "team-sess-evidence"
	u1.RequestID = "treq-evidence-1"
	usageBody, err := json.Marshal(p.JournalUsage{
		Facts:  []usage.Fact{u1},
		Counts: p.JournalUsageCounts{Requests: 1, Reported: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	usageDigest := journalTestStage(t, adir, string(usageBody))
	sum := p.JournalSummary{
		Version: 1, Session: "team-sess-evidence", Member: "w1", Role: "worker",
		Delegation: 1, Launch: 2, Attempt: 2, Instance: "inst-ev", CLI: "codex", Model: "gpt-x",
		StartedAt: base.Format(time.RFC3339Nano), EndedAt: base.Add(time.Minute).Format(time.RFC3339Nano),
		Outcome: "ok",
		Files:   []p.JournalEntry{{Rel: p.JournalUsageName, Digest: usageDigest, Size: int64(len(usageBody))}},
	}
	sumJSON, _ := json.Marshal(sum)
	if err := s.Log(ctx, claim, p.Event{
		ID: "journal-evidence", Agent: "w1", Role: "worker", Kind: p.JournalKind,
		Delegation: 1, Text: string(sumJSON), Time: base.Add(2 * time.Minute).Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}
	journalID := archived(claim, "journal-evidence")
	if err := s.Log(ctx, claim, p.Event{
		ID: "orig-usage", Agent: "w1", Role: "worker", Kind: p.OriginalKind,
		Delegation: 1, To: usageDigest, Text: p.OriginalRel(usageDigest),
		Time: base.Add(2*time.Minute + time.Second).Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}

	// --- Legacy Team launch citing only evidence.json ---
	legacyBody := []byte(`{"cli":"codex","native_session_id":"legacy-sess","requests":[{"index":1,"request_id":"legacy-req","timestamp":"2026-03-01T02:00:00Z","model":"gpt-old","usage":{"input_tokens":10,"output_tokens":2}}]}`)
	legacyDigest := journalTestStage(t, adir, string(legacyBody))
	legacySum := p.JournalSummary{
		Version: 1, Session: "legacy-sess", Member: "w-old", Role: "worker",
		Delegation: 1, Launch: 1, Instance: "inst-old", CLI: "codex",
		StartedAt: base.Format(time.RFC3339Nano), EndedAt: base.Add(time.Minute).Format(time.RFC3339Nano),
		Outcome: "ok",
		Files:   []p.JournalEntry{{Rel: legacyEvidenceName, Digest: legacyDigest, Size: int64(len(legacyBody))}},
	}
	legacyJSON, _ := json.Marshal(legacySum)
	if err := s.Log(ctx, claim, p.Event{
		ID: "journal-legacy-evidence", Agent: "w-old", Role: "worker", Kind: p.JournalKind,
		Delegation: 1, Text: string(legacyJSON), Time: base.Add(3 * time.Minute).Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}
	legacyEventID := archived(claim, "journal-legacy-evidence")

	rep, err := s.UsageQuery(ctx, p.UsageQuery{Project: project, Issue: issue, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var foundTeam, foundLegacy bool
	for _, d := range rep.Details {
		switch d.Fact.RequestID {
		case "treq-evidence-1":
			foundTeam = true
			if d.RecordEventID != journalID || d.RecordDigest != usageDigest ||
				d.RecordRel != p.JournalUsageName || d.RecordAttempt != 2 || d.RecordKey != "team-sess-evidence" {
				t.Fatalf("team usage drill-down lost provenance: %+v", d)
			}
		case "legacy-req":
			foundLegacy = true
			if d.RecordEventID != legacyEventID || d.RecordDigest != legacyDigest ||
				d.RecordRel != legacyEvidenceName || d.RecordKey != "legacy-sess" {
				t.Fatalf("legacy usage drill-down lost provenance: %+v", d)
			}
		}
	}
	if !foundTeam || !foundLegacy {
		t.Fatalf("usage details missing team=%v legacy=%v: %+v", foundTeam, foundLegacy, rep.Details)
	}

	// The exact journal event expands through the existing authenticated
	// endpoint and its verified original is downloadable; the content
	// digest filter also finds the original event itself.
	h := journalTestHandler(t, s)
	detail := journalTestDetail(t, h, project, issue, journalID)
	if detail.Journal == nil || len(detail.Journal.Files) != 1 {
		t.Fatalf("journal detail missing files: %+v", detail.Journal)
	}
	f := detail.Journal.Files[0]
	if f.Rel != p.JournalUsageName || f.Digest != usageDigest || f.Status != "online" || f.DownloadURL == "" {
		t.Fatalf("journal file not proven online: %+v", f)
	}
	if got := journalTestFile(t, h, f.DownloadURL); got != string(usageBody) {
		t.Fatalf("downloaded usage original differs: %q", got)
	}
	artifactURL := p.LogArtifactURL(project, issue, usageDigest)
	if got := journalTestFile(t, h, artifactURL); got != string(usageBody) {
		t.Fatalf("artifact download differs: %q", got)
	}
	page := ev646Page(t, h, url.Values{
		"project": {project}, "issue": {issue}, "digest": {usageDigest}, "page": {"1"}, "limit": {"10"},
	})
	if len(page.Events) != 1 || page.Events[0].Kind != p.OriginalKind ||
		page.Events[0].ID != archived(claim, "orig-usage") {
		t.Fatalf("digest filter did not locate the original event: %+v", page.Events)
	}
	// Deleting the staged original is an explicit failure, never a silent
	// empty body from the download route.
	if err := os.RemoveAll(adir + "/" + p.OriginalsRoot + "/" + usageDigest); err != nil {
		t.Fatal(err)
	}
	if rec := journalTestGet(t, h, artifactURL); rec.Code == http.StatusOK {
		t.Fatalf("missing original still answered 200: %s", rec.Body.String())
	}
}

// TestEvidence646IntakeUsageAndOwnerArchiveKey: Intake usage details cite the
// exact archived native attachment digest only when call.Native records it;
// the owner-only archive read supports exact key filtering inside the same
// scope and never crosses conversations.
func TestEvidence646IntakeUsageAndOwnerArchiveKey(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("conv-usage-646")
	raw := []byte("{\"type\":\"message\",\"id\":\"m1\"}\n")
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	good := factPtr()
	good.RequestID = "intake-req-646"
	good.NativeSessionID = "native-sess-646"
	good.File = "session.jsonl"
	good.Line = 1
	if err := s.ArchiveIntake(ctx, p.IntakeRecord{
		Scope: scope, Key: "call-646", Kind: p.IntakeKindCall, Time: "2026-03-01T02:00:00Z", Seq: 2,
		Call: &p.IntakeCall{
			Kind: "discussion", CLI: "codex", Model: "gpt-x", Attempt: 4, Outcome: "ok",
			Native: []p.JournalEntry{{Rel: "native/session.jsonl", Digest: digest, Size: int64(len(raw))}},
			Facts:  []usage.Fact{good},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Older call with only a request count: its synthesized missing reports
	// stay unproven about a specific native original (no digest guessed).
	if err := s.ArchiveIntake(ctx, p.IntakeRecord{
		Scope: scope, Key: "call-legacy-646", Kind: p.IntakeKindCall, Time: "2026-03-01T03:00:00Z", Seq: 3,
		Call: &p.IntakeCall{Kind: "discussion", CLI: "codex", Usage: p.IntakeUsage{Requests: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ArchiveIntake(ctx, p.IntakeRecord{
		Scope: scope, Key: "msg-646", Kind: p.IntakeKindMessage, Time: "2026-03-01T01:00:00Z", Seq: 1,
		Message: &p.IntakeMessage{Direction: "in", Sender: "u1", Text: "hello"},
	}); err != nil {
		t.Fatal(err)
	}

	rep, err := s.UsageQuery(ctx, p.UsageQuery{Project: "demo", Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var foundFact, foundMissing bool
	for _, d := range rep.Details {
		switch d.RecordKey {
		case "call-646":
			foundFact = true
			if d.RecordDigest != digest || d.RecordRel != "native/session.jsonl" ||
				d.RecordEventID != "" || d.RecordAttempt != 4 {
				t.Fatalf("intake usage drill-down provenance wrong: %+v", d)
			}
		case "call-legacy-646":
			foundMissing = true
			if d.RecordDigest != "" || d.RecordRel != "" || d.RecordEventID != "" {
				t.Fatalf("legacy missing report guessed an original: %+v", d)
			}
		}
	}
	if !foundFact || !foundMissing {
		t.Fatalf("intake details missing fact=%v legacy=%v: %+v", foundFact, foundMissing, rep.Details)
	}

	// Exact key narrowing stays inside the one verified scope.
	rows, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Key: "call-646"})
	if err != nil || len(rows) != 1 || rows[0].Key != "call-646" {
		t.Fatalf("key-filtered archive rows = %+v, err=%v", rows, err)
	}
	if rows, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Key: "nope"}); err != nil || len(rows) != 0 {
		t.Fatalf("unknown key must return empty, not guess: %+v err=%v", rows, err)
	}
	other := scope
	other.Conversation = "other-conv"
	if rows, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: other, Key: "call-646"}); err != nil || len(rows) != 0 {
		t.Fatalf("key lookup crossed conversation scope: %+v err=%v", rows, err)
	}
	// Kind and key are intersected.
	if rows, err := s.IntakeRecords(ctx, p.IntakeArchiveFilter{Scope: scope, Kind: p.IntakeKindMessage, Key: "call-646"}); err != nil || len(rows) != 0 {
		t.Fatalf("kind/key intersection wrong: %+v err=%v", rows, err)
	}
}

// TestEvidence646CollaborationApprovalAndWait: the collaboration view
// exposes recorded human approval traces and the persisted wait schedule
// without leaking protected diff bytes or credentials, and leaves both
// absent (never fabricated zero) for records that never stored them.
func TestEvidence646CollaborationApprovalAndWait(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	head, base := sha('a'), sha('b')
	t0 := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	d := decision{
		Hold: "approval",
		Delivery: &delivery{
			Issue: "opaque", Policy: "p",
			PR:         p.PR{ID: "pr", URL: "https://github.com/org/repo/pull/1", Branch: "work", Head: head, Base: base},
			Review:     p.Review{Round: 1, Reviewer: "rev", Decision: "approve", Message: "ok", Head: head, Base: base, Digest: "digest"},
			Authorized: true,
			Approval: &approvalTrace{
				Head: head, Base: base, Source: "feishu", Actor: "feishu:ou_a",
				RequestID: "om_card_1", MessageID: "om_card_1",
			},
		},
		HumanApprovals: []humanApproval{{
			Project: pr.Name,
			Trace: approvalTrace{
				Head: head, Base: base, Source: "web", Actor: "web:basic:alice",
				RequestID: "req-old", MessageID: "msg-old",
			},
			ProtectedDelta: []byte("TOP-SECRET-PROTECTED-DIFF"),
		}},
		Wait: &extWait{
			Kind: "checks", Reason: "等待外部服务 ghp_waitsecret9999", Count: 2,
			First: t0, Next: t0.Add(30 * time.Second), ExplicitUntil: t0.Add(time.Hour),
			Fault: true, Approval: true, Rewrite: true,
		},
	}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	w := collaborationGet(t, s, "admin", "pass", pr.Name, "opaque")
	if w.Code != http.StatusOK {
		t.Fatalf("collaboration: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	if rep.Wait == nil {
		t.Fatal("persisted wait absent from collaboration view")
	}
	want := collabWait{
		Kind: "checks", Reason: rep.Wait.Reason, Count: 2,
		First: t0.Format(time.RFC3339Nano), Next: t0.Add(30 * time.Second).Format(time.RFC3339Nano),
		ExplicitUntil: t0.Add(time.Hour).Format(time.RFC3339Nano),
		Fault:         true, Approval: true, Rewrite: true,
	}
	if *rep.Wait != want {
		t.Fatalf("wait projection = %+v, want %+v", *rep.Wait, want)
	}
	if rep.Delivery == nil || rep.Delivery.Approval == nil {
		t.Fatalf("recorded approval absent: %+v", rep.Delivery)
	}
	ap := rep.Delivery.Approval
	if ap.Head != head || ap.Base != base || ap.Source != "feishu" || ap.Actor != "feishu:ou_a" ||
		ap.RequestID != "om_card_1" || ap.MessageID != "om_card_1" {
		t.Fatalf("current approval trace wrong: %+v", ap)
	}
	if len(rep.Delivery.Approvals) != 1 {
		t.Fatalf("historical approvals = %+v", rep.Delivery.Approvals)
	}
	old := rep.Delivery.Approvals[0]
	if old.Source != "web" || old.Actor != "web:basic:alice" || old.RequestID != "req-old" || old.MessageID != "msg-old" {
		t.Fatalf("historical approval trace wrong: %+v", old)
	}
	for _, leak := range []string{"TOP-SECRET-PROTECTED-DIFF", "ghp_waitsecret9999", "end\"", "duration"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("collaboration response leaked %q: %s", leak, w.Body.String())
		}
	}
	if strings.Contains(rep.Wait.Reason, "ghp_") || !strings.Contains(rep.Wait.Reason, "等待外部服务") {
		t.Fatalf("wait reason not display-redacted: %q", rep.Wait.Reason)
	}

	// A candidate parked in the merge queue keeps its exact approval trace
	// on the lane slot even after Delivery moved there and cleared.
	queued := decision{
		Hold: "queue",
		Lane: &laneSlot{
			Stage: laneWait, Note: "等待合入 ghp_lanesecret8888",
			Head: head, Base: base, Branch: "work",
			Review: p.Review{Round: 1, Reviewer: "rev", Decision: "approve", Message: "ok", Head: head, Base: base, Digest: "digest"},
			Approval: &approvalTrace{
				Head: head, Base: base, Source: "web", Actor: "web:basic:alice",
				RequestID: "req-lane", MessageID: "msg-lane",
			},
		},
	}
	if err := queued.save(ctx, pr, "queued-issue"); err != nil {
		t.Fatal(err)
	}
	// The collaboration read is scoped to the fixture issue, so exercise
	// projectLane directly with the recorded decision shape.
	ql := projectLane(queued)
	if ql == nil || ql.Approval == nil || ql.Approval.Head != head || ql.Approval.Base != base ||
		ql.Approval.RequestID != "req-lane" || ql.Review == nil || ql.Review.Decision != "approve" {
		t.Fatalf("lane approval projection = %+v", ql)
	}
	if strings.Contains(ql.Note, "ghp_") {
		t.Fatalf("lane note leaked credential: %q", ql.Note)
	}

	// A record without wait/approval leaves both absent; nothing is invented.
	s2, _, pr2, _ := setup(t, false)
	if err := (&decision{Hold: "paused"}).save(ctx, pr2, "opaque"); err != nil {
		t.Fatal(err)
	}
	w2 := collaborationGet(t, s2, "admin", "pass", pr2.Name, "opaque")
	if w2.Code != http.StatusOK {
		t.Fatalf("legacy collaboration: %d %s", w2.Code, w2.Body.String())
	}
	rep2 := decodeCollaboration(t, w2.Body.Bytes())
	if rep2.Wait != nil || rep2.Delivery != nil {
		t.Fatalf("absent wait/approval facts must stay absent: wait=%+v delivery=%+v", rep2.Wait, rep2.Delivery)
	}
	if strings.Contains(w2.Body.String(), `"wait"`) || strings.Contains(w2.Body.String(), `"approval"`) {
		t.Fatalf("absent facts must not be serialized as empty/zero: %s", w2.Body.String())
	}
}
