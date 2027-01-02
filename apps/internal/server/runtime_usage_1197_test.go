package server

// Issue #1197 wave 1: HTTP-boundary tests for the runtime projection
// contract skeleton. They pin the real entry points — console gate, admin
// stamp, no-store, method set — and the skeleton honesty: every source
// named and unprojected, every slice present and empty, and no
// credential-shaped fact anywhere in the response body.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func runtimeReq(t *testing.T, h http.Handler, method string, basic bool) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, p.UsageRuntimePath, nil)
	if basic {
		r.SetBasicAuth("admin", "pass")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestUsageRuntimeContract1197(t *testing.T) {
	t.Parallel()
	_, h := credentialEnvToken(t, credentialRunnerToken, "")

	// No verified credentials: 401 with an error body, and no report
	// fact — the mere existence of the projection stays undisclosed.
	w := runtimeReq(t, h, http.MethodGet, false)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated read: %d %s", w.Code, w.Body.String())
	}
	var errBody map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &errBody); err != nil || errBody["error"] == "" {
		t.Fatalf("401 body carries no error: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"sources"`) || strings.Contains(w.Body.String(), "generated") {
		t.Fatalf("401 body leaks view facts: %s", w.Body.String())
	}

	// Verified admin Basic: 200, no-store, and the honest skeleton.
	w = runtimeReq(t, h, http.MethodGet, true)
	if w.Code != http.StatusOK {
		t.Fatalf("admin read: %d %s", w.Code, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("cache control: %q", cc)
	}
	var report p.UsageRuntimeReport
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode: %v body %s", err, w.Body.String())
	}
	if report.Generated == "" {
		t.Fatal("generated is empty")
	}
	if len(report.Sources) != 4 {
		t.Fatalf("sources: %v", report.Sources)
	}
	seen := map[string]bool{}
	for _, src := range report.Sources {
		seen[src.Name] = true
		if !p.ValidUsageRuntimeSourceState(src.State) {
			t.Fatalf("source %s state not wire-valid", src.Name)
		}
	}
	for _, name := range []string{p.UsageRuntimeSourceNameRunners, p.UsageRuntimeSourceNameTeams,
		p.UsageRuntimeSourceNameDefaults, p.UsageRuntimeSourceNameExecutions} {
		if !seen[name] {
			t.Fatalf("source %s missing", name)
		}
	}
	// The empty environment's honest live state: the live/default sources
	// read ok (nothing configured), the executions source states stale —
	// its evidence exists behind history=1 and is not refreshed here.
	for _, src := range report.Sources {
		want := p.UsageRuntimeSourceOK
		if src.Name == p.UsageRuntimeSourceNameExecutions {
			want = p.UsageRuntimeSourceStale
		}
		if src.State != want {
			t.Fatalf("source %s state %q, want %q", src.Name, src.State, want)
		}
	}
	// Slices are present and empty — "no facts yet", never a missing field.
	if report.Runners == nil || len(report.Runners) != 0 {
		t.Fatalf("runners: %v", report.Runners)
	}
	if report.Teams == nil || len(report.Teams) != 0 {
		t.Fatalf("teams: %v", report.Teams)
	}
	if report.Executions == nil || len(report.Executions) != 0 {
		t.Fatalf("executions: %v", report.Executions)
	}
	// No credential-shaped fact anywhere in the skeleton response.
	if strings.Contains(strings.ToLower(w.Body.String()), "credential") {
		t.Fatalf("skeleton carries credential facts: %s", w.Body.String())
	}

	// HEAD answers like GET; other methods are refused.
	w = runtimeReq(t, h, http.MethodHead, true)
	if w.Code != http.StatusOK {
		t.Fatalf("head: %d", w.Code)
	}
	w = runtimeReq(t, h, http.MethodPost, true)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("post: %d %s", w.Code, w.Body.String())
	}
	if allow := w.Header().Get("Allow"); allow != "GET, HEAD" {
		t.Fatalf("allow: %q", allow)
	}
}

func TestUsageRuntimeWireShape1197(t *testing.T) {
	t.Parallel()
	// The embedded MemberSnapshot flattens into the member object, and a
	// full report marshals with every slice present.
	body, err := json.Marshal(p.UsageRuntimeReport{
		Generated: "2026-01-01T00:00:00Z",
		Sources:   []p.UsageRuntimeSource{{Name: p.UsageRuntimeSourceNameRunners, State: p.UsageRuntimeSourceOK}},
		Runners:   []p.UsageRuntimeRunner{{ID: "0123456789abcdef", Online: true}},
		Teams: []p.UsageRuntimeTeam{{
			Project: "demo", Issue: "1",
			Members: []p.UsageRuntimeMember{{
				MemberSnapshot:  p.MemberSnapshot{ID: "worker", Role: "worker", State: "running"},
				Default:         "claude-sonnet-4-5",
				DefaultTier:     p.UsageRuntimeTierProject,
				CredentialState: p.CredentialAttributionKnown,
			}},
		}},
		Executions: []p.UsageRuntimeExecution{{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var flat map[string]any
	if err := json.Unmarshal(body, &flat); err != nil {
		t.Fatal(err)
	}
	teams, _ := flat["teams"].([]any)
	team, _ := teams[0].(map[string]any)
	members, _ := team["members"].([]any)
	member, _ := members[0].(map[string]any)
	// Embedded live fact + joined admin fields live side by side.
	for _, key := range []string{"id", "role", "state", "default", "default_tier", "credential_state"} {
		if _, ok := member[key]; !ok {
			t.Fatalf("member json missing %q: %s", key, member)
		}
	}
	if _, ok := member["credential"]; ok {
		t.Fatal("member carries a credential object field")
	}
	if !p.ValidUsageRuntimeTier(p.UsageRuntimeTierProject) {
		t.Fatal("tier constant not wire-valid")
	}
	if !p.ValidUsageRuntimeFailureClass(p.UsageRuntimeFailureRateLimited) ||
		p.ValidUsageRuntimeFailureClass("") {
		t.Fatal("failure class validation wrong")
	}
}
