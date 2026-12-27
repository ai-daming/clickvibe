package server

// Failure-path and observability tests for the audit preservation gaps
// (#706): a write-ahead pending copy survives process interruption; an
// unavailable spool never blocks a writable archive; both writes failing
// leave an evolving bounded runtime signal that a restart cannot rebuild;
// and the existing authenticated status and log-query entries expose only
// bounded, redacted, scope-true gaps.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func blockSpool(t *testing.T, s *Server) {
	t.Helper()
	blockArchiveDir(t, s.auditSpoolDir())
}

func unblockSpool(t *testing.T, s *Server) {
	t.Helper()
	unblockArchiveDir(t, s.auditSpoolDir())
	if err := os.MkdirAll(s.auditSpoolDir(), 0o700); err != nil {
		t.Fatal(err)
	}
}

// blockExistingArchiveDir replaces a non-empty event directory with a file
// so new writes fail while the existing records are restored afterwards.
func blockExistingArchiveDir(t *testing.T, path string) string {
	t.Helper()
	backup := path + ".blocked"
	if err := os.Rename(path, backup); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	return backup
}

func unblockExistingArchiveDir(t *testing.T, path, backup string) {
	t.Helper()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if backup != "" {
		if err := os.Rename(backup, path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

func observeHandler(t *testing.T, s *Server) http.Handler {
	t.Helper()
	conn, err := connector.New(s, connector.Config{})
	if err != nil {
		t.Fatal(err)
	}
	s.EnableConsoleLogin()
	return s.Handler("exec-secret", "admin", "pw", conn)
}

func request(t *testing.T, h http.Handler, target string, authed bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if authed {
		req.SetBasicAuth("admin", "pw")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// If the spool cannot be written but the archive is healthy, the fact is
// archived normally and no unpreserved loss is reported. The broken spool
// itself stays visible as an unreadable-status diagnostic.
func TestAuditArchiveWorksWhenSpoolFails(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	ctx := t.Context()
	blockSpool(t, s)

	e := auditTestEvent("opaque", "req-spool-fail")
	res := s.PreserveAudit(ctx, e)
	if res.Outcome != p.AuditArchived || res.EventID == "" || res.Diagnostic != "" {
		t.Fatalf("archive with broken spool = %+v, want archived", res)
	}
	es := manualAuditLogs(t, s, pr.Name, "opaque", "channel")
	if len(es) != 1 || es[0].ID != res.EventID || es[0].Audit == nil || es[0].Audit.RequestID != "req-spool-fail" {
		t.Fatalf("archived audit missing or changed: %+v", es)
	}
	st := s.AuditPreservationStatus(ctx)
	if st.Pending != 0 || st.Unpreserved != 0 || st.LastUnpreserved != nil {
		t.Fatalf("archived fact must not report a loss signal: %+v", st)
	}
	if st.Complete || st.Diagnostic == "" || strings.Contains(st.Diagnostic, root) {
		t.Fatalf("broken spool must remain visible and bounded: %+v", st)
	}

	// An identical replay while the spool is still broken is still archived
	// and never duplicates the record.
	replay := e
	replay.Time = "2099-01-01T00:00:00Z"
	if r := s.PreserveAudit(ctx, replay); r.Outcome != p.AuditArchived || r.EventID != res.EventID {
		t.Fatalf("replay with broken spool = %+v", r)
	}
	if es = manualAuditLogs(t, s, pr.Name, "opaque", "channel"); len(es) != 1 {
		t.Fatalf("replay duplicated archived fact: %+v", es)
	}

	unblockSpool(t, s)
	if st = s.AuditPreservationStatus(ctx); !st.Complete || st.Diagnostic != "" {
		t.Fatalf("restored spool must clear the diagnostic: %+v", st)
	}
}

// When both the archive and the durable preservation fail, the runtime
// signal increments and keeps the latest bounded reason; recovering the
// storage does not erase the fact that something was lost, and a restart
// cannot reconstruct the in-memory signal.
func TestAuditBothWritesFailSignalEvolvesAndIsProcessLifetime(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	blockArchiveDir(t, s.logdir(pr.Name, "opaque"))
	blockSpool(t, s)

	first := auditTestEvent("opaque", "req-both-1")
	r1 := s.PreserveAudit(ctx, first)
	if r1.Outcome != p.AuditUnpreserved || r1.EventID == "" || r1.Diagnostic == "" {
		t.Fatalf("first both-fail result = %+v", r1)
	}
	if strings.Contains(r1.Diagnostic, "secret-value") || strings.Contains(r1.Diagnostic, root) {
		t.Fatalf("first both-fail diagnostic leaked: %q", r1.Diagnostic)
	}
	st := s.AuditPreservationStatus(ctx)
	if st.Unpreserved != 1 || st.Complete || st.Pending != 0 || st.LastUnpreserved == nil {
		t.Fatalf("first loss signal = %+v", st)
	}
	if st.LastUnpreserved.Scope != pr.Name+"#opaque" || st.LastUnpreserved.EventID != r1.EventID ||
		st.LastUnpreserved.At == "" || st.LastUnpreserved.Reason == "" ||
		strings.Contains(st.LastUnpreserved.Reason, "secret-value") ||
		strings.Contains(st.LastUnpreserved.Reason, root) ||
		len([]rune(st.LastUnpreserved.Reason)) > auditGapReasonMax {
		t.Fatalf("first loss gap not bounded/redacted/scope-true: %+v", st.LastUnpreserved)
	}

	second := auditTestEvent("opaque", "req-both-2")
	r2 := s.PreserveAudit(ctx, second)
	if r2.Outcome != p.AuditUnpreserved || r2.EventID == r1.EventID {
		t.Fatalf("second both-fail result = %+v", r2)
	}
	st = s.AuditPreservationStatus(ctx)
	if st.Unpreserved != 2 || st.LastUnpreserved == nil || st.LastUnpreserved.EventID != r2.EventID {
		t.Fatalf("loss signal did not evolve: %+v", st)
	}

	// Restoring both locations lets pending recovery run (there is nothing
	// to replay), but the lost facts stay an explicit incomplete signal.
	unblockArchiveDir(t, s.logdir(pr.Name, "opaque"))
	unblockSpool(t, s)
	st = s.RecoverAuditPreservation(ctx)
	if st.Pending != 0 || st.Unpreserved != 2 || st.Complete || st.Diagnostic != "" ||
		st.LastUnpreserved == nil || st.LastUnpreserved.EventID != r2.EventID {
		t.Fatalf("restored storage erased the loss signal: %+v", st)
	}

	// The signal is explicitly process-lifetime only: nothing was durable,
	// so a restarted Server cannot know about those lost facts.
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if st := restarted.AuditPreservationStatus(ctx); st.Unpreserved != 0 || st.LastUnpreserved != nil {
		t.Fatalf("in-memory loss signal must not pretend to survive restart: %+v", st)
	}
}

// The write-ahead pending copy closes the interruption window: a Server
// restarted while the archive is still unwritable keeps the fact, and the
// next startup after the archive recovers archives it exactly once.
func TestAuditStartupRecoveryAfterInterruptedArchive(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	blockArchiveDir(t, s.logdir(pr.Name, "opaque"))
	e := auditTestEvent("opaque", "req-interrupted")
	res := s.PreserveAudit(ctx, e)
	if res.Outcome != p.AuditPreservedPending || res.EventID == "" {
		t.Fatalf("preserve before interruption = %+v", res)
	}
	if _, err := os.Stat(s.auditSpoolPath(res.EventID)); err != nil {
		t.Fatalf("write-ahead pending copy missing: %v", err)
	}

	// Startup recovery runs while the archive is unavailable and keeps the
	// pending fact intact for a later process.
	stillBlocked, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if st := stillBlocked.AuditPreservationStatus(ctx); st.Pending != 1 || st.Complete {
		t.Fatalf("blocked startup lost pending fact: %+v", st)
	}

	unblockArchiveDir(t, s.logdir(pr.Name, "opaque"))
	recovered, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	if st := recovered.AuditPreservationStatus(ctx); st.Pending != 0 || !st.Complete {
		t.Fatalf("startup recovery left gaps: %+v", st)
	}
	es := manualAuditLogs(t, recovered, pr.Name, "opaque", "channel")
	if len(es) != 1 || es[0].ID != res.EventID || es[0].Audit == nil || es[0].Audit.RequestID != "req-interrupted" {
		t.Fatalf("startup recovered audit = %+v", es)
	}
}

// The existing authenticated console status and log-query entries expose
// only bounded, redacted, scope-true audit gaps; an unrouted gap stays "*";
// an unrelated issue query stays complete; recovery clears the gaps.
func TestAuditGapStatusAndLogQueryPermissions(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	ctx := t.Context()
	if _, err := s.RebuildLogIndex(ctx); err != nil {
		t.Fatal(err)
	}
	blockArchiveDir(t, s.logdir(pr.Name, "opaque"))
	blockArchiveDir(t, s.auditLogDir())
	h := observeHandler(t, s)

	routed := auditTestEvent("opaque", "req-observed")
	res := s.PreserveAudit(ctx, routed)
	if res.Outcome != p.AuditPreservedPending || res.EventID == "" {
		t.Fatalf("routed pending = %+v", res)
	}
	unrouted := p.Event{
		Role: "connector", Agent: "feishu", Kind: "channel", To: "feishu_webhook",
		Text: "ignored foreign chat",
		Audit: &p.Audit{
			Source: "feishu", Entry: "feishu_webhook", RequestID: "evt-observed",
			Outcome: "ignored", Reason: "token=secret-value", Effect: "no route",
		},
	}
	ur := s.PreserveAudit(ctx, unrouted)
	if ur.Outcome != p.AuditPreservedPending || ur.EventID == "" {
		t.Fatalf("unrouted pending = %+v", ur)
	}

	// Console status requires BasicAuth, and an unauthenticated response
	// carries no gap identity or detail.
	for _, authed := range []bool{false} {
		w := request(t, h, "/api/status", authed)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated status = %d", w.Code)
		}
		for _, secret := range []string{res.EventID, ur.EventID, pr.Name + "#opaque", root, "secret-value"} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatalf("unauthenticated status leaked %q: %s", secret, w.Body.String())
			}
		}
	}
	w := request(t, h, "/api/status", true)
	if w.Code != http.StatusOK {
		t.Fatalf("authenticated status = %d %s", w.Code, w.Body.String())
	}
	var status struct {
		AuditPreservation p.AuditPreservationStatus `json:"audit_preservation"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatalf("status JSON: %v — %s", err, w.Body.String())
	}
	ap := status.AuditPreservation
	if ap.Pending != 2 || ap.Complete || ap.Diagnostic != "" || len(ap.Gaps) != 2 {
		t.Fatalf("status audit_preservation = %+v", ap)
	}
	seenRouted, seenUnrouted := false, false
	for _, g := range ap.Gaps {
		if g.Scope == pr.Name+"#opaque" && g.EventID == res.EventID && strings.Contains(g.Reason, "待补") {
			seenRouted = true
		}
		if g.Scope == "*" && g.EventID == ur.EventID && strings.Contains(g.Reason, "待补") {
			seenUnrouted = true
		}
		if strings.Contains(g.Reason, "secret-value") || strings.Contains(g.Reason, root) {
			t.Fatalf("status gap leaked private data: %+v", g)
		}
	}
	if !seenRouted || !seenUnrouted {
		t.Fatalf("status gaps lost scope/identity: %+v", ap.Gaps)
	}
	for _, secret := range []string{"secret-value", root, "ignored foreign chat"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatalf("status exposed private content %q", secret)
		}
	}

	// Log query permissions: unauthenticated gets 401 without data; the
	// authenticated issue query shows its own gap, never the unrouted one.
	if w := request(t, h, "/api/logs?project="+pr.Name+"&issue=opaque&page=1", false); w.Code != http.StatusUnauthorized ||
		strings.Contains(w.Body.String(), res.EventID) || strings.Contains(w.Body.String(), root) {
		t.Fatalf("unauthenticated logs = %d %s", w.Code, w.Body.String())
	}
	decodePage := func(target string) p.LogPage {
		t.Helper()
		w := request(t, h, target, true)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", target, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "secret-value") || strings.Contains(w.Body.String(), root) {
			t.Fatalf("log page %s leaked private data: %s", target, w.Body.String())
		}
		var page p.LogPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode page %s: %v — %s", target, err, w.Body.String())
		}
		return page
	}
	page := decodePage("/api/logs?project=" + pr.Name + "&issue=opaque&page=1")
	if page.Complete || len(page.Incomplete) == 0 {
		t.Fatalf("issue log query did not expose its audit gap: %+v", page)
	}
	for _, g := range page.Incomplete {
		if g.Scope == "*" {
			t.Fatalf("issue query claimed an unrouted gap: %+v", g)
		}
	}
	if page.Incomplete[0].Scope != pr.Name+"#opaque" || !strings.Contains(page.Incomplete[0].Reason, "待补") {
		t.Fatalf("issue query gap = %+v", page.Incomplete)
	}
	projectPage := decodePage("/api/logs?project=" + pr.Name + "&page=1")
	if projectPage.Complete || len(projectPage.Incomplete) != 1 || projectPage.Incomplete[0].Scope != pr.Name+"#opaque" {
		t.Fatalf("project log query gaps = %+v", projectPage.Incomplete)
	}
	allPage := decodePage("/api/logs?page=1")
	if allPage.Complete || len(allPage.Incomplete) != 2 {
		t.Fatalf("global log query gaps = %+v", allPage.Incomplete)
	}
	otherPage := decodePage("/api/logs?project=" + pr.Name + "&issue=other&page=1")
	if !otherPage.Complete || len(otherPage.Incomplete) != 0 {
		t.Fatalf("unrelated issue query inherited a gap: %+v", otherPage.Incomplete)
	}

	// Export and manifest refuse to present the same selection as complete.
	exp, err := s.ExportLogs(ctx, p.LogQuery{Project: pr.Name, Issue: "opaque", Page: 1})
	if err == nil || exp.Complete || len(exp.Incomplete) == 0 || strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), root) {
		t.Fatalf("incomplete export = %+v err=%v", exp, err)
	}
	man, err := s.ExportManifest(ctx, p.LogQuery{Project: pr.Name, Issue: "opaque", Page: 1})
	if err != nil || man.Complete || len(man.Incomplete) == 0 {
		t.Fatalf("incomplete manifest = %+v err=%v", man, err)
	}

	// Restoring the archive and replaying fills both facts once; the same
	// authenticated entries become complete and queryable.
	unblockArchiveDir(t, s.logdir(pr.Name, "opaque"))
	unblockArchiveDir(t, s.auditLogDir())
	if st := s.RecoverAuditPreservation(ctx); st.Pending != 0 || !st.Complete {
		t.Fatalf("recovery left gaps: %+v", st)
	}
	page = decodePage("/api/logs?project=" + pr.Name + "&issue=opaque&page=1")
	if !page.Complete || len(page.Incomplete) != 0 || len(page.Events) != 1 || page.Events[0].ID != res.EventID {
		t.Fatalf("recovered issue page = %+v", page)
	}
	w = request(t, h, "/api/logs?page=1", true)
	if w.Code != http.StatusOK {
		t.Fatalf("recovered global logs = %d %s", w.Code, w.Body.String())
	}
	var recovered struct {
		Events []struct {
			ID      string `json:"id"`
			Project string `json:"project"`
			Issue   string `json:"issue"`
		} `json:"events"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &recovered); err != nil {
		t.Fatal(err)
	}
	foundRouted, foundUnrouted := false, false
	for _, e := range recovered.Events {
		if e.ID == res.EventID && e.Project == pr.Name && e.Issue == "opaque" {
			foundRouted = true
		}
		if e.ID == ur.EventID && e.Project == "" && e.Issue == "" {
			foundUnrouted = true
		}
	}
	if !foundRouted || !foundUnrouted {
		t.Fatalf("recovered global logs missing facts: %+v", recovered.Events)
	}
	w = request(t, h, "/api/status", true)
	var after struct {
		AuditPreservation p.AuditPreservationStatus `json:"audit_preservation"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if after.AuditPreservation.Pending != 0 || !after.AuditPreservation.Complete || len(after.AuditPreservation.Gaps) != 0 {
		t.Fatalf("status after recovery = %+v", after.AuditPreservation)
	}
}

// Both-writes-failed runtime loss also surfaces in the bounded log-query
// gap view for its known scope, and remains visible after storage recovers
// because the missing fact cannot be replayed from disk.
func TestAuditUnpreservedSignalVisibleInLogQueryGaps(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	if _, err := s.RebuildLogIndex(ctx); err != nil {
		t.Fatal(err)
	}
	blockArchiveDir(t, s.logdir(pr.Name, "opaque"))
	blockSpool(t, s)
	r := s.PreserveAudit(ctx, auditTestEvent("opaque", "req-lost-query"))
	if r.Outcome != p.AuditUnpreserved {
		t.Fatalf("both-fail result = %+v", r)
	}
	unblockArchiveDir(t, s.logdir(pr.Name, "opaque"))
	unblockSpool(t, s)

	page, err := s.LogsPage(ctx, p.LogQuery{Project: pr.Name, Issue: "opaque", Page: 1})
	if err != nil {
		t.Fatal(err)
	}
	if page.Complete || len(page.Incomplete) == 0 {
		t.Fatalf("lost audit fact not visible in query gap: %+v", page)
	}
	found := false
	for _, g := range page.Incomplete {
		if g.Scope == pr.Name+"#opaque" && strings.Contains(g.Reason, "未保全") {
			found = true
		}
		if strings.Contains(g.Reason, "secret-value") {
			t.Fatalf("loss gap leaked secret: %q", g.Reason)
		}
	}
	if !found {
		t.Fatalf("loss gap missing from query: %+v", page.Incomplete)
	}
	other, err := s.LogsPage(ctx, p.LogQuery{Project: pr.Name, Issue: "other", Page: 1})
	if err != nil || !other.Complete || len(other.Incomplete) != 0 {
		t.Fatalf("unrelated issue inherited loss gap: %+v err=%v", other, err)
	}
}

// A process crash after the archive original was committed but before the
// log projection was updated must not hide the recovered audit fact: the
// pending spool marker survives and startup recovery repairs the index
// before removing it.
func TestAuditRecoveryRepairsInterruptedIndexUpdate(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	if _, err := s.RebuildLogIndex(ctx); err != nil {
		t.Fatal(err)
	}
	blockArchiveDir(t, s.logdir(pr.Name, "opaque"))
	e := auditTestEvent("opaque", "req-index-crash")
	res := s.PreserveAudit(ctx, e)
	if res.Outcome != p.AuditPreservedPending || res.EventID == "" {
		t.Fatalf("preserve pending = %+v", res)
	}
	raw, err := os.ReadFile(s.auditSpoolPath(res.EventID))
	if err != nil {
		t.Fatal(err)
	}
	var rec preservedAudit
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	// Simulate the archive commit succeeding while the process dies before
	// the index update and spool cleanup.
	unblockArchiveDir(t, s.logdir(pr.Name, "opaque"))
	if err := os.MkdirAll(s.logdir(pr.Name, "opaque"), 0o700); err != nil {
		t.Fatal(err)
	}
	archived := rec.Event
	if err := s.atomicWrite(filepath.Join(s.logdir(pr.Name, "opaque"), archived.ID+".json"), archived); err != nil {
		t.Fatal(err)
	}
	page, err := s.LogsPage(ctx, p.LogQuery{Project: pr.Name, Issue: "opaque", Page: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 0 {
		t.Fatalf("interrupted commit should look unindexed before recovery: %+v", page)
	}
	if st := s.RecoverAuditPreservation(ctx); st.Pending != 0 || !st.Complete {
		t.Fatalf("recovery left pending marker: %+v", st)
	}
	page, err = s.LogsPage(ctx, p.LogQuery{Project: pr.Name, Issue: "opaque", Page: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !page.Complete || len(page.Incomplete) != 0 || len(page.Events) != 1 || page.Events[0].ID != res.EventID {
		t.Fatalf("recovered audit fact missing from repaired index: %+v", page)
	}
	// A restarted Server still sees the repaired record once.
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	es := manualAuditLogs(t, restarted, pr.Name, "opaque", "channel")
	if len(es) != 1 || es[0].ID != res.EventID {
		t.Fatalf("restart changed recovered fact: %+v", es)
	}
}

// A temporarily unwritable archive preserves the manual refused/accepted
// audit facts without changing either business outcome: stale approval
// still returns its refusal reason, accepted approval still delivers once,
// and recovery supplements both audit records without repeating a write.
func TestManualAuditArchiveFailureDoesNotOverrideBusiness(t *testing.T) {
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
	blocker := s.logdir(pr.Name, j.Issue.ID)
	backup := blockExistingArchiveDir(t, blocker)

	stale := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: "stalehead",
		Source: "web", Actor: "web:basic:alice", RequestID: "req-stale-gap"}
	if err := s.Act(ctx, stale); err == nil || !strings.Contains(err.Error(), "approval requires") || strings.Contains(err.Error(), "审计") {
		t.Fatalf("refusal during archive outage = %v", err)
	}
	if f.merges != 0 {
		t.Fatalf("stale refusal merged: %d", f.merges)
	}
	accepted := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-ok-gap"}
	if err := s.Act(ctx, accepted); err != nil {
		t.Fatalf("accepted approval during archive outage = %v", err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("business delivery did not run once: merges=%d closes=%d", f.merges, f.closes)
	}
	st := s.AuditPreservationStatus(ctx)
	if st.Pending < 2 || st.Complete || len(st.Gaps) < 2 {
		t.Fatalf("manual audit gaps = %+v", st)
	}
	for _, g := range st.Gaps {
		if g.Scope != pr.Name+"#"+j.Issue.ID {
			t.Fatalf("manual gap scope wrong: %+v", g)
		}
	}

	unblockExistingArchiveDir(t, blocker, backup)
	if st = s.RecoverAuditPreservation(ctx); st.Pending != 0 || !st.Complete {
		t.Fatalf("manual audit recovery left gaps: %+v", st)
	}
	es := manualAuditLogs(t, s, pr.Name, j.Issue.ID, "approve")
	if len(es) != 2 {
		t.Fatalf("recovered manual audit count = %d: %+v", len(es), es)
	}
	seen := map[string]*p.Event{}
	for i := range es {
		if es[i].Audit != nil {
			seen[es[i].Audit.RequestID] = &es[i]
		}
	}
	if seen["req-stale-gap"] == nil || seen["req-stale-gap"].Audit.Outcome != "rejected" ||
		!strings.Contains(seen["req-stale-gap"].Audit.Reason, "approval requires") {
		t.Fatalf("recovered refusal wrong: %+v", seen["req-stale-gap"])
	}
	if seen["req-ok-gap"] == nil || seen["req-ok-gap"].Audit.Outcome != "accepted" ||
		!strings.Contains(seen["req-ok-gap"].Audit.Effect, r.Head) {
		t.Fatalf("recovered acceptance wrong: %+v", seen["req-ok-gap"])
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("audit recovery repeated external writes: merges=%d closes=%d", f.merges, f.closes)
	}
}

// Cancellation stays a successful business result when its audit cannot
// be archived yet, and the preserved record replays once after recovery.
func TestManualAuditCancelArchiveFailurePreservesFact(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	blockArchiveDir(t, s.logdir(pr.Name, j.Issue.ID))
	cancel := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "cancel",
		Source: "web", Actor: "web:basic:alice", RequestID: "req-cancel-gap"}
	if err := s.Act(ctx, cancel); err != nil {
		t.Fatalf("cancel during archive outage = %v", err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "cancelled" {
		t.Fatalf("cancel business result not saved: %+v", d.Hold)
	}
	st := s.AuditPreservationStatus(ctx)
	if st.Pending != 1 || st.Complete || len(st.Gaps) != 1 || st.Gaps[0].Scope != pr.Name+"#"+j.Issue.ID {
		t.Fatalf("cancel audit gap = %+v", st)
	}
	unblockArchiveDir(t, s.logdir(pr.Name, j.Issue.ID))
	if st = s.RecoverAuditPreservation(ctx); st.Pending != 0 || !st.Complete {
		t.Fatalf("cancel recovery left gaps: %+v", st)
	}
	es := manualAuditLogs(t, s, pr.Name, j.Issue.ID, "cancel")
	if len(es) != 1 || es[0].Audit == nil || es[0].Audit.RequestID != "req-cancel-gap" ||
		es[0].Audit.Outcome != "accepted" || !strings.Contains(es[0].Audit.Effect, "取消") {
		t.Fatalf("recovered cancel audit = %+v", es)
	}
}

// Even when both audit writes fail, an already accepted human decision
// keeps its business result and the runtime loss signal stays explicit.
func TestManualAuditBothWritesFailedKeepsCancelResult(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	blockArchiveDir(t, s.logdir(pr.Name, j.Issue.ID))
	blockSpool(t, s)
	cancel := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "cancel",
		Source: "web", Actor: "web:basic:alice", RequestID: "req-cancel-lost"}
	if err := s.Act(ctx, cancel); err != nil {
		t.Fatalf("cancel must keep its business result despite audit loss: %v", err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "cancelled" {
		t.Fatalf("cancel business result lost: %q", d.Hold)
	}
	st := s.AuditPreservationStatus(ctx)
	if st.Unpreserved != 1 || st.Complete || st.LastUnpreserved == nil ||
		st.LastUnpreserved.Scope != pr.Name+"#"+j.Issue.ID ||
		strings.Contains(st.LastUnpreserved.Reason, root) {
		t.Fatalf("cancel audit loss signal = %+v", st)
	}
}

// A pending copy left behind after the archive already holds the exact
// fact is cleaned by the ordinary replay path as well as recovery, with no
// duplicate archive record.
func TestAuditReplayCleansLeftoverSpoolIdempotently(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	blockArchiveDir(t, s.logdir(pr.Name, "opaque"))
	e := auditTestEvent("opaque", "req-leftover")
	res := s.PreserveAudit(ctx, e)
	if res.Outcome != p.AuditPreservedPending || res.EventID == "" {
		t.Fatalf("preserve pending = %+v", res)
	}
	raw, err := os.ReadFile(s.auditSpoolPath(res.EventID))
	if err != nil {
		t.Fatal(err)
	}
	var rec preservedAudit
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	unblockArchiveDir(t, s.logdir(pr.Name, "opaque"))
	if err := os.MkdirAll(s.logdir(pr.Name, "opaque"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.atomicWrite(filepath.Join(s.logdir(pr.Name, "opaque"), rec.Event.ID+".json"), rec.Event); err != nil {
		t.Fatal(err)
	}
	replay := e
	replay.Time = "2099-01-01T00:00:00Z"
	got := s.PreserveAudit(ctx, replay)
	if got.Outcome != p.AuditArchived || got.EventID != res.EventID {
		t.Fatalf("replay with leftover spool = %+v", got)
	}
	if _, err := os.Stat(s.auditSpoolPath(res.EventID)); !os.IsNotExist(err) {
		t.Fatalf("leftover spool not removed: %v", err)
	}
	if st := s.AuditPreservationStatus(ctx); st.Pending != 0 || !st.Complete {
		t.Fatalf("leftover spool status = %+v", st)
	}
	if es := manualAuditLogs(t, s, pr.Name, "opaque", "channel"); len(es) != 1 || es[0].ID != res.EventID {
		t.Fatalf("replay duplicated or lost fact: %+v", es)
	}
	// Another replay is still an archived dedupe.
	if got := s.PreserveAudit(ctx, replay); got.Outcome != p.AuditArchived || got.EventID != res.EventID {
		t.Fatalf("second replay = %+v", got)
	}
	if es := manualAuditLogs(t, s, pr.Name, "opaque", "channel"); len(es) != 1 {
		t.Fatalf("second replay duplicated fact: %+v", es)
	}
}

// Adopting a body under an archive outage keeps the single external body
// write and its verified result; recovery supplements the accepted/applied
// audit history without rewriting the body.
func TestManualBodyAuditArchiveFailureKeepsVerifiedResult(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	id := openProposalID(t, s, pr, j.Issue.ID)
	blocker := s.logdir(pr.Name, j.Issue.ID)
	backup := blockExistingArchiveDir(t, blocker)
	adopt := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "adopt_body", Digest: id,
		RequestID: "req-body-gap", Source: "web", Actor: "web:basic:alice"}
	if err := s.Act(ctx, adopt); err != nil {
		t.Fatalf("body adopt during archive outage = %v", err)
	}
	if f.edits != 1 {
		t.Fatalf("body edits = %d, want 1", f.edits)
	}
	if got, _ := f.Get(ctx, j.Issue.ID); got.Body != "new body" {
		t.Fatalf("body not applied: %q", got.Body)
	}
	unblockExistingArchiveDir(t, blocker, backup)
	if st := s.RecoverAuditPreservation(ctx); st.Pending != 0 || !st.Complete {
		t.Fatalf("body audit recovery left gaps: %+v", st)
	}
	es := manualAuditLogs(t, s, pr.Name, j.Issue.ID, "adopt_body")
	var outcomes []string
	for _, e := range es {
		if e.Audit != nil && e.Audit.RequestID == "req-body-gap" {
			outcomes = append(outcomes, e.Audit.Outcome)
		}
	}
	if strings.Join(outcomes, ",") != "accepted,applied" {
		t.Fatalf("recovered body audit outcomes = %v", outcomes)
	}
	if f.edits != 1 {
		t.Fatalf("audit recovery repeated the body write: %d", f.edits)
	}
}
