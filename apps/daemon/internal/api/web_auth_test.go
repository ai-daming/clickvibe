package api

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webauth"
)

const (
	authPrefix       = "/api/v1/auth/"
	authLoginBody    = `{"username":" Admin ","password":"fixture password 123"}`
	authWrongBody    = `{"username":"admin","password":"wrong fixture password"}`
	authUnknownBody  = `{"username":"unknown-fixture","password":"wrong fixture password"}`
	authNextPassword = "replacement password 123"
	authPublicUser   = `{"id":1,"username":"admin","role":"admin"}`
)

func authHTTP(h http.Handler, method, path, body string, cookie *http.Cookie, headers ...string) *httptest.ResponseRecorder {
	if !strings.HasPrefix(path, "/") && !strings.Contains(path, "://") {
		path = authPrefix + path
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	for i := 0; i < len(headers); i += 2 {
		switch headers[i] {
		case "RemoteAddr":
			r.RemoteAddr = headers[i+1]
		default:
			r.Header.Set(headers[i], headers[i+1])
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func checkAuthBody(t *testing.T, rec *httptest.ResponseRecorder, status int, want string) {
	t.Helper()
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != want {
		t.Fatalf("response did not match expected status/body (status %d, expected %d)", rec.Code, status)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("auth response missing no-store")
	}
	if want != "" && rec.Header().Get("Content-Type") != "application/json" {
		t.Fatal("auth response is not JSON")
	}
}

func checkAuthError(t *testing.T, rec *httptest.ResponseRecorder, status int, code, msg string) {
	t.Helper()
	checkAuthBody(t, rec, status, `{"error":{"code":`+strconv.Quote(code)+`,"message":`+strconv.Quote(msg)+`}}`)
	if len(rec.Header().Values("Set-Cookie")) != 0 {
		t.Fatal("error response set a session cookie")
	}
}

func authSessionCookie(t *testing.T, rec *httptest.ResponseRecorder, secure bool, expires time.Time) *http.Cookie {
	t.Helper()
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || len(rec.Header().Values("Set-Cookie")) != 1 {
		t.Fatal("expected one session cookie")
	}
	c := cookies[0]
	if c.Name != "clickvibe_session" || c.Path != "/" || c.Domain != "" || !c.HttpOnly ||
		c.SameSite != http.SameSiteLaxMode || c.Secure != secure || !c.Expires.Equal(expires) ||
		c.MaxAge != int(store.WebSessionTTL/time.Second) {
		t.Fatal("session cookie attributes mismatch")
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(c.Value)
	if err != nil || len(raw) != 32 {
		t.Fatal("session cookie does not encode 32 bytes")
	}
	return c
}

func checkStatus(t *testing.T, h http.Handler, c *http.Cookie, initialized, authenticated bool) {
	t.Helper()
	want := `{"initialized":` + strconv.FormatBool(initialized) + `,"authenticated":` + strconv.FormatBool(authenticated)
	if authenticated {
		want += `,"user":` + authPublicUser
	}
	checkAuthBody(t, authHTTP(h, "GET", "status", "", c, "Authorization", authHeader), 200, want+`}`)
}

func TestWebAuthSetupLoginAndStatus(t *testing.T) {
	db := openStore(t, 100)
	now := time.Unix(1700000000, 0)
	opts := Options{Store: db, Token: "test-token", Now: func() time.Time { return now }}
	h := New(opts)
	checkStatus(t, h, nil, false, false)
	res := authHTTP(h, "POST", "setup", authLoginBody, nil)
	checkAuthBody(t, res, 201, authPublicUser)
	c := authSessionCookie(t, res, false, now.Add(store.WebSessionTTL))
	raw, _ := base64.RawURLEncoding.DecodeString(c.Value)
	stored, err := db.LookupWebSession(t.Context(), sha256.Sum256(raw), now)
	if err != nil || stored.User.Username != "admin" {
		t.Fatal("session is not persisted under the digest of the decoded token")
	}
	checkStatus(t, New(opts), c, true, true)
	checkStatus(t, h, nil, true, false)
	checkAuthError(t, authHTTP(h, "POST", "setup", `{"username":"a","password":"short"}`, nil),
		409, "already_initialized", "web auth is already initialized")

	for _, subtest := range []struct {
		name, endpoint string
		headers        []string
	}{
		{"forwarded TLS", "login", []string{"X-Forwarded-Proto", "hTTpS"}},
		{"TLS", "https://example.com" + authPrefix + "login", nil},
	} {
		t.Run(subtest.name, func(t *testing.T) {
			res := authHTTP(h, "POST", subtest.endpoint, authLoginBody, nil, subtest.headers...)
			checkAuthBody(t, res, 200, authPublicUser)
			login := authSessionCookie(t, res, true, now.Add(store.WebSessionTTL))
			if login.Value == c.Value {
				t.Fatal("login reused a setup credential")
			}
		})
	}

	rec := authHTTP(h, "GET", "logout", "", nil)
	if rec.Code != 405 || rec.Header().Get("Allow") != "POST" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("auth path method dispatch changed")
	}
	rec = authHTTP(h, "POST", "status", "", nil)
	if rec.Code != 405 || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatal("status Allow does not include GET, HEAD")
	}
	if rec := authHTTP(h, "HEAD", "status", "", nil); rec.Code != 200 {
		t.Fatal("HEAD did not dispatch to status")
	}
	requireAPIError(t, authHTTP(h, "GET", "absent", "", nil), 404, "not_found", "resource not found")
}

func TestWebAuthSetupRace(t *testing.T) {
	db := openStore(t, 100)
	h := New(Options{Store: db})
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 4)
	for range cap(results) {
		wg.Go(func() {
			<-start
			results <- authHTTP(h, "POST", "setup", authLoginBody, nil)
		})
	}
	close(start)
	wg.Wait()
	close(results)
	created, conflicted := 0, 0
	for rec := range results {
		if rec.Code == 201 {
			checkAuthBody(t, rec, 201, authPublicUser)
			created++
		} else {
			checkAuthError(t, rec, 409, "already_initialized", "web auth is already initialized")
			conflicted++
		}
	}
	if created != 1 || conflicted != 3 {
		t.Fatalf("setup results: %d created, %d conflicted", created, conflicted)
	}
}

func TestWebAuthJSONAndPublicCSRF(t *testing.T) {
	db := openStore(t, 100)
	h := New(Options{Store: db})
	for _, endpoint := range []string{"setup", "login"} {
		for _, tt := range []struct{ name, body, contentType string }{
			{"missing field", `{"username":"admin"}`, "application/json"},
			{"null field", `{"username":"admin","password":null}`, "application/json"},
			{"not an object", `[null]`, "application/json"},
			{"wrong field type", `{"username":"admin","password":2}`, "application/json"},
			{"unknown field", `{"username":"admin","password":"example-password","private-extra":"redaction-fixture"}`, "application/json"},
			{"duplicate field", `{"username":"admin","password":"example-password","password":"redaction-fixture"}`, "application/json"},
			{"trailing JSON", authLoginBody + `{}`, "application/json"},
			{"oversize", strings.Repeat(" ", 4096) + authLoginBody, "application/json"},
			{"form", authLoginBody, "application/x-www-form-urlencoded"},
			{"text", authLoginBody, "text/plain"},
		} {
			t.Run(endpoint+"/"+tt.name, func(t *testing.T) {
				checkAuthError(t, authHTTP(h, "POST", endpoint, tt.body, nil, "Content-Type", tt.contentType),
					400, "invalid_request", "invalid request")
			})
		}
		for _, tt := range [][]string{
			{"Sec-Fetch-Site", "cross-site"},
			{"Sec-Fetch-Site", "same-site", "Origin", "http://example.com"},
			{"Sec-Fetch-Site", "same-origin", "Origin", "https://example.com"},
			{"Sec-Fetch-Site", "same-origin", "Origin", "null"},
		} {
			checkAuthError(t, authHTTP(h, "POST", endpoint, authLoginBody, nil, tt...),
				403, "csrf_rejected", "same-origin request required")
		}
	}
	checkStatus(t, h, nil, false, false)
}

func TestWebAuthLoginFailuresAndRateLimit(t *testing.T) {
	db := openStore(t, 100)
	now := time.Unix(1700000000, 0)
	h := New(Options{Store: db, Now: func() time.Time { return now }})
	checkAuthBody(t, authHTTP(h, "POST", "setup", authLoginBody, nil), 201, authPublicUser)
	const ip = "192.0.2.1:1001"
	const mappedIP = "[::ffff:192.0.2.1]:1002"
	for _, body := range []string{authWrongBody, authUnknownBody} {
		checkAuthError(t, authHTTP(h, "POST", "login", body, nil, "RemoteAddr", ip), 401, "invalid_credentials", "invalid credentials")
	}
	setDisabled := func(disabled bool) {
		t.Helper()
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			_, err := tx.Exec("UPDATE web_users SET disabled=?", disabled)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	setDisabled(true)
	checkAuthError(t, authHTTP(h, "POST", "login", authLoginBody, nil, "RemoteAddr", ip), 401, "invalid_credentials", "invalid credentials")
	setDisabled(false)
	checkAuthBody(t, authHTTP(h, "POST", "login", authLoginBody, nil, "RemoteAddr", mappedIP), 200, authPublicUser)
	for range 10 {
		checkAuthError(t, authHTTP(h, "POST", "login", `{"username":"admin","password":"short"}`, nil, "RemoteAddr", ip),
			401, "invalid_credentials", "invalid credentials")
	}
	blocked := authHTTP(h, "POST", "login", authLoginBody, nil,
		"RemoteAddr", mappedIP, "X-Forwarded-For", "198.51.100.2", "X-Real-IP", "198.51.100.3")
	checkAuthError(t, blocked, 429, "rate_limited", "Too many login attempts. Try again after the Retry-After delay.")
	if blocked.Header().Get("Retry-After") != "60" {
		t.Fatal("missing full cooldown duration")
	}
	checkAuthBody(t, authHTTP(h, "POST", "login", authLoginBody, nil, "RemoteAddr", "192.0.2.2:1002"), 200, authPublicUser)
	now = now.Add(time.Minute)
	checkAuthBody(t, authHTTP(h, "POST", "login", authLoginBody, nil, "RemoteAddr", ip), 200, authPublicUser)
}

func TestWebAuthCookieControlPrecedenceCSRFAndRenewal(t *testing.T) {
	db := openStore(t, 1)
	now := time.Unix(1700000000, 0)
	h := New(Options{Store: db, Token: "test-token", Now: func() time.Time { return now }})
	started := now
	c := authSessionCookie(t, authHTTP(h, "POST", "setup", authLoginBody, nil), false, now.Add(store.WebSessionTTL))
	raw, _ := base64.RawURLEncoding.DecodeString(c.Value)
	digest := sha256.Sum256(raw)
	now = now.Add(25 * time.Hour)
	writePath := "/api/v1/node/drain"
	for _, headers := range [][]string{
		nil,
		{"Sec-Fetch-Site", "cross-site", "Origin", "http://example.com"},
		{"Sec-Fetch-Site", "same-site", "Origin", "http://example.com"},
		{"Sec-Fetch-Site", "same-origin", "Origin", "http://foreign.invalid"},
		{"Sec-Fetch-Site", "same-origin", "Origin", "http://example.com/path"},
		{"Sec-Fetch-Site", "same-origin", "Origin", "http://example.com#"},
		{"Sec-Fetch-Site", "same-origin", "Origin", "http://example.com:"},
		{"Origin", "http://example.com,http://example.com"},
	} {
		rec := authHTTP(h, "POST", writePath, "", c, headers...)
		requireAPIError(t, rec, 403, "csrf_rejected", "same-origin request required")
		if len(rec.Header().Values("Set-Cookie")) != 0 {
			t.Fatal("rejected write sent renewal cookie")
		}
	}
	for _, authorization := range []string{"Bearer wrong", "bEaReR", "Bearer "} {
		rec := authHTTP(h, "POST", writePath, "", c, "Authorization", authorization, "Origin", "http://example.com")
		requireAPIError(t, rec, 401, "unauthorized", "missing or invalid bearer token")
		if rec.Header().Get("WWW-Authenticate") != "Bearer" || rec.Header().Get("Set-Cookie") != "" {
			t.Fatal("invalid bearer did not stay authoritative")
		}
	}
	bearer := authHTTP(h, "POST", writePath, "", c, "Authorization", authHeader, "Origin", "http://foreign.invalid")
	requireCode(t, bearer, 200)
	if bearer.Header().Get("Set-Cookie") != "" {
		t.Fatal("machine credential renewed cookie")
	}
	before, err := db.LookupWebSession(t.Context(), digest, now)
	if err != nil || !before.LastSeenAt.Equal(started) || !before.ExpiresAt.Equal(started.Add(store.WebSessionTTL)) {
		t.Fatal("rejected request or machine request extended session")
	}

	allowed := authHTTP(h, "POST", writePath, "", c, "Origin", "HTTP://EXAMPLE.COM:80")
	requireCode(t, allowed, 200)
	renewed := authSessionCookie(t, allowed, false, now.Add(store.WebSessionTTL))
	if renewed.Value != c.Value {
		t.Fatal("sliding renewal changed cookie token")
	}
	allowed = authHTTP(h, "POST", "http://Example.com:443"+writePath, "", c, "Origin", "https://example.com", "X-Forwarded-Proto", "HTTPS")
	requireCode(t, allowed, 200)
	if allowed.Header().Get("Set-Cookie") != "" {
		t.Fatal("session slid again inside refresh interval")
	}
	requireCode(t, authHTTP(h, "PUT", "/api/v1/node/config", `{"max_concurrent_tasks":2}`, c, "Sec-Fetch-Site", "same-origin"), 200)

	for range 3 {
		if err := db.AppendEvent(t.Context(), "wave.progress", "", nil); err != nil {
			t.Fatal(err)
		}
	}
	rec := authHTTP(h, "GET", "/api/v1/events/stream?after=1", "", c)
	requireCode(t, rec, 200)
	if !rec.Flushed || rec.Header().Get("Content-Type") != "text/event-stream" || !strings.Contains(rec.Body.String(), "event: resync") {
		t.Fatal("cookie auth broke SSE streaming")
	}
}

func TestWebAuthPasswordLogoutAndInvalidSessions(t *testing.T) {
	db := openStore(t, 100)
	now := time.Unix(1700000000, 0)
	h := New(Options{Store: db, Token: "test-token", Now: func() time.Time { return now }})
	current := authSessionCookie(t, authHTTP(h, "POST", "setup", authLoginBody, nil), false, now.Add(store.WebSessionTTL))
	other := authSessionCookie(t, authHTTP(h, "POST", "login", authLoginBody, nil), false, now.Add(store.WebSessionTTL))
	change := `{"current_password":"fixture password 123","new_password":"` + authNextPassword + `"}`
	for _, entry := range []struct{ path, body string }{{"password", change}, {"logout", ""}} {
		checkAuthError(t, authHTTP(h, "POST", entry.path, entry.body, nil, "Authorization", authHeader, "Sec-Fetch-Site", "same-origin"),
			401, "unauthorized", "missing or invalid web session")
		checkAuthError(t, authHTTP(h, "POST", entry.path, entry.body, current),
			403, "csrf_rejected", "same-origin request required")
	}
	checkAuthError(t, authHTTP(h, "POST", "password", `{"current_password":"wrong fixture password","new_password":"replacement password 123"}`,
		current, "Sec-Fetch-Site", "same-origin"), 401, "invalid_credentials", "invalid credentials")
	now = now.Add(25 * time.Hour)
	changed := authHTTP(h, "POST", "password", change, current, "Sec-Fetch-Site", "same-origin")
	checkAuthBody(t, changed, 204, "")
	if len(changed.Result().Cookies()) != 0 {
		t.Fatal("password change unexpectedly renewed the cookie")
	}
	checkStatus(t, h, current, true, true)
	checkStatus(t, h, other, true, false)
	checkAuthError(t, authHTTP(h, "POST", "password", change, other, "Sec-Fetch-Site", "same-origin"), 401, "unauthorized", "missing or invalid web session")
	checkAuthError(t, authHTTP(h, "POST", "login", authLoginBody, nil), 401, "invalid_credentials", "invalid credentials")
	replacement := authHTTP(h, "POST", "login", `{"username":"admin","password":"`+authNextPassword+`"}`, nil)
	checkAuthBody(t, replacement, 200, authPublicUser)
	active := authSessionCookie(t, replacement, false, now.Add(store.WebSessionTTL))
	now = now.Add(25 * time.Hour)
	logout := authHTTP(h, "POST", "logout", "", current, "Sec-Fetch-Site", "same-origin", "X-Forwarded-Proto", "HTTPS")
	checkAuthBody(t, logout, 204, "")
	cookies := logout.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "clickvibe_session" || cookies[0].MaxAge != -1 ||
		!cookies[0].Expires.Before(now) || cookies[0].Value != "" || cookies[0].Path != "/" ||
		!cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatal("logout did not issue a single correctly expired cookie")
	}
	checkStatus(t, h, current, true, false)
	checkAuthError(t, authHTTP(h, "POST", "logout", "", current, "Sec-Fetch-Site", "same-origin"), 401, "unauthorized", "missing or invalid web session")

	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE web_users SET disabled=1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	checkAuthError(t, authHTTP(h, "POST", "logout", "", active, "Sec-Fetch-Site", "same-origin"), 401, "unauthorized", "missing or invalid web session")
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE web_users SET disabled=0")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(store.WebSessionTTL)
	checkAuthError(t, authHTTP(h, "POST", "logout", "", active, "Sec-Fetch-Site", "same-origin"), 401, "unauthorized", "missing or invalid web session")
	checkStatus(t, h, &http.Cookie{Name: "clickvibe_session", Value: "bogus-private-fixture"}, true, false)
}

func TestWebAuthDuplicateHeaderLinesAndCookieChannel(t *testing.T) {
	db := openStore(t, 100)
	now := time.Unix(1700000000, 0)
	h := New(Options{Store: db, Token: "test-token", Now: func() time.Time { return now }})
	c := authSessionCookie(t, authHTTP(h, "POST", "setup", authLoginBody, nil), false, now.Add(store.WebSessionTTL))

	send := func(method, path string, headers map[string][]string, withCookie bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		for name, values := range headers {
			r.Header[name] = append([]string(nil), values...)
		}
		if withCookie {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	for _, tt := range []struct {
		name          string
		method, path  string
		headers       map[string][]string
		withCookie    bool
		status        int
		code, message string
		challenge     bool
	}{
		{"duplicate Origin lines on a cookie write", "POST", "/api/v1/node/drain",
			map[string][]string{"Origin": {"http://example.com", "http://example.com:80"}}, true,
			403, "csrf_rejected", "same-origin request required", false},
		{"duplicate Origin lines on public setup", "POST", "/api/v1/auth/setup",
			map[string][]string{"Origin": {"http://example.com", "http://example.com:80"}}, false,
			403, "csrf_rejected", "same-origin request required", false},
		{"duplicate Authorization lines without a cookie", "GET", "/api/v1/node/info",
			map[string][]string{"Authorization": {authHeader, authHeader}}, false,
			401, "unauthorized", "missing or invalid bearer token", true},
		{"duplicate Authorization lines beat a valid cookie", "GET", "/api/v1/node/info",
			map[string][]string{"Authorization": {authHeader, authHeader}}, true,
			401, "unauthorized", "missing or invalid bearer token", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := send(tt.method, tt.path, tt.headers, tt.withCookie)
			requireAPIError(t, rec, tt.status, tt.code, tt.message)
			if tt.challenge && rec.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatal("missing bearer challenge")
			}
		})
	}
	if rec := send("GET", "/api/v1/node/info", nil, true); rec.Code != 200 {
		t.Fatalf("valid cookie without any Authorization header failed web auth: status %d", rec.Code)
	}
}

func TestWebAuthStaleLoginVerifierAndDatabaseFailure(t *testing.T) {
	db := openStore(t, 100)
	now := time.Unix(1700000000, 0)
	var resetErr error
	calls := 0
	ready := false
	nextHash, err := webauth.HashPassword(authNextPassword)
	if err != nil {
		t.Fatal(err)
	}
	h := New(Options{Store: db, Now: func() time.Time {
		if ready {
			calls++
			if calls == 2 {
				resetErr = db.ResetWebPassword(t.Context(), "admin", nextHash, now)
			}
		}
		return now
	}})
	setup := authHTTP(h, "POST", "setup", authLoginBody, nil)
	c := authSessionCookie(t, setup, false, now.Add(store.WebSessionTTL))
	ready = true
	checkAuthError(t, authHTTP(h, "POST", "login", authLoginBody, nil), 401, "invalid_credentials", "invalid credentials")
	if resetErr != nil || calls < 2 {
		t.Fatal("failed to replace the verifier during login")
	}
	ready = false
	checkStatus(t, h, c, true, false)

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"status", "login", "setup", "logout", "password"} {
		method, body := "POST", authLoginBody
		if path == "status" {
			method, body = "GET", ""
		}
		checkAuthError(t, authHTTP(h, method, path, body, c, "Sec-Fetch-Site", "same-origin"), 500, "internal_error", "internal error")
	}
}

func TestWebAuthSessionRefHeader(t *testing.T) {
	db := openStore(t, 100)
	now := time.Unix(1700000000, 0)
	h := New(Options{Store: db, Now: func() time.Time { return now }})
	var setupRef string
	var setupCookie *http.Cookie
	issued := make(map[string]bool)
	for _, issue := range []struct {
		endpoint string
		status   int
	}{
		{"setup", 201}, {"login", 200}, {"login", 200},
	} {
		rec := authHTTP(h, "POST", issue.endpoint, authLoginBody, nil)
		checkAuthBody(t, rec, issue.status, authPublicUser)
		cookie := authSessionCookie(t, rec, false, now.Add(store.WebSessionTTL))
		ref := rec.Header().Get("ClickVibe-Session-Ref")
		raw, _ := base64.RawURLEncoding.DecodeString(cookie.Value)
		digest := sha256.Sum256(raw)
		projected := sha256.Sum256(append([]byte("clickvibe/daemon/web-session-ref/v1"), digest[:]...))
		want := base64.RawURLEncoding.EncodeToString(projected[:16])
		if ref != want || ref == cookie.Value || ref == base64.RawURLEncoding.EncodeToString(digest[:]) ||
			ref == base64.RawURLEncoding.EncodeToString(digest[:16]) {
			t.Fatalf("%s response did not return a distinct 128-bit session reference", issue.endpoint)
		}

		statusRec := authHTTP(h, "GET", "status", "", cookie)
		if statusRec.Code != 200 || statusRec.Header().Get("ClickVibe-Session-Ref") != ref {
			t.Fatalf("%s reference did not match authenticated status", issue.endpoint)
		}
		if issued[ref] {
			t.Fatal("independent sign-ins share a session reference")
		}
		issued[ref] = true
		if issue.endpoint == "setup" {
			setupRef, setupCookie = ref, cookie
		}
	}

	now = now.Add(25 * time.Hour)
	renewal := authHTTP(h, "GET", "status", "", setupCookie)
	renewed := authSessionCookie(t, renewal, false, now.Add(store.WebSessionTTL))
	if renewal.Code != 200 || renewed.Value != setupCookie.Value || renewal.Header().Get("ClickVibe-Session-Ref") != setupRef {
		t.Fatal("sliding renewal changed the session reference or cookie")
	}

	anonymous := authHTTP(h, "GET", "status", "", nil, "ClickVibe-Session-Ref", setupRef)
	checkAuthBody(t, anonymous, 200, `{"initialized":true,"authenticated":false}`)
	if anonymous.Header().Get("ClickVibe-Session-Ref") != "" {
		t.Fatal("unauthenticated status emitted a session reference")
	}
	badLogin := authHTTP(h, "POST", "login", authWrongBody, nil)
	checkAuthError(t, badLogin, 401, "invalid_credentials", "invalid credentials")
	if badLogin.Header().Get("ClickVibe-Session-Ref") != "" {
		t.Fatal("rejected login emitted a session reference")
	}
}
