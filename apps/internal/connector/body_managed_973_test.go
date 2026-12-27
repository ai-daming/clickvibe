package connector

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #973: a Server-certified Web Console admin decides the open body
// proposal of any issue — Feishu-created, Web-created, or an existing issue
// with no original Web session — while every version, race and audit rule
// stays in force and unauthenticated callers still cannot decide.

// feishuProposalItem is an open proposal on an issue that never had a Web
// conversation: it was created through Feishu (#951), so no proposer
// binding exists for any Web identity.
func feishuProposalItem() protocol.Item {
	it := proposalItem("dg973")
	it.Issue.ID = "973"
	return it
}

func TestManagedAdminDecidesWithoutOriginalWebSession(t *testing.T) {
	desk := newAuditDesk()
	desk.addItem("demo", feishuProposalItem())
	e := mustEngine(t, desk.mockDesk, nil, t.TempDir())
	ctx := context.Background()
	// No Web conversation binding exists: the legacy proposer-only entry
	// refuses even the console admin identity, without a desk action.
	if err := e.DecideBodyWithRequest(ctx, "web:basic:admin", "demo", "973", true, "dg973", "", "req-managed-blocked"); err == nil ||
		!strings.Contains(err.Error(), "仅原提出人") {
		t.Fatalf("proposer-only entry must still refuse a cross-channel issue: %v", err)
	}
	if acts := desk.actSnapshot(); len(acts) != 0 {
		t.Fatalf("refused managed identity must not act: %+v", acts)
	}
	// The Server-certified admin decides the same proposal directly.
	if err := e.DecideBodyManaged(ctx, "web:basic:admin", "demo", "973", true, "dg973", "", "req-managed-adopt"); err != nil {
		t.Fatal(err)
	}
	acts := desk.actSnapshot()
	if len(acts) != 1 || acts[0].Action != "adopt_body" || acts[0].Issue != "973" ||
		acts[0].Digest != "dg973" || acts[0].Actor != "web:basic:admin" ||
		acts[0].Source != "web" || acts[0].RequestID != "req-managed-adopt" {
		t.Fatalf("managed adopt action provenance: %+v", acts)
	}
	// A managed reject works the same way on a fresh proposal.
	patchItem(t, desk.mockDesk, "demo", "973", func(it *protocol.Item) {
		it.Proposal = &protocol.Proposal{Title: "再修", Body: "body-v2", Digest: "iss-973-v2", ID: "dg973b"}
	})
	if err := e.DecideBodyManaged(ctx, "web:basic:admin", "demo", "973", false, "dg973b", "维持原文", "req-managed-reject"); err != nil {
		t.Fatal(err)
	}
	acts = desk.actSnapshot()
	if len(acts) != 2 || acts[1].Action != "reject_body" || acts[1].Digest != "dg973b" {
		t.Fatalf("managed reject action: %+v", acts)
	}
}

func TestManagedAdminKeepsVersionRaceAndDuplicateRules(t *testing.T) {
	desk := newAuditDesk()
	desk.addItem("demo", feishuProposalItem())
	e := mustEngine(t, desk.mockDesk, nil, t.TempDir())
	ctx := context.Background()
	// A stale view must refuse even for a certified admin: the token binds
	// the decision to the exact proposal the admin saw.
	if err := e.DecideBodyManaged(ctx, "web:basic:admin", "demo", "973", true, "stale", "", "req-managed-stale"); err == nil ||
		!strings.Contains(err.Error(), "提案已更新") {
		t.Fatalf("managed stale digest must refuse: %v", err)
	}
	if acts := desk.actSnapshot(); len(acts) != 0 {
		t.Fatalf("stale managed decision must not act: %+v", acts)
	}
	// Adopt once; a duplicate managed submission finds no open proposal.
	if err := e.DecideBodyManaged(ctx, "web:basic:admin", "demo", "973", true, "dg973", "", "req-managed-first"); err != nil {
		t.Fatal(err)
	}
	patchItem(t, desk.mockDesk, "demo", "973", func(it *protocol.Item) { it.Proposal = nil })
	if err := e.DecideBodyManaged(ctx, "web:basic:admin", "demo", "973", true, "dg973", "", "req-managed-dup"); err == nil ||
		!strings.Contains(err.Error(), "没有待确认") {
		t.Fatalf("duplicate managed decision must refuse: %v", err)
	}
	if acts := desk.actSnapshot(); len(acts) != 1 {
		t.Fatalf("duplicate managed decision must not re-act: %+v", acts)
	}
}

// The Web route never lets a caller certify itself: the managed authority
// arrives only through the identity the Server stamps after its own
// management authentication, so a handler reached without that stamp —
// forged Basic credentials, a bare mount, a stolen session — still gets the
// proposer-only refusal and an audit record naming the real caller.
func TestBodyDecisionRouteWithoutServerStampCannotDecide(t *testing.T) {
	desk := newAuditDesk()
	desk.addItem("demo", feishuProposalItem())
	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)
	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "973",
		"accept": true, "digest": "dg973", "request_id": "req-forged"})
	res, raw := c.do("POST", "/api/issues/body", "application/json", string(body), "admin")
	if res.StatusCode != 403 {
		t.Fatalf("forged authority must get 403, got %d %s", res.StatusCode, raw)
	}
	if acts := desk.actSnapshot(); len(acts) != 0 {
		t.Fatalf("forged authority must not act: %+v", acts)
	}
	audits := desk.auditEvents()
	if len(audits) != 1 || audits[0].Audit.Outcome != "rejected" ||
		audits[0].Audit.Actor != "web:basic:admin" || !strings.Contains(audits[0].Audit.Reason, "仅原提出人") {
		t.Fatalf("forged authority audit: %+v", audits)
	}
}
