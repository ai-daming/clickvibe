package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// consoleGateFixture builds the production console entry (Server gate in
// front of the given desk) with the login switch in the state the test
// needs.
func consoleGateFixture(t *testing.T, login bool, desk http.Handler) (*Server, http.Handler, p.Project) {
	t.Helper()
	s, _, pr, _ := setup(t, false)
	if login {
		s.EnableConsoleLogin()
	}
	if desk == nil {
		ui, err := connector.New(s, connector.Config{DataDir: t.TempDir()})
		if err != nil {
			t.Fatalf("connector: %v", err)
		}
		desk = ui
	}
	return s, s.Handler("exec", "admin", "pw", desk), pr
}

// bodyDecision posts one body-proposal decision through the console the way
// the SPA does: same-origin JSON.
func bodyDecision(h http.Handler, accept bool, project, issue, digest string, setAuth func(*http.Request), cookies ...*http.Cookie) *httptest.ResponseRecorder {
	body := `{"accept":` + map[bool]string{true: "true", false: "false"}[accept] +
		`,"project":"` + project + `","issue":"` + issue + `","digest":"` + digest + `"}`
	req := httptest.NewRequest("POST", "/api/issues/body", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if setAuth != nil {
		setAuth(req)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// Open mode keeps the console open, but the #973 admin authority — the
// cross-issue and cross-channel proposer override — exists only for a
// caller whose credentials the Server actually verified. An ordinary
// visitor without credentials keeps the browser's own identity and the
// existing proposer rules and is refused; the configured Basic operator
// passes and decides through the managed entry.
func TestAppConsoleOpenVisitorKeepsProposerRules(t *testing.T) {
	t.Parallel()
	s, h, pr := consoleGateFixture(t, false, nil)
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	digest := openProposalID(t, s, pr, j.Issue.ID)

	// An ordinary visitor has no proposer conversation for this issue: the
	// managed override must not fire and the refusal keeps its reason.
	w := bodyDecision(h, true, pr.Name, j.Issue.ID, digest, nil)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "仅原提出人") {
		t.Fatalf("open visitor body decision: status %d body %s", w.Code, w.Body.String())
	}
	// Forged Basic credentials are not verified credentials either.
	w = bodyDecision(h, true, pr.Name, j.Issue.ID, digest,
		func(r *http.Request) { r.SetBasicAuth("someone-else", "x") })
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "仅原提出人") {
		t.Fatalf("forged-Basic body decision: status %d body %s", w.Code, w.Body.String())
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop == nil {
		t.Fatal("the refused decisions must leave the proposal open")
	}

	// The verified Basic operator decides through the managed entry.
	w = bodyDecision(h, true, pr.Name, j.Issue.ID, digest,
		func(r *http.Request) { r.SetBasicAuth("admin", "pw") })
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("verified Basic body decision: status %d body %s", w.Code, w.Body.String())
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil {
		t.Fatalf("the managed decision must consume the proposal: %+v", prop)
	}
}

// The tier write is routed directly by the Server, accepts JSON bytes with
// any content type and has no same-site guard of its own. The console entry
// therefore enforces the same same-origin, JSON mutation contract as the
// connector for every caller that is not the verified Basic operator, while
// CLI automation keeps its unrestricted caller.
func TestAppTierWriteContract(t *testing.T) {
	t.Parallel()
	_, h, _ := consoleGateFixture(t, false, http.NotFoundHandler())
	post := func(ct, site, origin string, setAuth func(*http.Request)) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/tier", strings.NewReader(`{"op":"nonsense"}`))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if setAuth != nil {
			setAuth(req)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	basic := func(u, pw string) func(*http.Request) {
		return func(r *http.Request) { r.SetBasicAuth(u, pw) }
	}

	// A cross-site mutation is refused before the tier handler runs.
	if w := post("application/json", "cross-site", "", nil); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site tier write: status %d, want 403", w.Code)
	}
	// A cross-origin header without the Sec-Fetch hint is refused too.
	if w := post("application/json", "", "http://evil.example", nil); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin tier write: status %d, want 403", w.Code)
	}
	// A same-origin non-JSON mutation is refused like every connector write.
	if w := post("text/plain", "same-origin", "", nil); w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON tier write: status %d, want 415", w.Code)
	}
	// A normal same-origin JSON write passes the boundary and reaches the
	// ordinary tier validation (unknown op → its own 400).
	if w := post("application/json", "same-origin", "", nil); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "unknown tier op") {
		t.Fatalf("normal tier write: status %d body %s", w.Code, w.Body.String())
	}
	// The verified Basic operator (CLI automation) keeps writing without the
	// browser contract: any content type, no Origin hint.
	if w := post("text/plain", "", "", basic("admin", "pw")); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "unknown tier op") {
		t.Fatalf("CLI tier write: status %d body %s", w.Code, w.Body.String())
	}
	// Wrong Basic is not the operator: the browser contract applies.
	if w := post("text/plain", "same-origin", "", basic("admin", "wrong")); w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("wrong-Basic tier write: status %d, want 415", w.Code)
	}
}

// The connector honours raw Basic/Bearer headers only because it
// historically received them after the parent's authentication. The
// production console entry is that parent: it forwards an Authorization
// header only when it verified the Basic pair itself, and strips it in both
// modes otherwise — so invalid credentials can never select another user's
// actor at the desk, not even alongside a valid site session.
func TestAppConsoleStripsUnverifiedAuthorization(t *testing.T) {
	t.Parallel()
	var seen *http.Request
	recorder := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Clone(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	check := func(t *testing.T, w *httptest.ResponseRecorder, wantHeader string, wantAdmin bool) {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("desk status %d body %s", w.Code, w.Body.String())
		}
		if seen == nil {
			t.Fatal("the desk never saw the request")
		}
		if got := seen.Header.Get("Authorization"); got != wantHeader {
			t.Fatalf("desk Authorization %q, want %q", got, wantHeader)
		}
		if _, ok := p.AdminUser(seen.Context()); ok != wantAdmin {
			t.Fatalf("desk admin stamp %v, want %v", ok, wantAdmin)
		}
	}
	basic := func(u, pw string) func(*http.Request) {
		return func(r *http.Request) { r.SetBasicAuth(u, pw) }
	}
	bearer := func(tok string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
	}

	// Open mode.
	_, h, _ := consoleGateFixture(t, false, recorder)
	seen = nil
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/items", nil)
	basic("someone-else", "x")(req)
	h.ServeHTTP(w, req)
	check(t, w, "", false)

	seen = nil
	w = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/items", nil)
	bearer("whatever")(req)
	h.ServeHTTP(w, req)
	check(t, w, "", false)

	seen = nil
	w = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/items", nil)
	basic("admin", "pw")(req)
	h.ServeHTTP(w, req)
	check(t, w, "Basic YWRtaW46cHc=", true)

	// Login mode: a valid site session grants the admin stamp, but an
	// unverified header riding the same request never reaches the desk.
	s, h, _ := consoleGateFixture(t, true, recorder)
	session := mintConsoleSession("admin", "exec", "pw", s.now())
	withSession := func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: consoleSessionCookie, Value: session})
	}
	seen = nil
	w = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/items", nil)
	withSession(req)
	basic("someone-else", "x")(req)
	h.ServeHTTP(w, req)
	check(t, w, "", true)

	seen = nil
	w = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/items", nil)
	withSession(req)
	bearer("whatever")(req)
	h.ServeHTTP(w, req)
	check(t, w, "", true)
}

// A session cookie is genuine browser-held authority minted under enabled
// login. When the operator later disables the switch, that still-valid
// cookie must not keep granting managed admin rights in off mode: the same
// config and keys must yield a plain visitor identity without verified
// Basic credentials.
func TestAppConsoleOffModeIgnoresEnabledSession(t *testing.T) {
	t.Parallel()
	enabled, _, _ := consoleGateFixture(t, true, http.NotFoundHandler())
	session := mintConsoleSession("admin", "exec", "pw", enabled.now())
	cookie := &http.Cookie{Name: consoleSessionCookie, Value: session}

	// Same config/keys, login switch off: the genuine cookie must not
	// carry the admin stamp or the Authorization header to the desk.
	var seen *http.Request
	recorder := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Clone(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	_, off, _ := consoleGateFixture(t, false, recorder)
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/items", nil)
	req.AddCookie(cookie)
	off.ServeHTTP(w, req)
	if w.Code != http.StatusOK || seen == nil {
		t.Fatalf("off-mode session request: status %d", w.Code)
	}
	if got := seen.Header.Get("Authorization"); got != "" {
		t.Fatalf("off-mode desk Authorization %q, want empty", got)
	}
	if _, ok := p.AdminUser(seen.Context()); ok {
		t.Fatal("a session minted under enabled login must not grant admin rights in off mode")
	}

	// The behaviour rule, not just the header: the #973 managed proposer
	// override stays closed for the cookie holder in off mode.
	s, h, pr := consoleGateFixture(t, false, nil)
	j, _ := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "new body")
	digest := openProposalID(t, s, pr, j.Issue.ID)
	w = bodyDecision(h, true, pr.Name, j.Issue.ID, digest, nil, cookie)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "仅原提出人") {
		t.Fatalf("off-mode session body decision: status %d body %s", w.Code, w.Body.String())
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop == nil {
		t.Fatal("the refused cookie-holder decision must leave the proposal open")
	}
}

// A configured admin username that the login form successfully
// authenticates must keep working on every subsequent request: the session
// token carries the username unambiguously, including one that contains the
// payload's own separator.
func TestAppConsoleSessionUsernameWithSeparator(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	s.EnableConsoleLogin()
	var seen bool
	desk := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = true
		w.WriteHeader(http.StatusOK)
	})
	h := s.Handler("exec", "ops|1", "pw", desk)

	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/console/login", strings.NewReader("username=ops%7C1&password=pw"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Accept", "text/html")
	h.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("login as ops|1: status %d body %s", w.Code, w.Body.String())
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login as ops|1 cookies: %v", cookies)
	}

	seen = false
	w = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/", nil)
	req.AddCookie(cookies[0])
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !seen || strings.Contains(w.Body.String(), "console/login") {
		t.Fatalf("session after ops|1 login: status %d desk=%v body=%s", w.Code, seen, w.Body.String())
	}

	// The explicit Basic pair keeps working for the same name.
	seen = false
	w = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/", nil)
	req.SetBasicAuth("ops|1", "pw")
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !seen {
		t.Fatalf("Basic ops|1: status %d desk=%v", w.Code, seen)
	}
}
