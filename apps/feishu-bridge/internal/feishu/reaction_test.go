package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Dynamic reaction endpoints under test (offline mock server):
//   create: POST   /open-apis/im/v1/messages/:message_id/reactions
//   delete: DELETE /open-apis/im/v1/messages/:message_id/reactions/:reaction_id
// Dynamic writes bypass the SDK: exactly one HTTP request, redirects
// disabled, no retry — enforced by the single-attempt tests below.

// docStyleReactionID mirrors the reaction_id shape documented by the im/v1
// SDK (base64url alphabet, ~64 chars).
const docStyleReactionID = "ZCaCIjUBVVWSrm5L-3ZTwABcdefghsNa8dHVplEzzSfJVUVLMLcS_"

// okCreateBody / okDeleteBody are server success envelopes.
const okCreateBody = `{"code":0,"msg":"success","data":{"reaction_id":"` + docStyleReactionID + `"}}`
const okDeleteBody = `{"code":0,"msg":"success"}`

// reactionHits records reaction requests seen by the mock. Handlers run on
// server goroutines, so access is mutex-guarded.
type reactionHits struct {
	mu      sync.Mutex
	method  []string
	path    []string
	auth    []string
	body    []string
	headers []http.Header
}

func (h *reactionHits) add(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.method = append(h.method, r.Method)
	h.path = append(h.path, r.URL.EscapedPath())
	h.auth = append(h.auth, r.Header.Get("Authorization"))
	h.body = append(h.body, string(body))
	h.headers = append(h.headers, r.Header.Clone())
}

func (h *reactionHits) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.method)
}

func (h *reactionHits) last() (method, path, auth, body string, hdr http.Header) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.method) == 0 {
		return "", "", "", "", nil
	}
	i := len(h.method) - 1
	return h.method[i], h.path[i], h.auth[i], h.body[i], h.headers[i]
}

// respondJSON writes a Feishu-style JSON envelope.
func respondJSON(w http.ResponseWriter, status int, payload string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, payload)
}

// respondRedirect answers with a raw 3xx redirect (no body).
func respondRedirect(w http.ResponseWriter, code int, location string) {
	w.Header().Set("Location", location)
	w.WriteHeader(code)
}

// newReactionRoutes extends the shared text-send mock with reaction routes.
// Pass nil handlers to get default success envelopes.
func newReactionRoutes(t *testing.T, post, del func(w http.ResponseWriter, r *http.Request)) (*mockFeishu, *reactionHits) {
	t.Helper()
	m := newMockFeishu(t)
	hits := &reactionHits{}
	if post == nil {
		post = func(w http.ResponseWriter, r *http.Request) { respondJSON(w, http.StatusOK, okCreateBody) }
	}
	if del == nil {
		del = func(w http.ResponseWriter, r *http.Request) { respondJSON(w, http.StatusOK, okDeleteBody) }
	}
	wrap := func(f func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			hits.add(r)
			f(w, r)
		}
	}
	mux := m.srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", wrap(post))
	mux.HandleFunc("DELETE /open-apis/im/v1/messages/om_1/reactions/{reaction_id}", wrap(del))
	return m, hits
}

// assertSafeFailure asserts failure-path UX invariants: the error exists, is
// single-line, bounded, and carries no URL/host/path/token/emoji/body
// fragments from the mock exchange.
func assertSafeFailure(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if strings.ContainsAny(msg, "\n\r") {
		t.Fatalf("error must be single-line: %q", msg)
	}
	if len(msg) > 200 {
		t.Fatalf("error must stay bounded, got %d chars: %q", len(msg), msg)
	}
	for _, leak := range []string{"127.0.0.1", "http", "om_1", "reactions", "t-mock-token", "cli_x", "THUMBSUP", "secret"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("error leaks %q: %q", leak, msg)
		}
	}
}

// dynamicReaction calls the create or delete dynamic API by method name
// ("create"/"delete"); it returns (create id, create err, delete err) with
// exactly one of the two errors populated.
func dynamicReaction(method string, c *Client) (string, error, error) {
	ctx := context.Background()
	if method == "create" {
		id, err := c.CreateReaction(ctx, "om_1", "THUMBSUP")
		return id, err, nil
	}
	return "", nil, c.DeleteReaction(ctx, "om_1", docStyleReactionID)
}

func TestReactionWireContract(t *testing.T) {
	m, hits := newReactionRoutes(t, nil, nil)
	c := newTestClient(m.srv.URL, m.srv.Client())

	id, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP")
	if err != nil || id != docStyleReactionID {
		t.Fatalf("CreateReaction: id=%q err=%v", id, err)
	}
	if err := c.DeleteReaction(context.Background(), "om_1", docStyleReactionID); err != nil {
		t.Fatalf("DeleteReaction: %v", err)
	}
	if hits.count() != 2 {
		t.Fatalf("expected create+delete requests, got %d", hits.count())
	}

	method, path, auth, body, hdr := hits.last()
	if method != http.MethodDelete || path != "/open-apis/im/v1/messages/om_1/reactions/"+docStyleReactionID {
		t.Fatalf("delete wire method/path wrong: %s %s", method, path)
	}
	if auth != "Bearer t-mock-token" || body != "" {
		t.Fatalf("delete must bear auth and no body: auth=%q body=%q", auth, body)
	}

	// Create wire contract: confirmed endpoint, JSON reaction_type body, no
	// idempotency-style header of any kind.
	m2, hits2 := newReactionRoutes(t, nil, nil)
	c2 := newTestClient(m2.srv.URL, m2.srv.Client())
	if _, err := c2.CreateReaction(context.Background(), "om_1", "THUMBSUP"); err != nil {
		t.Fatalf("CreateReaction: %v", err)
	}
	method, path, auth, body, hdr = hits2.last()
	if method != http.MethodPost || path != "/open-apis/im/v1/messages/om_1/reactions" {
		t.Fatalf("create wire method/path wrong: %s %s", method, path)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("create body not JSON: %v", err)
	}
	if rt, _ := got["reaction_type"].(map[string]any); rt == nil || rt["emoji_type"] != "THUMBSUP" {
		t.Fatalf("emoji body wrong: %v", got)
	}
	for k := range hdr {
		kl := strings.ToLower(k)
		if strings.Contains(kl, "idempotency") || strings.HasPrefix(kl, "x-lark") || kl == "x-request-id" {
			t.Fatalf("unexpected idempotency-style header %q", k)
		}
	}
	if auth != "Bearer t-mock-token" {
		t.Fatalf("bad auth header: %q", auth)
	}
}

func TestReactionSemanticRejections(t *testing.T) {
	// Both methods must fail on any non-200 HTTP status (even code=0) and on
	// any nonzero Feishu code (even at HTTP 200), preserving status plus the
	// numeric code — recovered leniently even from malformed/truncated
	// non-200 bodies — with bounded redacted single-line errors, and exactly
	// one attempt per call.
	cases := []struct {
		name    string
		status  int
		ct      string
		payload string
		want    []string
	}{
		{"code-nonzero-http-200", 200, "application/json", `{"code":99991668,"msg":"too many requests"}`, []string{"status=200", "code=99991668"}},
		{"http-400-code-0", 400, "application/json", `{"code":0,"msg":"success"}`, []string{"status=400", "code=0"}},
		{"http-500-code", 500, "application/json", `{"code":230099,"msg":"internal"}`, []string{"status=500", "code=230099"}},
		{"malformed-html-502", 502, "text/html", "<html>bad gateway</html>", []string{"status=502"}},
		{"truncated-json-503", 503, "application/json", `{"code":230002,"msg":`, []string{"status=503"}},
	}
	for _, method := range []string{"create", "delete"} {
		for _, tc := range cases {
			tc := tc
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				handler := func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", tc.ct)
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.payload)
				}
				m, hits := newReactionRoutes(t, handler, handler)
				c := newTestClient(m.srv.URL, m.srv.Client())
				_, err1, err2 := dynamicReaction(method, c)
				err := err1
				if err == nil {
					err = err2
				}
				assertSafeFailure(t, err)
				for _, want := range tc.want {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error %q missing %q", err.Error(), want)
					}
				}
				if got := hits.count(); got != 1 {
					t.Fatalf("expected exactly one request, got %d", got)
				}
			})
		}
	}
}

func TestReactionCreateAcknowledgementContract(t *testing.T) {
	// Create must treat every malformed or missing semantic acknowledgement
	// as failure, and must only acknowledge ids DeleteReaction can replay.
	cases := []struct {
		name    string
		payload string
		want    string
	}{
		{"static-ok-no-id", `{"code":0,"msg":"success","data":{}}`, "missing reaction id"},
		{"empty-id", `{"code":0,"msg":"success","data":{"reaction_id":""}}`, "missing reaction id"},
		{"no-data", `{"code":0,"msg":"success"}`, "missing reaction id"},
		{"malformed-200-html", "<html>busy</html>", "malformed reaction acknowledgement"},
		{"truncated-200-json", `{"code":0,"data":{"reaction_id":"x"`, "malformed reaction acknowledgement"},
		{"semantic-code-200", `{"code":230001,"msg":"rejected"}`, "rejected status=200 code=230001"},
		{"missing-code", `{"msg":"ok","data":{"reaction_id":"` + docStyleReactionID + `"}}`, "malformed reaction acknowledgement"},
		{"oversized-body", `{"code":0,"msg":"` + strings.Repeat("a", maxReactionAckBytes+16) + `","data":{"reaction_id":"x"}}`, "malformed reaction acknowledgement"},
		{"id-with-slash", `{"code":0,"msg":"success","data":{"reaction_id":"../evil"}}`, "unusable reaction id"},
		{"id-over-long", `{"code":0,"msg":"success","data":{"reaction_id":"` + strings.Repeat("a", 257) + `"}}`, "unusable reaction id"},
		{"id-with-space", `{"code":0,"msg":"success","data":{"reaction_id":"a b"}}`, "unusable reaction id"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			m, hits := newReactionRoutes(t, func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, http.StatusOK, tc.payload)
			}, nil)
			c := newTestClient(m.srv.URL, m.srv.Client())
			_, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP")
			assertSafeFailure(t, err)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q missing %q", err.Error(), tc.want)
			}
			if hits.count() != 1 {
				t.Fatalf("expected one request, got %d", hits.count())
			}
		})
	}
}

func TestReactionDeleteAcknowledgementContract(t *testing.T) {
	// Like create, delete requires a well-formed JSON envelope with an
	// explicit semantic code at HTTP 200 (the Feishu contract always
	// returns one); oversized or malformed bodies are failures.
	cases := []struct {
		name    string
		status  int
		payload string
		want    string
	}{
		{"empty-body-200", 200, "", "malformed reaction acknowledgement"},
		{"html-body-200", 200, "<html>ok</html>", "malformed reaction acknowledgement"},
		{"missing-code-200", 200, `{"msg":"ok"}`, "malformed reaction acknowledgement"},
		{"semantic-code-200", 200, `{"code":230002,"msg":"not found"}`, "rejected status=200 code=230002"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			m, hits := newReactionRoutes(t, nil, func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, tc.status, tc.payload)
			})
			c := newTestClient(m.srv.URL, m.srv.Client())
			err := c.DeleteReaction(context.Background(), "om_1", docStyleReactionID)
			assertSafeFailure(t, err)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q missing %q", err.Error(), tc.want)
			}
			if hits.count() != 1 {
				t.Fatalf("expected one request, got %d", hits.count())
			}
		})
	}
}

func TestReactionSegmentSafety(t *testing.T) {
	// Structural validation only: no alphabet/format rule that could reject
	// documented SDK id shapes, but traversal/injection shapes refused.
	accept := []string{"r", "a-b_9", "a..b", docStyleReactionID, strings.Repeat("A", 256), "a~b"}
	for _, s := range accept {
		if !validReactionSegment(s) {
			t.Fatalf("safe segment refused: %q", s)
		}
	}
	refuse := []string{"", ".", "..", "a/b", "a/b/..", "a b", "\ta", "a\n", "%2e%2e", "a#b", "a?b", strings.Repeat("a", 257)}
	for _, s := range refuse {
		if validReactionSegment(s) {
			t.Fatalf("unsafe segment accepted: %q", s)
		}
	}
	// Documented message id format stays valid.
	if !validMessageID("om_" + strings.Repeat("a", 32)) {
		t.Fatal("documented message id shape rejected")
	}

	// End to end: every refused id fails before any request is issued.
	m, hits := newReactionRoutes(t, nil, nil)
	c := newTestClient(m.srv.URL, m.srv.Client())
	for _, s := range refuse {
		if err := c.DeleteReaction(context.Background(), "om_1", s); err == nil {
			t.Fatalf("DeleteReaction(%q) must fail", s)
		}
	}
	for _, in := range [][2]string{{"", "OK"}, {"evil/../om", "OK"}, {"not-an-id", "OK"}, {"om_1", ""}} {
		if _, err := c.CreateReaction(context.Background(), in[0], in[1]); err == nil {
			t.Fatalf("CreateReaction(%q,%q) must fail", in[0], in[1])
		}
	}
	if hits.count() != 0 {
		t.Fatalf("no requests may be issued for invalid ids, got %d", hits.count())
	}
}

func TestReactionStrictSingleAttempt(t *testing.T) {
	// Dynamic writes bypass the SDK write path: a semantic token rejection
	// must not be re-sent, and 307/308 redirects must not be followed (and
	// so never re-sent). Each row: exactly one request to the reaction
	// endpoint, zero requests to the would-be redirect target, and a failure.
	// The target would answer with a valid success envelope, so a followed
	// redirect would make the call "succeed" — the asserted error proves no
	// follow happened.
	const targetPath = "/open-apis/im/v1/redirected-reactions"
	cases := []struct {
		name    string
		status  int
		payload string
		want    []string
	}{
		{"token-rejected", 200, `{"code":99991663,"msg":"tenant token invalid"}`, []string{"status=200", "code=99991663"}},
		{"redirect-307", 307, "", []string{"status=307"}},
		{"redirect-308", 308, "", []string{"status=308"}},
	}
	for _, method := range []string{"create", "delete"} {
		for _, tc := range cases {
			tc := tc
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				var attempts, target atomic.Int64
				m := newMockFeishu(t)
				mux := m.srv.Config.Handler.(*http.ServeMux)
				mux.HandleFunc(targetPath, func(w http.ResponseWriter, r *http.Request) {
					target.Add(1)
					respondJSON(w, http.StatusOK, okCreateBody)
				})
				endpoint := func(w http.ResponseWriter, r *http.Request) {
					attempts.Add(1)
					if tc.status/100 == 3 {
						respondRedirect(w, tc.status, targetPath)
						return
					}
					respondJSON(w, tc.status, tc.payload)
				}
				mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", endpoint)
				mux.HandleFunc("DELETE /open-apis/im/v1/messages/om_1/reactions/{reaction_id}", endpoint)
				c := newTestClient(m.srv.URL, m.srv.Client())

				_, err1, err2 := dynamicReaction(method, c)
				err := err1
				if err == nil {
					err = err2
				}
				assertSafeFailure(t, err)
				for _, want := range tc.want {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error %q missing %q", err.Error(), want)
					}
				}
				if got := attempts.Load(); got != 1 {
					t.Fatalf("expected exactly 1 attempt, got %d", got)
				}
				if got := target.Load(); got != 0 {
					t.Fatalf("redirect target must not be contacted, got %d requests", got)
				}
			})
		}
	}
}

func TestReactionTransportCauses(t *testing.T) {
	// Typed, offline-derivable causes for both dynamic methods; every
	// surfaced message stays bounded and redacted.
	//
	// Stall servers get their own release channel registered with t.Cleanup
	// AFTER newMockFeishu registers the server close, so LIFO cleanup order
	// releases the handlers BEFORE Close waits on them (no hang). Handlers
	// additionally return as soon as the client goes away.
	newStallServer := func(t *testing.T) *mockFeishu {
		t.Helper()
		m := newMockFeishu(t)
		rel := make(chan struct{})
		t.Cleanup(func() { close(rel) })
		stall := func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-rel:
				if r.Method == http.MethodPost {
					respondJSON(w, http.StatusOK, `{"code":0,"data":{"reaction_id":"late"}}`)
					return
				}
				respondJSON(w, http.StatusOK, `{"code":0}`)
			case <-r.Context().Done():
			}
		}
		mux := m.srv.Config.Handler.(*http.ServeMux)
		mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", stall)
		mux.HandleFunc("DELETE /open-apis/im/v1/messages/om_1/reactions/{reaction_id}", stall)
		return m
	}

	// client-level timeout: bounded typed cause, single attempt, both methods.
	c := newTestClient(newStallServer(t).srv.URL, &http.Client{Timeout: 120 * time.Millisecond})
	_, errC, _ := dynamicReaction("create", c)
	assertSafeFailure(t, errC)
	if got := errC.Error(); got != "feishu create reaction: timeout" {
		t.Fatalf("create timeout cause: %q", got)
	}
	_, _, errD := dynamicReaction("delete", c)
	assertSafeFailure(t, errD)
	if got := errD.Error(); got != "feishu delete reaction: timeout" {
		t.Fatalf("delete timeout cause: %q", got)
	}

	// caller-context deadline (client without its own Timeout): both
	// client-level timeouts and context deadlines share the single concise
	// "timeout" category, still errors.Is-inspectable as a deadline.
	c2 := newTestClient(newStallServer(t).srv.URL, &http.Client{})
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	if _, err := c2.CreateReaction(ctx, "om_1", "THUMBSUP"); err == nil || err.Error() != "feishu create reaction: timeout" {
		t.Fatalf("create deadline cause: %v", err)
	}
	cancel()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 80*time.Millisecond)
	if err := c2.DeleteReaction(ctx2, "om_1", docStyleReactionID); err == nil || err.Error() != "feishu delete reaction: timeout" {
		t.Fatalf("delete deadline cause: %v", err)
	}
	cancel2()

	// cancellation after token cache priming; the underlying cause stays
	// errors.Is-inspectable through the redacted wrapper.
	m3, _ := newReactionRoutes(t, nil, nil)
	c3 := newTestClient(m3.srv.URL, m3.srv.Client())
	if _, err := c3.CreateReaction(context.Background(), "om_1", "THUMBSUP"); err != nil {
		t.Fatalf("prime create: %v", err)
	}
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	_, err := c3.CreateReaction(cctx, "om_1", "THUMBSUP")
	if err == nil || err.Error() != "feishu create reaction: cancelled" {
		t.Fatalf("create cancel cause: %v", err)
	}
	assertSafeFailure(t, err)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation not inspectable: %v", err)
	}
	if err := c3.DeleteReaction(cctx, "om_1", docStyleReactionID); err == nil || err.Error() != "feishu delete reaction: cancelled" {
		t.Fatalf("delete cancel cause: %v", err)
	}

	// connection refused: prime token cache (fresh dial per request via
	// DisableKeepAlives so the failure is deterministic), then close server.
	{
		m4, _ := newReactionRoutes(t, nil, nil)
		c4 := newTestClient(m4.srv.URL, &http.Client{Transport: &http.Transport{DisableKeepAlives: true}})
		if _, err := c4.CreateReaction(context.Background(), "om_1", "THUMBSUP"); err != nil {
			t.Fatalf("prime create: %v", err)
		}
		m4.srv.Close()
		_, err1, _ := dynamicReaction("create", c4)
		assertSafeFailure(t, err1)
		if got := err1.Error(); got != "feishu create reaction: connection refused" {
			t.Fatalf("create refused cause: %q", got)
		}
		if !errors.Is(err1, syscall.ECONNREFUSED) {
			t.Fatalf("refused cause not inspectable: %v", err1)
		}
		_, _, errD := dynamicReaction("delete", c4)
		assertSafeFailure(t, errD)
		if got := errD.Error(); got != "feishu delete reaction: connection refused" {
			t.Fatalf("delete refused cause: %q", got)
		}
	}

	// torn connection mid-exchange (hijack + immediate close): the client
	// sees EOF or RST depending on the OS — both are safe typed causes.
	{
		m5 := newMockFeishu(t)
		mux := m5.srv.Config.Handler.(*http.ServeMux)
		tear := func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("no hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0) // force RST when the OS supports it
			}
			_ = conn.Close()
		}
		mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", tear)
		mux.HandleFunc("DELETE /open-apis/im/v1/messages/om_1/reactions/{reaction_id}", tear)
		c5 := newTestClient(m5.srv.URL, m5.srv.Client())
		_, err1, _ := dynamicReaction("create", c5)
		assertSafeFailure(t, err1)
		if cause := err1.Error(); cause != "feishu create reaction: connection closed" && cause != "feishu create reaction: connection reset" {
			t.Fatalf("create torn-connection cause: %q", cause)
		}
		_, _, errD := dynamicReaction("delete", c5)
		assertSafeFailure(t, errD)
		if cause := errD.Error(); cause != "feishu delete reaction: connection closed" && cause != "feishu delete reaction: connection reset" {
			t.Fatalf("delete torn-connection cause: %q", cause)
		}
	}

	// token-fetch failure: the safe diagnostics already produced by the
	// token cache are retained verbatim, and no reaction request is issued.
	{
		m6, hits := newReactionRoutes(t, nil, nil)
		c6 := newTestClient(m6.srv.URL, m6.srv.Client())
		m6.srv.Close()
		_, err1, err2 := dynamicReaction("create", c6)
		err := err1
		if err == nil {
			err = err2
		}
		assertSafeFailure(t, err)
		if got := err.Error(); got != "feishu create reaction: feishu token: transport error" {
			t.Fatalf("token failure diagnostics lost: %q", got)
		}
		if hits.count() != 0 {
			t.Fatalf("no reaction request may be issued when token fetch fails, got %d", hits.count())
		}
	}
}

func TestReactStaticCompatibilityUnchanged(t *testing.T) {
	staticOK := `{"code":0,"msg":"success","data":{}}`
	m := newMockFeishu(t)
	mux := m.srv.Config.Handler.(*http.ServeMux)
	var hits atomic.Int64
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		respondJSON(w, http.StatusOK, staticOK)
	})
	c := newTestClient(m.srv.URL, m.srv.Client())

	// Legacy SDK-backed wrapper: static OK without reaction_id succeeds and
	// legacy error wordings are unchanged.
	if err := c.React(context.Background(), "om_1", "THUMBSUP"); err != nil {
		t.Fatalf("React on static OK body must succeed: %v", err)
	}
	if err := c.React(context.Background(), "", "OK"); err == nil || err.Error() != "feishu react: empty message id" {
		t.Fatalf("React empty-id wording: %v", err)
	}
	if err := c.React(context.Background(), "bad/../id", "OK"); err == nil || err.Error() != "feishu react: invalid message id" {
		t.Fatalf("React invalid-id wording: %v", err)
	}
	if err := c.React(context.Background(), "om_1", ""); err == nil || err.Error() != "feishu react: empty emoji" {
		t.Fatalf("React empty-emoji wording: %v", err)
	}

	// Dynamic API on the identical wire response: failure (missing ack id).
	if _, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP"); err == nil {
		t.Fatal("CreateReaction must require a reaction_id acknowledgement")
	}

	// Semantic + transport legacy wordings.
	sem := newMockFeishu(t)
	smux := sem.srv.Config.Handler.(*http.ServeMux)
	smux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, `{"code":99991668,"msg":"too many requests"}`)
	})
	sc := newTestClient(sem.srv.URL, sem.srv.Client())
	if err := sc.React(context.Background(), "om_1", "THUMBSUP"); err == nil || err.Error() != "feishu react: semantic code=99991668" {
		t.Fatalf("legacy semantic wording changed: %v", err)
	}

	tr := newMockFeishu(t)
	tc := newTestClient(tr.srv.URL, tr.srv.Client())
	tr.srv.Close()
	if err := tc.React(context.Background(), "om_1", "THUMBSUP"); err == nil || err.Error() != "feishu react: transport error" {
		t.Fatalf("legacy transport wording changed: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected two endpoint requests, got %d", hits.Load())
	}
}
