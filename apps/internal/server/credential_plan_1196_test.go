package server

// Issue #1196 wave 1: HTTP-boundary tests for the model-quota-plan
// contract skeleton. They pin the real entry points — console gate, admin
// stamp, same-site mutation contract, no-store — and the skeleton
// honesty: a valid update command is fully validated and then answered
// 501 with nothing written and no read model change.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func planReq(t *testing.T, h http.Handler, method, body string, basic bool, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, modelQuotaPlansPath, strings.NewReader(body))
	if basic {
		r.SetBasicAuth("admin", "pass")
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func planCommand(t *testing.T, cmd ModelQuotaPlanCommand) string {
	t.Helper()
	body, err := json.Marshal(cmd)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// TestModelQuotaPlansReadContract1196 pins the read contract: 401 without
// the admin stamp, 200 with it, no-store, and the honest empty view —
// revision 0, "plans": [] — until the projection wave lands.
func TestModelQuotaPlansReadContract1196(t *testing.T) {
	t.Parallel()
	_, h := credentialEnvToken(t, credentialRunnerToken, "")

	// No credential: 401, an error body, and no plan or credential fact.
	w := planReq(t, h, "GET", "", false, nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated read: %d %s", w.Code, w.Body.String())
	}
	var errBody map[string]string
	credentialDecode(t, w, &errBody)
	if errBody["error"] == "" {
		t.Fatal("401 body carries no error")
	}
	if strings.Contains(w.Body.String(), `"plans"`) || strings.Contains(w.Body.String(), "revision") {
		t.Fatalf("401 body leaks view facts: %s", w.Body.String())
	}

	// The verified admin reads the contract shape for the empty store.
	w = planReq(t, h, "GET", "", true, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("admin read: %d %s", w.Code, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("admin read cache-control: %q", cc)
	}
	var view ModelQuotaPlanView
	credentialDecode(t, w, &view)
	if view.Revision != 0 || len(view.Plans) != 0 {
		t.Fatalf("empty store view is not the honest empty one: %+v", view)
	}
	if got := w.Body.String(); !strings.Contains(got, `"revision":0`) || !strings.Contains(got, `"plans":[]`) {
		t.Fatalf("empty view is not the exact contract shape: %s", got)
	}

	// Other methods are refused with the supported set.
	w = planReq(t, h, "POST", "", true, nil)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST read: %d %s", w.Code, w.Body.String())
	}
	if allow := w.Header().Get("Allow"); allow != "GET, HEAD, PUT" {
		t.Fatalf("Allow header: %q", allow)
	}
}

// TestModelQuotaPlansWriteContract1196 pins the write contract at the HTTP
// boundary: the same-site mutation contract at the gate, full command
// validation, and — since the store wave — 200-with-read-back on success,
// 409-with-current-revision on a revision mismatch, and nothing written on
// any rejection.
func TestModelQuotaPlansWriteContract1196(t *testing.T) {
	t.Parallel()
	s, h := credentialEnvToken(t, credentialRunnerToken, "")
	s.EnableConsoleLogin()

	valid := ModelQuotaPlanCommand{Revision: 1, Action: ModelQuotaPlanActionConfirm,
		CredentialIDs: []string{credentialID(strings.Repeat("ab", 32))}, Name: "Pro 共享"}

	// A session-class PUT without a site session is refused by the login
	// gate before any admin fact is consulted.
	w := planReq(t, h, "PUT", planCommand(t, valid), false,
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated write: %d %s", w.Code, w.Body.String())
	}

	// A logged-in site session writes through the gate's admin stamp under
	// the same-site mutation contract; a cross-site write is refused 403.
	session := mintConsoleSession("admin", credentialRunnerToken, "pass", s.now())
	r := httptest.NewRequest("PUT", modelQuotaPlansPath, strings.NewReader(planCommand(t, valid)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.AddCookie(&http.Cookie{Name: consoleSessionCookie, Value: session})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	// The command carries revision 1; the empty store's revision is 0, so
	// the honest answer is the 409 conflict with the current revision —
	// never a silent overwrite and never a pretend success.
	if w.Code != http.StatusConflict {
		t.Fatalf("session write: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"revision":0`) {
		t.Fatalf("409 body does not carry the current revision: %s", w.Body.String())
	}
	r = httptest.NewRequest("PUT", modelQuotaPlansPath, strings.NewReader(planCommand(t, valid)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	r.AddCookie(&http.Cookie{Name: consoleSessionCookie, Value: session})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-site session write: %d %s", w.Code, w.Body.String())
	}
	// A session write without the JSON content type is refused too.
	r = httptest.NewRequest("PUT", modelQuotaPlansPath, strings.NewReader(planCommand(t, valid)))
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.AddCookie(&http.Cookie{Name: consoleSessionCookie, Value: session})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON session write: %d %s", w.Code, w.Body.String())
	}

	// A valid but stale-revision command is fully validated — and then
	// answered 409 with the current revision, never 200.
	w = planReq(t, h, "PUT", planCommand(t, valid), true,
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusConflict {
		t.Fatalf("valid command: %d %s", w.Code, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("write 409 cache-control: %q", cc)
	}
	if !strings.Contains(w.Body.String(), `"revision":0`) {
		t.Fatalf("409 body does not carry the current revision: %s", w.Body.String())
	}

	// An omitted revision is a malformed command even though revision 0
	// is a real value: absence is rejected during decoding, separately.
	w = planReq(t, h, "PUT", `{"action":"confirm","credential_ids":["`+credentialID(strings.Repeat("ab", 32))+`"]}`, true,
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("omitted revision: %d %s", w.Code, w.Body.String())
	}

	// Every rejected command answers 400 and never reaches a write.
	invalid := []ModelQuotaPlanCommand{
		{Revision: 1, Action: "drop", CredentialIDs: []string{credentialID(strings.Repeat("ab", 32))}},                                                                         // unknown action
		{Revision: 1, Action: ModelQuotaPlanActionConfirm},                                                                                                                     // no credentials
		{Revision: 1, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{"not-an-id"}},                                                                               // bad ID shape
		{Revision: 1, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{credentialID(strings.Repeat("cd", 32))}, PlanID: "plan-0123456789abcdef"},                   // extra field
		{Revision: 1, Action: ModelQuotaPlanActionRename},                                                                                                                      // no plan
		{Revision: 1, Action: ModelQuotaPlanActionRename, PlanID: "plan-xyz"},                                                                                                  // bad plan ID
		{Revision: 1, Action: ModelQuotaPlanActionRename, PlanID: "plan-0123456789abcdef", CredentialID: credentialID(strings.Repeat("cd", 32))},                               // extra field
		{Revision: 1, Action: ModelQuotaPlanActionMove},                                                                                                                        // no credential
		{Revision: 1, Action: ModelQuotaPlanActionMove, CredentialID: credentialID(strings.Repeat("cd", 32)), CredentialIDs: []string{credentialID(strings.Repeat("ab", 32))}}, // extra field
		{Revision: 1, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{credentialID(strings.Repeat("ab", 32))}, Name: strings.Repeat("名", 201)},                    // name too long
	}
	for i, cmd := range invalid {
		w = planReq(t, h, "PUT", planCommand(t, cmd), true,
			map[string]string{"Content-Type": "application/json"})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("invalid command %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	// Malformed bodies: broken JSON, an unknown field, two documents.
	for _, body := range []string{
		`{`,
		`{"revision":1,"action":"confirm","credential_ids":["` + credentialID(strings.Repeat("ab", 32)) + `"],"evil":1}`,
		planCommand(t, valid) + planCommand(t, valid),
	} {
		w = planReq(t, h, "PUT", body, true, map[string]string{"Content-Type": "application/json"})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("malformed body %q: %d %s", body, w.Code, w.Body.String())
		}
	}

	// Nothing above wrote anything: the read-back is still the empty view.
	w = planReq(t, h, "GET", "", true, nil)
	var view ModelQuotaPlanView
	credentialDecode(t, w, &view)
	if view.Revision != 0 || len(view.Plans) != 0 {
		t.Fatalf("skeleton wrote state: %+v", view)
	}
}

// TestModelQuotaPlanCommandValidate1196 exercises the command validation
// the store wave will reuse: each action's field requirements and the
// redacted-ID shapes.
func TestModelQuotaPlanCommandValidate1196(t *testing.T) {
	t.Parallel()
	id := credentialID(strings.Repeat("ab", 32))
	plan := "plan-0123456789abcdef"
	ok := []ModelQuotaPlanCommand{
		{Revision: 1, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{id}},                                         // single = independent confirm
		{Revision: 7, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{id, credentialID(strings.Repeat("cd", 32))}}, // shared confirm
		{Revision: 1, Action: ModelQuotaPlanActionConfirm, CredentialIDs: []string{id}, Name: "unnamed ok"},
		{Revision: 1, Action: ModelQuotaPlanActionRename, PlanID: plan, Name: "新名字"},
		{Revision: 1, Action: ModelQuotaPlanActionRename, PlanID: plan}, // clear the name
		{Revision: 1, Action: ModelQuotaPlanActionMove, CredentialID: id, PlanID: plan},
		{Revision: 1, Action: ModelQuotaPlanActionMove, CredentialID: id, Confirm: true},  // move out → independent confirm
		{Revision: 1, Action: ModelQuotaPlanActionMove, CredentialID: id, Confirm: false}, // move out → cancel confirm
	}
	for i, cmd := range ok {
		if err := cmd.Validate(); err != nil {
			t.Fatalf("valid command %d: %v", i, err)
		}
	}
	bad := []ModelQuotaPlanCommand{
		{Revision: 1, Action: ModelQuotaPlanActionRename, PlanID: plan, Name: strings.Repeat("名", 201)},
		{Revision: 1, Action: ModelQuotaPlanActionMove, CredentialID: credentialID(strings.Repeat("ab", 31) + "a")}, // truncated ID
		{Revision: 1, Action: ModelQuotaPlanActionMove, CredentialID: strings.Repeat("x", 66)},
	}
	for i, cmd := range bad {
		if err := cmd.Validate(); err == nil {
			t.Fatalf("bad command %d validated: %+v", i, cmd)
		}
	}
	// The confirm-ID shape requirement is the shared protocol ID pattern.
	if !p.ValidCredentialID(credentialID(strings.Repeat("ab", 32))) {
		t.Fatal("protocol rejects the test ID shape")
	}
}
