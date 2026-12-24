package connector

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// auditDesk wraps the in-memory desk with the required AuditPreserver so the
// connector's manual-operation metadata and pre-check refusals can be
// asserted exactly as the Server would receive them.
type auditDesk struct {
	*mockDesk
	amu    sync.Mutex
	audits []protocol.Event
}

func newAuditDesk() *auditDesk { return &auditDesk{mockDesk: newMockDesk()} }

func (d *auditDesk) RecordAudit(_ context.Context, e protocol.Event) error {
	d.amu.Lock()
	defer d.amu.Unlock()
	d.audits = append(d.audits, e)
	return nil
}

func (d *auditDesk) PreserveAudit(ctx context.Context, e protocol.Event) protocol.AuditWriteResult {
	if err := d.RecordAudit(ctx, e); err != nil {
		return protocol.AuditWriteResult{Outcome: protocol.AuditUnpreserved, EventID: e.ID, Diagnostic: err.Error()}
	}
	return protocol.AuditWriteResult{Outcome: protocol.AuditArchived, EventID: e.ID}
}

func (d *auditDesk) auditEvents() []protocol.Event {
	d.amu.Lock()
	defer d.amu.Unlock()
	// These tests assert one manual-operation audit event per action; the
	// connector's own channel receipt events (Role=connector) are asserted
	// separately in audit_test.go and never replace a human audit record.
	out := make([]protocol.Event, 0, len(d.audits))
	for _, e := range d.audits {
		if e.Role == "human" && e.Agent == "operator" {
			out = append(out, e)
		}
	}
	return out
}

func (d *auditDesk) actSnapshot() []protocol.Action {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]protocol.Action(nil), d.acts...)
}

// Web manual actions carry the authenticated actor and the console request
// id into the Server action; a stale approval refused before desk.Act is
// still recorded once as a structured human rejection with the seen and
// current candidate.
func TestWebActionManualAuditMetadataAndStaleRefusal(t *testing.T) {
	desk := newAuditDesk()
	head := "abc123def456"
	desk.addItem("demo", protocol.Item{
		Status: "approval",
		Issue:  protocol.Issue{ID: "d1", Title: "t"},
		PR:     protocol.PR{ID: "pr1", Branch: "cv/d1", Head: head, Base: "bas"},
	})
	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)

	post := func(head, requestID string) (*http.Response, []byte) {
		body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1",
			"action": "approve", "head": head, "request_id": requestID})
		return c.do("POST", "/api/actions", "application/json", string(body), "alice")
	}
	// Stale approval: refused before desk.Act, recorded as one rejection.
	res, _ := post("old000aaa111", "req-web-stale")
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("stale head status = %d, want 409", res.StatusCode)
	}
	if acts := desk.actSnapshot(); len(acts) != 0 {
		t.Fatalf("stale approval must not act: %+v", acts)
	}
	audits := desk.auditEvents()
	if len(audits) != 1 {
		t.Fatalf("stale approval audits = %d, want 1: %+v", len(audits), audits)
	}
	rej := audits[0]
	if rej.Role != "human" || rej.Agent != "operator" || rej.Kind != "approve" ||
		rej.Project != "demo" || rej.Issue != "d1" || rej.Candidate != "old000aaa111" || rej.Audit == nil {
		t.Fatalf("stale audit shape: %+v", rej)
	}
	if rej.Audit.Source != "web" || rej.Audit.Entry != "web_actions" || rej.Audit.Actor != "web:basic:alice" ||
		rej.Audit.RequestID != "req-web-stale" || rej.Audit.Outcome != "rejected" ||
		!strings.Contains(rej.Audit.Reason, "候选不一致") || !strings.Contains(rej.Audit.Effect, head) {
		t.Fatalf("stale audit facts: %+v", rej.Audit)
	}

	// Accepted approval carries the same provenance to the desk action so
	// the Server's own audit record names the entry, actor and request.
	res, raw := post(head, "req-web-ok")
	if res.StatusCode != 200 {
		t.Fatalf("approve status %d body %s", res.StatusCode, raw)
	}
	acts := desk.actSnapshot()
	if len(acts) != 1 {
		t.Fatalf("accepted approve acts = %+v", acts)
	}
	a := acts[0]
	if a.Source != "web" || a.Actor != "web:basic:alice" || a.RequestID != "req-web-ok" ||
		a.Head != head || a.Action != "approve" || a.MessageID != "" {
		t.Fatalf("accepted action provenance: %+v", a)
	}
}

// The Web body decision entry carries the authenticated proposer, the
// request id and the seen proposal token; stale/non-proposer refusals are
// persisted with that seen version and reason without calling desk.Act.
func TestWebBodyDecisionManualAuditRefusals(t *testing.T) {
	desk := newAuditDesk()
	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	issueID := "d555"
	h.eng.mu.Lock()
	pv := h.eng.st.newConversation("web", "web:basic:alice", "demo", "")
	pv.IssueID = issueID
	h.eng.mu.Unlock()
	prop := proposalItem("dg1")
	prop.Issue.ID = issueID
	desk.addItem("demo", prop)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)
	post := func(user, requestID, digest string) (*http.Response, []byte) {
		body, _ := json.Marshal(map[string]any{"project": "demo", "issue": issueID,
			"accept": true, "digest": digest, "request_id": requestID})
		return c.do("POST", "/api/issues/body", "application/json", string(body), user)
	}
	// Non-proposer: refused and audited as rejected with the known actor.
	res, _ := post("bob", "req-body-foreign", "dg1")
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("non-proposer status = %d", res.StatusCode)
	}
	// Stale proposal token: refused with the seen version and current one.
	res, _ = post("alice", "req-body-stale", "stale-digest")
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("stale digest status = %d", res.StatusCode)
	}
	if acts := desk.actSnapshot(); len(acts) != 0 {
		t.Fatalf("refusals must not act: %+v", acts)
	}
	audits := desk.auditEvents()
	if len(audits) != 2 {
		t.Fatalf("body refusal audits = %d, want 2: %+v", len(audits), audits)
	}
	foreign, stale := audits[0], audits[1]
	if foreign.Kind != "adopt_body" || foreign.Audit.Source != "web" || foreign.Audit.Entry != "web_body" ||
		foreign.Audit.Actor != "web:basic:bob" || foreign.Audit.RequestID != "req-body-foreign" ||
		foreign.Audit.Outcome != "rejected" || !strings.Contains(foreign.Audit.Reason, "仅原提出人") {
		t.Fatalf("foreign refusal audit: %+v %+v", foreign, foreign.Audit)
	}
	if stale.Kind != "adopt_body" || stale.Candidate != "" || stale.Audit.Version != "stale-digest" ||
		stale.Audit.Actor != "web:basic:alice" || stale.Audit.RequestID != "req-body-stale" ||
		stale.Audit.Outcome != "rejected" || !strings.Contains(stale.Audit.Reason, "提案已更新") ||
		!strings.Contains(stale.Audit.Effect, "dg1") {
		t.Fatalf("stale body refusal audit: %+v %+v", stale, stale.Audit)
	}

	// The accepted decision reaches desk.Act with the same provenance and
	// proposal token, so the Server audit binds the exact proposal version.
	res, raw := post("alice", "req-body-ok", "dg1")
	if res.StatusCode != 200 {
		t.Fatalf("accepted body decision status %d body %s", res.StatusCode, raw)
	}
	acts := desk.actSnapshot()
	if len(acts) != 1 {
		t.Fatalf("accepted body acts = %+v", acts)
	}
	if a := acts[0]; a.Action != "adopt_body" || a.Source != "web" ||
		a.Actor != "web:basic:alice" || a.RequestID != "req-body-ok" || a.Digest != "dg1" {
		t.Fatalf("accepted body action provenance: %+v", a)
	}
}

func newAuditCardHub(t *testing.T, fake *cardFake, dir string) (*feishuHub, *auditDesk) {
	t.Helper()
	desk := newAuditDesk()
	desk.projects = []string{"demo"}
	cfg := Config{DataDir: dir}
	cfg.Feishu = FeishuConfig{
		BaseURL: fake.server(t).URL, AppID: "cli_card", AppSecret: "card-secret", VerificationToken: "vtok-card",
		Project: "demo", AllowedUsers: []string{"ou_a", "ou_b", "ou_app"}, Approvers: []string{"ou_app"},
	}
	eng, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	return newFeishuHub(eng, cfg.Feishu), desk
}

func waitAudits(t *testing.T, desk *auditDesk, n int) []protocol.Event {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if es := desk.auditEvents(); len(es) >= n {
			return es
		}
	}
	t.Fatalf("timed out waiting for %d audit events: %+v", n, desk.auditEvents())
	return nil
}

// Feishu card actions carry the recognized actor (open_id), platform
// message id and callback correlation id; a signed card whose candidate
// moved is refused with a persisted human rejection naming both the seen
// card head and the current head; platform redelivery never acts or
// records twice.
func TestFeishuCardManualAuditMetadataAndStaleRefusal(t *testing.T) {
	fake := newCardFake()
	h, desk := newAuditCardHub(t, fake, t.TempDir())
	ctx := context.Background()
	item := cardItem(t, desk.mockDesk, "demo", protocol.Item{
		Issue: protocol.Issue{ID: "d1"}, Status: "approval",
		PR: protocol.PR{Branch: "cv/d1", Head: "h1full", Base: "b1"},
	})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	if _, err := h.sendActions(ctx, "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	buttons := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	if resp := h.handleCardAction(cardEvent(t, "ev-a1", "cli_card", "oc_g", "om_c1", "ou_app",
		bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("approve toast: %+v", resp)
	}
	if a := waitActs(t, desk.mockDesk, 1)[0]; a.Action != "approve" || a.Head != "h1full" ||
		a.Source != "feishu" || a.Actor != "feishu:ou_app" || a.RequestID != "om_c1" ||
		a.MessageID != "om_c1" || a.ExpectedStatus != "approval" {
		t.Fatalf("accepted card provenance: %+v", a)
	}
	// Platform redelivery of the same event/message is deduped before the
	// desk action and records no second audit event.
	if resp := h.handleCardAction(cardEvent(t, "ev-a1", "cli_card", "oc_g", "om_c1", "ou_app",
		bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "error", "已提交过") {
		t.Fatalf("duplicate callback: %+v", resp)
	}
	if es := desk.auditEvents(); len(es) != 0 {
		t.Fatalf("duplicate callback recorded new audit: %+v", es)
	}
	assertActCount(t, desk.mockDesk, 1)

	// The candidate moved after the card was sent: the click is refused
	// locally (no desk.Act) and recorded as one rejection naming both heads.
	patchItem(t, desk.mockDesk, "demo", "d1", func(it *protocol.Item) { it.PR.Head = "h2full" })
	if resp := h.handleCardAction(cardEvent(t, "ev-stale", "cli_card", "oc_g", "om_cstale", "ou_app",
		bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("stale card accepted for checking: %+v", resp)
	}
	es := waitAudits(t, desk, 1)
	if len(es) != 1 {
		t.Fatalf("stale card audit count = %d: %+v", len(es), es)
	}
	rej := es[0]
	if rej.Role != "human" || rej.Agent != "operator" || rej.Kind != "approve" ||
		rej.Candidate != "h1full" || rej.Audit == nil {
		t.Fatalf("stale card audit shape: %+v", rej)
	}
	if rej.Audit.Source != "feishu" || rej.Audit.Entry != "feishu_card" ||
		rej.Audit.Actor != "feishu:ou_app" || rej.Audit.RequestID != "om_cstale" ||
		rej.Audit.MessageID != "om_cstale" || rej.Audit.Outcome != "rejected" ||
		!strings.Contains(rej.Audit.Reason, "候选已更新") || !strings.Contains(rej.Audit.Effect, "h2full") {
		t.Fatalf("stale card audit facts: %+v", rej.Audit)
	}
	assertActCount(t, desk.mockDesk, 1)
}

// A Feishu proposal card kept from an older proposal token is refused after
// re-reading the item and records the seen proposal version in the audit;
// the action never reaches the desk.
func TestFeishuBodyProposalStaleCardAudit(t *testing.T) {
	fake := newCardFake()
	h, desk := newAuditCardHub(t, fake, t.TempDir())
	ctx := context.Background()
	item := cardItem(t, desk.mockDesk, "demo", proposalItem("dg1"))
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "541", false)
	if _, err := h.sendActions(ctx, "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	buttons := proposalButtons(t, waitChan(t, fake.cards).cardRaw)
	// The proposal was replaced after the card was rendered.
	patchItem(t, desk.mockDesk, "demo", "541", func(it *protocol.Item) {
		it.Proposal = proposalItem("dg2").Proposal
	})
	if resp := h.handleCardAction(cardEvent(t, "ev-p1", "cli_card", "oc_g", "om_p1", "ou_a",
		bindMap(t, buttons["adopt_body"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("stale proposal card accepted for checking: %+v", resp)
	}
	es := waitAudits(t, desk, 1)
	if len(es) != 1 {
		t.Fatalf("stale proposal audit count = %d: %+v", len(es), es)
	}
	e := es[0]
	if e.Kind != "adopt_body" || e.Audit == nil || e.Audit.Source != "feishu" ||
		e.Audit.Entry != "feishu_card" || e.Audit.Actor != "feishu:ou_a" ||
		e.Audit.RequestID != "card-ev-p1" || e.Audit.MessageID != "om_p1" ||
		e.Audit.Version != "dg1" || e.Audit.Outcome != "rejected" ||
		!strings.Contains(e.Audit.Reason, "提案已处理或有更新") ||
		!strings.Contains(e.Audit.Effect, "dg2") {
		t.Fatalf("stale proposal audit: %+v %+v", e, e.Audit)
	}
	assertActCount(t, desk.mockDesk, 0)
}
