package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// An accepted inbound message persists its raw correlation and received
// fact atomically with the queue entry; if the process stops before the
// Server audit call, restart replays exactly that received fact.
func TestInboundQueuePersistsReceivedAuditAndBackfillsAfterRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{DataDir: dir, Feishu: FeishuConfig{
		socketChat: "oc_g", AppID: "cli_x", AppSecret: "app-secret", Project: "demo",
	}}
	eng, err := newEngine(newMockDesk(), cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	job := fsJob{AppID: "cli_x", Project: "demo", Chat: "oc_g", Root: "om_root", User: "ou_a",
		Who: fsIdentity(fsChatGrp, "oc_g", "om_root", "ou_a"), Kind: fsChatGrp,
		MsgID: "om_in", EventID: "ev-in-1", Text: "需求"}
	enq := auditFact{Project: "demo", Entry: auditEntryWebhook, Outcome: auditEnqueued,
		Actor: feishuActor("ou_a"), RequestID: "ev-in-1", MessageID: "om_in",
		Effect: "chat=oc_g root=om_root"}.event(eng.now())
	first, err := eng.acceptWithAudit(&job, []protocol.Event{enq}, "ev-in-1", fsDedupMid+"om_in")
	if err != nil || !first {
		t.Fatalf("acceptWithAudit: first=%v err=%v", first, err)
	}
	// Simulate a kill before the hub delivered the audit event.
	raw, err := os.ReadFile(filepath.Join(dir, "connector-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"event_id":"ev-in-1"`) ||
		!strings.Contains(string(raw), `"audit_inbox"`) {
		t.Fatalf("queue/audit correlation not persisted with state: %s", raw)
	}
	desk2 := newMockDesk()
	eng2, err := newEngine(desk2, cfg)
	if err != nil {
		t.Fatalf("restart newEngine: %v", err)
	}
	var got *protocol.Event
	for _, ev := range desk2.auditSnapshot() {
		if ev.ID == enq.ID {
			copy := ev
			got = &copy
		}
	}
	if got == nil || got.Audit == nil || got.Audit.Entry != auditEntryWebhook ||
		got.Audit.Outcome != auditEnqueued || got.Audit.RequestID != "ev-in-1" ||
		got.Audit.MessageID != "om_in" || got.Audit.Actor != "feishu:ou_a" ||
		got.Project != "demo" {
		t.Fatalf("restart did not backfill received fact: %+v", desk2.auditSnapshot())
	}
	eng2.mu.Lock()
	left := len(eng2.st.st.AuditInbox)
	eng2.mu.Unlock()
	if left != 0 {
		t.Fatalf("recovered inbox was not cleared: %d", left)
	}
	// A second restart replays the same deterministic event to the same
	// archive; the idempotent Server keeps a single record.
	if _, err := newEngine(desk2, cfg); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range desk2.auditSnapshot() {
		if ev.ID == enq.ID {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("idempotent received fact recorded %d times, want 1", n)
	}
}

// An accepted card callback fact persisted atomically with dedup is
// supplemented after restart without re-running the callback.
func TestCardCallbackAcceptedAuditBackfillsAfterRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(t, "")
	cfg.DataDir = dir
	desk := newMockDesk()
	eng, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatal(err)
	}
	accepted := auditFact{Project: "demo", Issue: "d1", Entry: auditEntryCardCallback,
		Outcome: auditAccepted, Actor: "feishu:ou_app", RequestID: "om_c1", MessageID: "om_c1",
		Candidate: "h1", Effect: "action=approve"}.event(eng.now())
	first, err := eng.acceptWithAudit(nil, []protocol.Event{accepted}, "ev-cb-1", fsDedupMid+"om_c1")
	if err != nil || !first {
		t.Fatalf("acceptWithAudit: first=%v err=%v", first, err)
	}
	desk2 := newMockDesk()
	if _, err := newEngine(desk2, cfg); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range desk2.auditSnapshot() {
		if ev.ID == accepted.ID && ev.Audit != nil &&
			ev.Audit.Entry == auditEntryCardCallback && ev.Audit.Outcome == auditAccepted &&
			ev.Audit.RequestID == "om_c1" && ev.Audit.Actor == "feishu:ou_app" &&
			ev.Candidate == "h1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("card accepted fact not supplemented: %+v", desk2.auditSnapshot())
	}
	if len(desk2.acts) != 0 {
		t.Fatalf("audit recovery repeated an action: %+v", desk2.acts)
	}
}

// When the archive and spool both refuse a manual audit fact, the connector
// ledger is the durable copy and a later process supplements it exactly
// once without repeating the action.
func TestUnpreservedManualAuditRetainedLocallyAndReplayedAfterRestart(t *testing.T) {
	dir := t.TempDir()
	bad := &scriptedPreserver{mockDesk: newMockDesk(), result: protocol.AuditWriteResult{
		Outcome: protocol.AuditUnpreserved, Diagnostic: "token=very-secret\narchive and spool unavailable",
	}}
	bad.projects = []string{"demo"}
	cfg := testConfig(t, "")
	cfg.DataDir = dir
	eng, err := newEngine(bad, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var logMu sync.Mutex
	var logs []string
	eng.logf = func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	a := protocol.Action{Project: "demo", Issue: "d1", Action: "approve", Head: "h1",
		RequestID: "req-unpreserved", Source: "web", Actor: "web:basic:alice"}
	ev := manualAuditEvent(a, "rejected", "候选不一致", "当前候选 h2；未写入")
	eng.recordManualAudit(context.Background(), ev)
	bad.mu.Lock()
	calls := len(bad.calls)
	bad.mu.Unlock()
	if calls != 1 {
		t.Fatalf("PreserveAudit calls = %d, want 1", calls)
	}
	if st := eng.auditLedger.status(); st.Pending != 1 || st.Permanent != 0 {
		t.Fatalf("unpreserved fact not held locally: %+v", st)
	}
	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(joined, "审计未落盘且未保全") || strings.Contains(joined, "very-secret") {
		t.Fatalf("unpreserved diagnostic missing or leaked: %q", joined)
	}
	// Restart with a working archive: the local copy is replayed exactly once.
	good := newMockDesk()
	good.projects = []string{"demo"}
	eng2, err := newEngine(good, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if st := eng2.auditLedger.status(); st.Pending != 0 {
		t.Fatalf("local pending not cleared after replay: %+v", st)
	}
	got := good.auditSnapshot()
	if len(got) != 1 || got[0].ID != ev.ID || got[0].Audit == nil ||
		got[0].Audit.Outcome != "rejected" || got[0].Audit.RequestID != "req-unpreserved" ||
		got[0].Audit.Actor != "web:basic:alice" || got[0].Audit.Reason != "候选不一致" {
		t.Fatalf("unpreserved fact not supplemented with exact facts: %+v", got)
	}
	// Another restart does not duplicate the fact or repeat any action.
	good2 := newMockDesk()
	good2.projects = []string{"demo"}
	eng3, err := newEngine(good2, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(good2.auditSnapshot()) != 0 || len(eng3.st.st.Convs) != 0 {
		t.Fatalf("restart replayed archived fact or repeated action")
	}
}

// Every outbound provider write persists its attempt + correlation before
// the request; after the response the attempt closes with its receipt, and
// a later restart finds no open attempt to turn into an unknown gap.
func TestOutboundAttemptPreservedBeforeWriteAndClosedAfterResponse(t *testing.T) {
	dir := t.TempDir()
	pt := newProgressTest(t, dir, nil)
	c := pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "requirements", Pulse: "收集需求"}, true)
	if r := pt.waitReq(); r.kind != "post" {
		t.Fatalf("first progress card: %+v", r)
	}
	if got := pt.conv(c.ID).ProgressCardID; got != "om_prog_1" {
		t.Fatalf("first card id not persisted: %q", got)
	}
	block := make(chan struct{})
	pt.feishu.mu.Lock()
	pt.feishu.blockFor = "om_prog_1"
	pt.feishu.block = block
	pt.feishu.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "实现中"}, false)
	}()
	req := pt.waitReq()
	if req.kind != "patch" || req.id != "om_prog_1" {
		t.Fatalf("expected blocked patch, got %+v", req)
	}
	// While the provider request is in flight the attempt is durably open
	// and its attempt audit event is already archived with correlation.
	if st := pt.eng.auditLedger.status(); st.OpenAttempts != 1 {
		t.Fatalf("in-flight attempt not open: %+v", st)
	}
	foundAttempt := false
	for _, ev := range pt.desk.auditSnapshot() {
		if ev.Audit != nil && ev.Audit.Entry == auditEntryProgressEdit &&
			ev.Audit.Outcome == auditAttemptOutcome && ev.Audit.RequestID == fsProgressSendKey("om_r1", "demo-1") &&
			ev.Audit.Version != "" && ev.Project == "demo" && ev.Issue == "demo-1" {
			foundAttempt = true
		}
	}
	if !foundAttempt {
		t.Fatalf("attempt audit event missing before provider write: %+v", pt.desk.auditSnapshot())
	}
	close(block)
	<-done
	if st := pt.eng.auditLedger.status(); st.OpenAttempts != 0 || st.PendingChecks != 0 {
		t.Fatalf("completed attempt left open: %+v", st)
	}
	foundOutcome := false
	for _, ev := range pt.desk.auditSnapshot() {
		if ev.Audit != nil && ev.Audit.Entry == auditEntryProgressEdit &&
			ev.Audit.Outcome == auditConfirmed && ev.Audit.RequestID == fsProgressSendKey("om_r1", "demo-1") {
			foundOutcome = true
		}
	}
	if !foundOutcome {
		t.Fatalf("confirmed outcome audit missing: %+v", pt.desk.auditSnapshot())
	}
	// Restart sees no open attempt and replays nothing to the new archive.
	pf2 := newProgressFeishu(t)
	pt2 := newProgressTest(t, dir, pf2)
	if len(pt2.desk.auditSnapshot()) != 0 {
		t.Fatalf("clean restart replayed a completed attempt: %+v", pt2.desk.auditSnapshot())
	}
	if pf2.posts.Load() != 0 || pf2.patches.Load() != 0 {
		t.Fatal("restart replayed an external card write")
	}
	// The next ordinary tick still patches the persisted card in place.
	pt2.clock.Add(time.Hour)
	pt2.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "继续"}, false)
	if r := pt2.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("follow-up after recovery: %+v", r)
	}
}

// An interrupted progress-card first send leaves an explicit unknown +
// pending-check gap, never re-POSTs on restart, and a later authoritative
// local fact resolves the same attempt to its final receipt.
func TestInterruptedProgressAttemptKeepsUnknownAndResolvesWithoutResend(t *testing.T) {
	dir := t.TempDir()
	pt1 := newProgressTest(t, dir, nil)
	c := pt1.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt1.eng.mu.Lock()
	c.ProgressCardID = fsProgressSentinel
	if err := pt1.eng.st.save(); err != nil {
		pt1.eng.mu.Unlock()
		t.Fatal(err)
	}
	pt1.eng.mu.Unlock()
	base := auditFact{Project: "demo", Issue: "demo-1", Entry: auditEntryProgressSend,
		RequestID: fsProgressSendKey("om_r1", "demo-1"), Version: "v1", Outcome: auditSent, Effect: "stage=requirements"}
	meta := auditAttemptMeta{Kind: "progress_send", ConvID: c.ID, Target: "om_r1", RequestID: fsProgressSendKey("om_r1", "demo-1")}
	pt1.hub.beginAttempt(meta, base)
	// Simulate the process dying with the attempt open and sentinel persisted.
	if st := pt1.eng.auditLedger.status(); st.OpenAttempts != 1 {
		t.Fatalf("attempt not persisted open: %+v", st)
	}
	pf2 := newProgressFeishu(t)
	cfg2 := Config{DataDir: dir, Feishu: FeishuConfig{
		BaseURL: pf2.server.URL, AppID: "cli_x", AppSecret: "s3cret-app",
		VerificationToken: "vtok-1", Project: "demo", AllowedUsers: []string{"ou_a"},
	}}
	desk2 := newMockDesk()
	desk2.projects = []string{"demo"}
	eng2, err := newEngine(desk2, cfg2)
	if err != nil {
		t.Fatal(err)
	}
	var logMu sync.Mutex
	var logs []string
	eng2.logf = func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	_ = newFeishuHub(eng2, cfg2.Feishu)
	if st := eng2.auditLedger.status(); st.PendingChecks != 1 {
		t.Fatalf("interrupted attempt not retained as pending check: %+v", st)
	}
	foundUnknown := false
	for _, ev := range desk2.auditSnapshot() {
		if ev.Audit != nil && ev.Audit.Entry == auditEntryProgressSend &&
			ev.Audit.Outcome == auditUnconfirmed && ev.Audit.RequestID == fsProgressSendKey("om_r1", "demo-1") &&
			strings.Contains(ev.Audit.Reason, "重启恢复") && ev.Audit.MessageID == "" {
			foundUnknown = true
		}
	}
	if !foundUnknown {
		t.Fatalf("explicit unknown audit missing: %+v", desk2.auditSnapshot())
	}
	if pf2.posts.Load() != 0 || pf2.patches.Load() != 0 {
		t.Fatal("interrupted attempt repeated an external write on restart")
	}
	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(joined, "渠道审计待核对") || strings.Contains(joined, "s3cret-app") {
		t.Fatalf("pending-check gap missing or leaked: %q", joined)
	}
	for _, line := range logs {
		if strings.ContainsAny(line, "\n\r") || len([]rune(line)) > 500 {
			t.Fatalf("diagnostic not bounded single-line: %q", line)
		}
	}
	// The authoritative card id appears (for example from a later persisted
	// fact); the next restart closes the pending check without any write.
	eng2.mu.Lock()
	if cc := eng2.st.st.Convs[c.ID]; cc != nil {
		cc.ProgressCardID = "om_prog_saved"
		if err := eng2.st.save(); err != nil {
			eng2.mu.Unlock()
			t.Fatal(err)
		}
	}
	eng2.mu.Unlock()
	pf3 := newProgressFeishu(t)
	cfg3 := cfg2
	cfg3.Feishu.BaseURL = pf3.server.URL
	desk3 := newMockDesk()
	desk3.projects = []string{"demo"}
	eng3, err := newEngine(desk3, cfg3)
	if err != nil {
		t.Fatal(err)
	}
	_ = newFeishuHub(eng3, cfg3.Feishu)
	if st := eng3.auditLedger.status(); st.PendingChecks != 0 || st.OpenAttempts != 0 {
		t.Fatalf("resolved attempt still pending: %+v", st)
	}
	foundConfirmed := false
	for _, ev := range desk3.auditSnapshot() {
		if ev.Audit != nil && ev.Audit.Entry == auditEntryProgressSend &&
			ev.Audit.Outcome == auditSent && ev.Audit.MessageID == "om_prog_saved" &&
			strings.Contains(ev.Audit.Effect, "重启核对") {
			foundConfirmed = true
		}
	}
	if !foundConfirmed {
		t.Fatalf("confirmed recovery audit missing: %+v", desk3.auditSnapshot())
	}
	if pf3.posts.Load() != 0 || pf3.patches.Load() != 0 {
		t.Fatal("recovery resolution repeated an external write")
	}
}

// An interrupted auto-root send is reconciled from the provider's read-only
// history and the persisted pending request, binds the original message and
// supplements its final audit receipt without posting again.
func TestInterruptedAutoRootReconcilesFromHistoryWithoutResend(t *testing.T) {
	fake := newFakeFeishu("fs-secret-xyz")
	dir := t.TempDir()
	d := &notifyDesk{mockDesk: newMockDesk()}
	h1, eng1 := newSocketHub(t, fake, dir, d)
	text := "#5 修一个缺陷\nhttps://example.test/demo/issues/5\n🚀 已开工，本话题播报该工单的进展，群内成员可直接回复。"
	content, _ := json.Marshal(map[string]string{"text": text})
	now := eng1.st.now()
	eng1.mu.Lock()
	conv := eng1.st.newConversation("feishu", fsAutoUser, "demo", "oc_g")
	conv.Bot = "cli_x"
	conv.Auto = true
	conv.IssueID = "5"
	conv.RootPending = &fsRootPending{Key: "root-demo-5-k", MsgType: "text", Content: string(content), First: now}
	if err := eng1.st.save(); err != nil {
		eng1.mu.Unlock()
		t.Fatal(err)
	}
	eng1.mu.Unlock()
	base := auditFact{Project: "demo", Issue: "5", Entry: auditEntryAutoRoot,
		RequestID: "root-demo-5-k", Outcome: auditSent, Effect: "auto topic root"}
	h1.beginAttempt(auditAttemptMeta{Kind: "auto_root", ConvID: conv.ID, Target: "oc_g",
		RequestID: "root-demo-5-k", LookupContent: string(content), LookupSince: now}, base)
	if st := h1.eng.auditLedger.status(); st.OpenAttempts != 1 {
		t.Fatalf("auto-root attempt not open: %+v", st)
	}
	// The provider received the original message despite the client dying
	// before its response; history carries it inside the search window.
	fake.mu.Lock()
	fake.histBase = time.Now().Add(-time.Minute)
	fake.history = []fsHistItem{{MessageID: "om_hist_root", MsgType: "text", Text: text}}
	fake.mu.Unlock()
	_, eng2 := newSocketHub(t, fake, dir, d)
	// Recovery uses only the history read and persisted request: no POST.
	select {
	case r := <-fake.roots:
		t.Fatalf("recovery repeated the auto-root POST: %+v", r)
	default:
	}
	eng2.mu.Lock()
	var root, pending string
	for _, c := range eng2.st.st.Convs {
		if c.Auto && c.IssueID == "5" {
			root = c.Root
			if c.RootPending != nil {
				pending = c.RootPending.Key
			}
		}
	}
	eng2.mu.Unlock()
	if root != "om_hist_root" || pending != "" {
		t.Fatalf("auto-root not rebound from history: root=%q pending=%q", root, pending)
	}
	if st := eng2.auditLedger.status(); st.OpenAttempts != 0 || st.PendingChecks != 0 {
		t.Fatalf("auto-root attempt not closed: %+v", st)
	}
	found := false
	for _, ev := range d.mockDesk.auditSnapshot() {
		if ev.Audit != nil && ev.Audit.Entry == auditEntryAutoRoot && ev.Audit.Outcome == auditSent &&
			ev.Audit.MessageID == "om_hist_root" && ev.Project == "demo" && ev.Issue == "5" {
			found = true
		}
	}
	if !found {
		t.Fatalf("auto-root recovered receipt missing: %+v", d.mockDesk.auditSnapshot())
	}
}

// An attempt event whose archive write was unpreserved is kept in the
// connector ledger and supplemented on restart together with the reconciled
// outcome; it never triggers another provider request.
func TestUnpreservedAttemptEventSurvivesRestartAndReconciles(t *testing.T) {
	dir := t.TempDir()
	pf := newProgressFeishu(t)
	cfg := Config{DataDir: dir, Feishu: FeishuConfig{
		BaseURL: pf.server.URL, AppID: "cli_x", AppSecret: "s3cret-app",
		VerificationToken: "vtok-1", Project: "demo", AllowedUsers: []string{"ou_a"},
	}}
	rawDesk := &scriptedPreserver{mockDesk: newMockDesk(), result: protocol.AuditWriteResult{
		Outcome:    protocol.AuditUnpreserved,
		Diagnostic: "token=s3cret-app\narchive and spool unavailable",
	}}
	rawDesk.projects = []string{"demo"}
	eng1, err := newEngine(rawDesk, cfg)
	if err != nil {
		t.Fatal(err)
	}
	hub1 := newFeishuHub(eng1, cfg.Feishu)
	eng1.mu.Lock()
	c := fsOwnedConv(eng1, fsIdentity(fsChatGrp, "oc1", "om_r1", "ou_a"), "demo", "oc1")
	c.Root, c.IssueID = "om_r1", "demo-1"
	c.ProgressCardID = fsProgressSentinel
	if err := eng1.st.save(); err != nil {
		eng1.mu.Unlock()
		t.Fatal(err)
	}
	eng1.mu.Unlock()
	base := auditFact{Project: "demo", Issue: "demo-1", Entry: auditEntryProgressSend,
		RequestID: fsProgressSendKey("om_r1", "demo-1"), Version: "v1", Outcome: auditSent, Effect: "stage=requirements"}
	att := hub1.beginAttempt(auditAttemptMeta{Kind: "progress_send", ConvID: c.ID, Target: "om_r1",
		RequestID: fsProgressSendKey("om_r1", "demo-1")}, base)
	// The test interrupts before finishAttempt: only beginAttempt ran.
	_ = att
	st := eng1.auditLedger.status()
	if st.Pending != 1 || st.OpenAttempts != 1 || st.Permanent != 0 {
		t.Fatalf("unpreserved attempt event not held locally: %+v", st)
	}
	desk2 := newMockDesk()
	desk2.projects = []string{"demo"}
	eng2, err := newEngine(desk2, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = newFeishuHub(eng2, cfg.Feishu)
	if st := eng2.auditLedger.status(); st.Pending != 0 || st.PendingChecks != 1 || st.OpenAttempts != 0 {
		t.Fatalf("restart did not close/reconcile ledger: %+v", st)
	}
	hasAttempt, hasUnknown := false, false
	for _, ev := range desk2.auditSnapshot() {
		if ev.Audit == nil || ev.Audit.RequestID != fsProgressSendKey("om_r1", "demo-1") {
			continue
		}
		switch {
		case ev.Audit.Entry == auditEntryProgressSend && ev.Audit.Outcome == auditAttemptOutcome:
			hasAttempt = true
		case ev.Audit.Entry == auditEntryProgressSend && ev.Audit.Outcome == auditUnconfirmed &&
			strings.Contains(ev.Audit.Reason, "重启恢复"):
			hasUnknown = true
		}
	}
	if !hasAttempt || !hasUnknown {
		t.Fatalf("attempt/unknown not supplemented: attempt=%v unknown=%v events=%+v", hasAttempt, hasUnknown, desk2.auditSnapshot())
	}
	if pf.posts.Load() != 0 || pf.patches.Load() != 0 {
		t.Fatal("recovery repeated external write")
	}
}

// Interrupted outbound writes without a local authoritative receipt keep an
// explicit unknown + pending-check gap on restart; none of them repeats a
// provider request.
func TestInterruptedOutboundAttemptsWithoutAuthorityKeepUnknownGaps(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		entry string
	}{
		{"card_patch", auditEntryCardPatch},
		{"card_send", auditEntryCardSend},
		{"card_notice", auditEntryCardNotice},
		{"reply", auditEntryReply},
		{"media_send", auditEntryMediaOut},
		{"reaction", auditEntryReaction},
		{"topic_reply", auditEntryTopicReply},
		{"intake_patch", auditEntryIntakeEdit},
		{"intake_fold", auditEntryIntakeFold},
		{"intake_recall", auditEntryIntakeRecall},
		{"intake_close", auditEntryIntakeClose},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			fake := newCardFake()
			dir := t.TempDir()
			h1, _ := newCardHub(t, fake, dir)
			base := auditFact{Project: "demo", Issue: "d1", Entry: tc.entry,
				RequestID: "req-" + tc.kind, Candidate: "h1", Version: "v1",
				Outcome: auditSent, Effect: "external write"}
			h1.beginAttempt(auditAttemptMeta{Kind: tc.kind, Target: "om_target",
				RequestID: "req-" + tc.kind}, base)
			h2, desk2 := newCardHub(t, fake, dir)
			if st := h2.eng.auditLedger.status(); st.PendingChecks != 1 || st.OpenAttempts != 0 {
				t.Fatalf("pending-check gap not retained: %+v", st)
			}
			found := false
			for _, ev := range desk2.auditSnapshot() {
				if ev.Audit != nil && ev.Audit.Entry == tc.entry &&
					ev.Audit.Outcome == auditUnconfirmed && ev.Audit.RequestID == "req-"+tc.kind &&
					ev.Audit.MessageID == "" && strings.Contains(ev.Audit.Reason, "重启恢复") &&
					ev.Candidate == "h1" {
					found = true
				}
			}
			if !found {
				t.Fatalf("explicit unknown audit missing: %+v", desk2.auditSnapshot())
			}
			select {
			case p := <-fake.patches:
				t.Fatalf("recovery repeated card patch: %+v", p)
			case r := <-fake.replies:
				t.Fatalf("recovery repeated reply: %s", r)
			case c := <-fake.cards:
				t.Fatalf("recovery repeated card send: %+v", c)
			default:
			}
		})
	}
}

// A media send whose per-part delivery ledger confirms receipt resolves to
// its confirmed audit outcome after restart, without another upload/send.
func TestInterruptedMediaAttemptResolvesFromDeliveryLedger(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h1, _ := newCardHub(t, fake, dir)
	bindConv(t, h1, "oc_g", "om_root", "ou_a", "d1", false)
	h1.eng.mu.Lock()
	c := fsOwnedConv(h1.eng, fsIdentity(fsChatGrp, "oc_g", "om_root", "ou_a"), "demo", "oc_g")
	c.Root, c.IssueID = "om_root", "d1"
	c.Delivery["m1"] = true
	if err := h1.eng.st.save(); err != nil {
		h1.eng.mu.Unlock()
		t.Fatal(err)
	}
	h1.eng.mu.Unlock()
	base := auditFact{Project: "demo", Issue: "d1", Entry: auditEntryMediaOut,
		RequestID: "feishu-om-material-0", Candidate: "h1", Outcome: auditSent,
		Effect: "material=m1"}
	h1.beginAttempt(auditAttemptMeta{Kind: "media_send", ConvID: c.ID, Target: "om_root",
		RequestID: "feishu-om-material-0", MaterialID: "m1"}, base)
	h2, desk2 := newCardHub(t, fake, dir)
	if st := h2.eng.auditLedger.status(); st.PendingChecks != 0 || st.OpenAttempts != 0 {
		t.Fatalf("confirmed media attempt not closed: %+v", st)
	}
	found := false
	for _, ev := range desk2.auditSnapshot() {
		if ev.Audit != nil && ev.Audit.Entry == auditEntryMediaOut &&
			ev.Audit.Outcome == auditConfirmed && ev.Audit.RequestID == "feishu-om-material-0" &&
			strings.Contains(ev.Audit.Effect, "投递账本") {
			found = true
		}
	}
	if !found {
		t.Fatalf("confirmed media recovery missing: %+v", desk2.auditSnapshot())
	}
	select {
	case c := <-fake.cards:
		t.Fatalf("recovery repeated media send: %+v", c)
	case r := <-fake.replies:
		t.Fatalf("recovery repeated media reply: %s", r)
	default:
	}
}

// A permanent same-ID conflict stays visibly held in the local ledger but
// is not retried indefinitely.
func TestPermanentAuditConflictNotRetried(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(t, "")
	cfg.DataDir = dir
	p := &scriptedPreserver{mockDesk: newMockDesk(), result: protocol.AuditWriteResult{
		Outcome: protocol.AuditUnpreserved, Diagnostic: "event ID conflict",
	}}
	p.projects = []string{"demo"}
	eng, err := newEngine(p, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ev := auditFact{Project: "demo", Issue: "d1", Entry: auditEntryWebhook,
		Outcome: auditRejected, RequestID: "ev-conflict", Reason: "refused"}.event(eng.now())
	eng.preserveAuditEvent(ev, eng.secrets, eng.logf, "渠道审计")
	if st := eng.auditLedger.status(); st.Permanent != 1 || st.Pending != 1 {
		t.Fatalf("conflict not held permanently: %+v", st)
	}
	eng.preserveAuditEvent(ev, eng.secrets, eng.logf, "渠道审计")
	p.mu.Lock()
	calls := len(p.calls)
	p.mu.Unlock()
	if calls != 1 {
		t.Fatalf("permanent conflict retried %d times", calls)
	}
}
