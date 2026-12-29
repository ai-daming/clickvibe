package server

// Issue #1027, workstream A: the public-entry HTTP acceptance for the
// verify-stage in-place re-verify. Everything rides the real surfaces end
// to end: GET /api/issues/discussion returns the item with its projected
// environment block and the bound offer, POST /api/actions settles the
// click through the connector's action pipeline into the desk's
// env_reverify entry, an independent Runner drives the reopened wait
// through the real /api/v1/exec platform-verify routes, and the origin
// query shows the recovered issue with the block gone. The binding is
// judged only in its own scope: the verify offer's ExpectedStatus is the
// record's state, never the origin item's live status, so the public
// entry must not refuse a correct click on the generic status gate.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// entryConsole wires the real connector to the real server and returns the
// joint handler the web console and the exec protocol share.
func entryConsole(t *testing.T, s *Server) http.Handler {
	t.Helper()
	ui, err := connector.New(s, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	return s.Handler(verifySecret, "admin", "pass", ui)
}

func entryGet(t *testing.T, h http.Handler, path string) (*httptest.ResponseRecorder, connector.ConvView) {
	t.Helper()
	r := httptest.NewRequest("GET", path, nil)
	r.SetBasicAuth("admin", "pass")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d, want 200 (body %s)", path, w.Code, w.Body.String())
	}
	var v connector.ConvView
	if err := json.NewDecoder(w.Body).Decode(&v); err != nil {
		t.Fatalf("GET %s: decode: %v", path, err)
	}
	return w, v
}

func entryAction(t *testing.T, h http.Handler, body map[string]any) (*httptest.ResponseRecorder, p.EnvReverifyResult) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/actions", bytes.NewReader(data))
	r.SetBasicAuth("admin", "pass")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var res p.EnvReverifyResult
	_ = json.NewDecoder(w.Body).Decode(&res)
	return w, res
}

// TestEnvReverifyVerifyPublicEntry runs the whole journey over the wire: a
// supplement that cannot launch shows its bound offer on the discussion
// query, the click through POST /api/actions reopens the proven absence
// (the record state binding is judged in the verify scope, against an
// origin item whose live status is different), an independent Runner
// claims and passes, and the origin query shows no block any more.
func TestEnvReverifyVerifyPublicEntry(t *testing.T) {
	s, _, _, j, binding := verifyFixture(t)
	req, _ := verifyUntestedNoRunner(t, s, j.Claim, binding, "pv-entry")
	h := entryConsole(t, s)

	// The discussion query carries the projected block and its offer.
	_, v := entryGet(t, h, "/api/issues/discussion?project=demo&issue="+binding.Issue)
	if v.Item == nil || v.Item.EnvBlock == nil || v.Item.EnvBlock.Reverify == nil {
		t.Fatalf("discussion must carry the verify block with its offer: %+v", v.Item)
	}
	offer := v.Item.EnvBlock.Reverify
	if offer.Action != p.ActionEnvReverify || offer.VerifyRequestID != req.RequestID ||
		offer.ExpectedStatus != p.PlatformVerifyUntested || offer.ExpectedWaitID == "" {
		t.Fatalf("offer binding: %+v", offer)
	}
	// The generic status gate must not judge this scope: the page's status
	// is the origin item's live status, the offer's is the record state —
	// they differ by design.
	if v.Item.Status == offer.ExpectedStatus {
		t.Fatalf("fixture precondition lost: item status %q equals the record state", v.Item.Status)
	}

	// The click settles through the public action entry.
	w, res := entryAction(t, h, map[string]any{
		"project": "demo", "issue": binding.Issue, "action": p.ActionEnvReverify,
		"expected_status":   offer.ExpectedStatus,
		"expected_wait_id":  offer.ExpectedWaitID,
		"verify_request_id": offer.VerifyRequestID,
		"request_id":        "entry-1",
	})
	if w.Code != http.StatusOK || !res.Accepted || res.State != p.EnvReverifyDispatched {
		t.Fatalf("public entry click: HTTP %d %+v %s", w.Code, res, w.Body.String())
	}

	// While the reopened wait runs, the origin query shows the re-verify in
	// progress and no stale offer.
	_, v = entryGet(t, h, "/api/issues/discussion?project=demo&issue="+binding.Issue)
	if v.Item == nil || v.Item.EnvBlock == nil || v.Item.EnvBlock.Reverify != nil {
		t.Fatalf("in-progress discussion block: %+v", v.Item)
	}

	// An independent Runner claims the reopened wait and passes it through
	// the real exec routes.
	wc, c := verifyClaimPoll(s, "linux", "arm64", "0123456789abcdef")
	if wc.Code != http.StatusOK || c.Lease == "" {
		t.Fatalf("claim poll: %d %+v", wc.Code, c)
	}
	wr, _ := verifyPost(t, s, p.PlatformVerifyReceiptPath,
		verifyReceiptResult(req, c.Attempt, p.PlatformVerifyPassed),
		p.PlatformVerifyLeaseHeader, c.Lease)
	if wr.Code != http.StatusOK {
		t.Fatalf("receipt: %d %s", wr.Code, wr.Body.String())
	}

	// The recovered issue's origin query has no environment block left.
	_, v = entryGet(t, h, "/api/issues/discussion?project=demo&issue="+binding.Issue)
	if v.Item != nil && v.Item.EnvBlock != nil {
		t.Fatalf("block must be gone after the passing receipt: %+v", v.Item.EnvBlock)
	}
}

// TestEnvReverifyStaleTokenNoClearanceReport pins the generic-branch
// binding: a page whose generation token names no live scope any more —
// the note, the wait and the lane are all gone — is refused as a stale
// page even with machines online. It must never read the live availability
// verdict as its own round's clearance.
func TestEnvReverifyStaleTokenNoClearanceReport(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	h := entryConsole(t, s)
	// An issue sitting dispatchable with nothing recorded: any token a
	// previous round's page carried names a scope that no longer exists.
	it, err := s.Items(ctx, pr.Name)
	if err != nil || len(it) != 1 || it[0].Status != "available" {
		t.Fatalf("fixture: %+v %v", it, err)
	}
	w, res := entryAction(t, h, map[string]any{
		"project": pr.Name, "issue": it[0].Issue.ID, "action": p.ActionEnvReverify,
		"expected_status":  "available",
		"expected_wait_id": "dead-token-from-an-older-round",
		"request_id":       "entry-stale",
	})
	if w.Code == http.StatusOK || res.Accepted {
		t.Fatalf("a stale generation must refuse, got HTTP %d %+v", w.Code, res)
	}
	// The same click without the dead token keeps the honest availability
	// verdict: the offline/unclaimed re-verify is a read-only re-check.
	w, res = entryAction(t, h, map[string]any{
		"project": pr.Name, "issue": it[0].Issue.ID, "action": p.ActionEnvReverify,
		"expected_status": "available", "request_id": "entry-fresh",
	})
	if w.Code != http.StatusOK || !res.Accepted {
		t.Fatalf("tokenless availability re-check: HTTP %d %+v %s", w.Code, res, w.Body.String())
	}
}
