package feishu

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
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
		// A missing or malformed Feishu code on a non-200 body stays
		// "unknown": it must never be mistaken for the explicit code=0.
		{"missing-code-502", 502, "application/json", `{"msg":"boom"}`, []string{"status=502", "code=unknown"}},
		{"missing-code-html-403", 403, "text/html", "<html>forbidden</html>", []string{"status=403", "code=unknown"}},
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
		{"static-ok-no-id", `{"code":0,"msg":"success","data":{}}`, "missing reaction id in reply status=200 code=0"},
		{"empty-id", `{"code":0,"msg":"success","data":{"reaction_id":""}}`, "missing reaction id in reply status=200 code=0"},
		{"no-data", `{"code":0,"msg":"success"}`, "missing reaction id in reply status=200 code=0"},
		{"malformed-200-html", "<html>busy</html>", "malformed reaction acknowledgement status=200 code=unknown"},
		{"truncated-200-json", `{"code":0,"data":{"reaction_id":"x"`, "malformed reaction acknowledgement status=200 code=unknown"},
		{"semantic-code-200", `{"code":230001,"msg":"rejected"}`, "rejected status=200 code=230001"},
		{"missing-code", `{"msg":"ok","data":{"reaction_id":"` + docStyleReactionID + `"}}`, "malformed reaction acknowledgement status=200 code=unknown"},
		{"oversized-body", `{"code":0,"msg":"` + strings.Repeat("a", maxReactionAckBytes+16) + `","data":{"reaction_id":"x"}}`, "malformed reaction acknowledgement status=200 code=unknown"},
		{"id-with-slash", `{"code":0,"msg":"success","data":{"reaction_id":"../evil"}}`, "unusable reaction id in reply status=200 code=0"},
		{"id-over-long", `{"code":0,"msg":"success","data":{"reaction_id":"` + strings.Repeat("a", 257) + `"}}`, "unusable reaction id in reply status=200 code=0"},
		{"id-with-space", `{"code":0,"msg":"success","data":{"reaction_id":"a b"}}`, "unusable reaction id in reply status=200 code=0"},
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
		{"empty-body-200", 200, "", "malformed reaction acknowledgement status=200 code=unknown"},
		{"html-body-200", 200, "<html>ok</html>", "malformed reaction acknowledgement status=200 code=unknown"},
		{"missing-code-200", 200, `{"msg":"ok"}`, "malformed reaction acknowledgement status=200 code=unknown"},
		{"wrong-code-type-200", 200, `{"code":"zero"}`, "malformed reaction acknowledgement status=200 code=unknown"},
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

func TestReactionWrongTypedDataKeepsSemanticCode(t *testing.T) {
	// F3 edge: a syntactically valid envelope whose unrelated "data" field
	// has the wrong type (string, number, array instead of object) must not
	// hide a plainly decodable Feishu semantic code. Rejections keep status
	// plus the known code at any HTTP status; success code=0 plus wrong-typed
	// data stays a malformed acknowledgement (never success); invalid,
	// truncated or oversized JSON still never yields an inferred code.
	// Shared semantic probe with the token path; exactly one request per
	// call, bounded redacted single-line errors.
	cases := []struct {
		name    string
		method  string
		status  int
		payload string
		want    string
	}{
		{"create-rejected-wrong-typed-data", "create", 200, `{"code":99991668,"data":"unexpected"}`, "rejected status=200 code=99991668"},
		{"create-rejected-non-200-wrong-typed-data", "create", 503, `{"code":230099,"data":"unexpected"}`, "rejected status=503 code=230099"},
		{"create-zero-code-wrong-typed-data-malformed", "create", 200, `{"code":0,"data":"unexpected"}`, "malformed reaction acknowledgement status=200 code=0"},
		{"create-no-code-from-truncated-json", "create", 200, `{"code":99991668,"data":`, "malformed reaction acknowledgement status=200 code=unknown"},
		{"delete-rejected-wrong-typed-data", "delete", 200, `{"code":230002,"data":42}`, "rejected status=200 code=230002"},
		{"delete-zero-code-wrong-typed-data-malformed", "delete", 200, `{"code":0,"msg":"success","data":[]}`, "malformed reaction acknowledgement status=200 code=0"},
		{"delete-no-code-from-truncated-json", "delete", 200, `{"code":230002,"data":`, "malformed reaction acknowledgement status=200 code=unknown"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			handler := func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, tc.status, tc.payload)
			}
			var m *mockFeishu
			var hits *reactionHits
			if tc.method == "create" {
				m, hits = newReactionRoutes(t, handler, nil)
			} else {
				m, hits = newReactionRoutes(t, nil, handler)
			}
			c := newTestClient(m.srv.URL, m.srv.Client())
			_, err1, err2 := dynamicReaction(tc.method, c)
			err := err1
			if err == nil {
				err = err2
			}
			assertSafeFailure(t, err)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q missing %q", err.Error(), tc.want)
			}
			if got := hits.count(); got != 1 {
				t.Fatalf("expected exactly one request, got %d", got)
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

	// cold token-fetch failure: the bounded typed cause from the token
	// exchange is retained (connection refused), stays errors.Is-inspectable
	// through both wrapper layers, and no reaction request is issued.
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
		if got := err.Error(); got != "feishu create reaction: feishu token: connection refused" {
			t.Fatalf("token failure diagnostics lost: %q", got)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("token refused cause not inspectable: %v", err)
		}
		if hits.count() != 0 {
			t.Fatalf("no reaction request may be issued when token fetch fails, got %d", hits.count())
		}
		_, _, errD := dynamicReaction("delete", c6)
		assertSafeFailure(t, errD)
		if got := errD.Error(); got != "feishu delete reaction: feishu token: connection refused" {
			t.Fatalf("delete token failure diagnostics lost: %q", got)
		}
		if hits.count() != 0 {
			t.Fatalf("no reaction request may be issued when token fetch fails, got %d", hits.count())
		}
	}

	// cold token-fetch timeout: the shared concise "timeout" category is
	// produced by the token exchange too, and no reaction request is issued.
	{
		rel := make(chan struct{})
		var reactionHits atomic.Int64
		mux := http.NewServeMux()
		mux.HandleFunc(tokenPath, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-rel:
			case <-r.Context().Done():
			}
		})
		mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
			reactionHits.Add(1)
			respondJSON(w, http.StatusOK, okCreateBody)
		})
		mux.HandleFunc("DELETE /open-apis/im/v1/messages/om_1/reactions/{reaction_id}", func(w http.ResponseWriter, r *http.Request) {
			reactionHits.Add(1)
			respondJSON(w, http.StatusOK, okDeleteBody)
		})
		stall := httptest.NewServer(mux)
		t.Cleanup(stall.Close)
		t.Cleanup(func() { close(rel) }) // LIFO: releases handlers BEFORE Close waits on them
		c7 := newTestClient(stall.URL, &http.Client{Timeout: 120 * time.Millisecond})
		_, errC, _ := dynamicReaction("create", c7)
		assertSafeFailure(t, errC)
		if got := errC.Error(); got != "feishu create reaction: feishu token: timeout" {
			t.Fatalf("token timeout diagnostics lost: %q", got)
		}
		_, _, errD := dynamicReaction("delete", c7)
		assertSafeFailure(t, errD)
		if got := errD.Error(); got != "feishu delete reaction: feishu token: timeout" {
			t.Fatalf("delete token timeout diagnostics lost: %q", got)
		}
		if got := reactionHits.Load(); got != 0 {
			t.Fatalf("no reaction request may be issued when token fetch stalls, got %d", got)
		}
	}
}

func TestReactionNoDispatchOnTokenAuthFailure(t *testing.T) {
	// A rejected token exchange (HTTP 403 carrying an explicit Feishu code)
	// must fail closed before any dynamic reaction write: no reaction
	// request is issued, nothing is cached, both the HTTP status and the
	// semantic code are reported, and the vendor description is never
	// echoed. Both methods.
	var hits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc(tokenPath, func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusForbidden, `{"code":10003,"msg":"invalid app credentials"}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) { hits.Add(1) })
	mux.HandleFunc("DELETE /open-apis/im/v1/messages/om_1/reactions/{reaction_id}", func(w http.ResponseWriter, r *http.Request) { hits.Add(1) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := newTestClient(srv.URL, nil)

	_, errC := c.CreateReaction(context.Background(), "om_1", "THUMBSUP")
	errD := c.DeleteReaction(context.Background(), "om_1", docStyleReactionID)
	for _, err := range []error{errC, errD} {
		assertSafeFailure(t, err)
		for _, want := range []string{"status=403", "code=10003"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err.Error(), want)
			}
		}
		if strings.Contains(err.Error(), "invalid app credentials") {
			t.Fatalf("vendor description leaked: %q", err.Error())
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("no reaction request may be issued when auth fails, got %d", hits.Load())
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

	// Semantic + transport wordings: rejections carry the HTTP status and
	// semantic code; transport failures carry the bounded typed SDK cause
	// (the SDK maps a refused dial to DialFailedError; its URL-bearing text
	// is never echoed).
	sem := newMockFeishu(t)
	smux := sem.srv.Config.Handler.(*http.ServeMux)
	smux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, `{"code":99991668,"msg":"too many requests"}`)
	})
	sc := newTestClient(sem.srv.URL, sem.srv.Client())
	if err := sc.React(context.Background(), "om_1", "THUMBSUP"); err == nil || err.Error() != "feishu react: rejected status=200 code=99991668" {
		t.Fatalf("semantic wording: %v", err)
	}

	// Transport failures: with the shared credential, a refused auth fetch
	// fails closed predispatch (no reaction request at all, bounded typed
	// token cause), and a torn connection at the reaction stage surfaces the
	// bounded typed cause of the shared SDK error surface.
	tr := newMockFeishu(t)
	tc := newTestClient(tr.srv.URL, tr.srv.Client())
	tr.srv.Close()
	if err := tc.React(context.Background(), "om_1", "THUMBSUP"); err == nil || err.Error() != "feishu react: feishu token: connection refused" {
		t.Fatalf("predispatch auth wording: %v", err)
	}
	tmux := newMockFeishu(t)
	tmux2 := tmux.srv.Config.Handler.(*http.ServeMux)
	tmux2.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0) // force RST where supported
		}
		_ = conn.Close()
	})
	trc := newTestClient(tmux.srv.URL, tmux.srv.Client())
	errTorn := trc.React(context.Background(), "om_1", "THUMBSUP")
	assertSafeFailure(t, errTorn)
	switch cause := strings.TrimPrefix(errTorn.Error(), "feishu react: "); cause {
	case "connection closed", "connection reset":
	default:
		t.Fatalf("torn-connection cause: %q", cause)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected two endpoint requests, got %d", hits.Load())
	}
}

// --- F1 regression: dedicated HTTP/1.1-only, no-replay dynamic transport ---

// h2H1Fixture is a TLS test peer advertising both HTTP/2 and HTTP/1.1 via
// ALPN, hand-serving the reaction endpoints under both protocols:
//
//   - "h2": the first complete stream on each connection is answered with
//     RST_STREAM(REFUSED_STREAM) — by protocol meaning "not processed"; any
//     LATER complete stream receives a valid success envelope, so only a
//     replaying client ever observes success.
//   - "http/1.1" (or a client offering no ALPN): the first completed request
//     is answered by closing the connection without any response bytes; a
//     hypothetical second request (only reachable via a replay or
//     keep-alive reuse) would receive a valid success envelope.
//
// The counters record exactly what was written, so tests can prove both
// HTTP/1.1-only negotiation and that no second write ever happened.
type h2H1Fixture struct {
	ln      net.Listener
	addr    string
	rootCAs *x509.CertPool

	connsMu sync.Mutex
	conns   map[net.Conn]struct{}
	wg      sync.WaitGroup

	h2Conns  atomic.Int32 // TLS connections negotiated as h2
	h2Writes atomic.Int32 // complete HTTP/2 requests (END_STREAM) received
	h1Writes atomic.Int32 // complete HTTP/1.1 requests received
}

func startH2H1Fixture(t *testing.T) *h2H1Fixture {
	t.Helper()
	// Borrow the shared httptest self-signed chain for client-side trust.
	certSrc := httptest.NewTLSServer(nil)
	cert := certSrc.TLS.Certificates[0]
	rootCAs := certSrc.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	certSrc.Close()

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2", "http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	f := &h2H1Fixture{ln: ln, addr: ln.Addr().String(), rootCAs: rootCAs, conns: map[net.Conn]struct{}{}}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			conn, err := f.ln.Accept()
			if err != nil {
				return
			}
			f.track(conn)
			f.wg.Add(1)
			go func() {
				defer f.wg.Done()
				f.serve(conn)
			}()
		}
	}()
	t.Cleanup(f.close)
	return f
}

func (f *h2H1Fixture) track(conn net.Conn) {
	f.connsMu.Lock()
	defer f.connsMu.Unlock()
	f.conns[conn] = struct{}{}
}

func (f *h2H1Fixture) close() {
	_ = f.ln.Close()
	f.connsMu.Lock()
	for conn := range f.conns {
		_ = conn.Close()
	}
	f.connsMu.Unlock()
	f.wg.Wait()
}

func (f *h2H1Fixture) serve(conn net.Conn) {
	defer func() {
		f.connsMu.Lock()
		delete(f.conns, conn)
		f.connsMu.Unlock()
		_ = conn.Close()
	}()
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return
	}
	if err := tlsConn.Handshake(); err != nil {
		return
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	switch tlsConn.ConnectionState().NegotiatedProtocol {
	case "h2":
		f.h2Conns.Add(1)
		f.serveH2(conn)
	default: // "http/1.1" or no ALPN at all: HTTP/1.1 semantics
		f.serveH1(conn)
	}
}

// serveH1 answers HTTP/1.1 reaction requests: the first completed request is
// answered by closing the connection without any response bytes; a
// hypothetical second request would receive a valid success envelope (so a
// replaying client would flip its failure into success).
func (f *h2H1Fixture) serveH1(conn net.Conn) {
	br := bufio.NewReader(conn)
	for {
		if err := readHTTP1Request(br); err != nil {
			return
		}
		if f.h1Writes.Add(1) == 1 {
			return // first completed write: vanish without a response
		}
		body := `{"code":0,"msg":"success","data":{"reaction_id":"replayed"}}`
		fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
		return
	}
}

// readHTTP1Request reads exactly one request (head plus a Content-Length
// framed body, if any) from br.
func readHTTP1Request(br *bufio.Reader) error {
	contentLen := 0
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if v, ok := strings.CutPrefix(strings.ToLower(line), "content-length:"); ok {
			contentLen, _ = strconv.Atoi(strings.TrimSpace(v))
		}
	}
	if contentLen > 0 {
		if _, err := io.CopyN(io.Discard, br, int64(contentLen)); err != nil {
			return err
		}
	}
	return nil
}

// serveH2 is a minimal HTTP/2 server peer: the first complete stream gets
// RST_STREAM(REFUSED_STREAM); any later complete stream on the same
// connection gets a 200 success envelope.
func (f *h2H1Fixture) serveH2(conn net.Conn) {
	var preface [24]byte
	if _, err := io.ReadFull(conn, preface[:]); err != nil {
		return
	}
	writeFrame := func(kind, flags byte, stream uint32, payload []byte) bool {
		n := len(payload)
		header := []byte{byte(n >> 16), byte(n >> 8), byte(n), kind, flags, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(header[5:], stream)
		_, err := conn.Write(append(header, payload...))
		return err == nil
	}
	if !writeFrame(4, 0, 0, nil) { // SETTINGS
		return
	}
	for {
		var frame [9]byte
		if _, err := io.ReadFull(conn, frame[:]); err != nil {
			return
		}
		n := int(frame[0])<<16 | int(frame[1])<<8 | int(frame[2])
		if _, err := io.CopyN(io.Discard, conn, int64(n)); err != nil {
			return
		}
		kind, flags := frame[3], frame[4]
		stream := binary.BigEndian.Uint32(frame[5:])
		if kind == 4 && flags == 0 && !writeFrame(4, 1, 0, nil) { // ACK SETTINGS
			return
		}
		if stream == 0 || flags&1 == 0 || (kind != 0 && kind != 1) {
			continue
		}
		// A complete request (HEADERS or DATA with END_STREAM) was written.
		if f.h2Writes.Add(1) > 1 {
			// Only a replaying client gets here: answer success.
			writeFrame(1, 4, stream, []byte{0x88}) // HEADERS: indexed :status 200
			writeFrame(0, 1, stream, []byte(`{"code":0,"msg":"success","data":{"reaction_id":"replayed"}}`))
			return
		}
		// First complete write: REFUSED_STREAM — semantically "not
		// processed"; a strict client must surface the failure.
		if !writeFrame(3, 0, stream, []byte{0, 0, 0, 7}) {
			return
		}
	}
}

func TestReactionDynamicTransportHTTP1OnlyNoReplay(t *testing.T) {
	// Fixture realism guard: a stock HTTP/2-capable transport negotiates h2
	// via ALPN with this TLS peer, and Go's bundled h2 transport silently
	// replays the REFUSED_STREAM'd first write, receiving success on the
	// replayed attempt. This pins both the fixture's h2 realism and the
	// masked-refusal hazard the dedicated dynamic transport removes.
	{
		f := startH2H1Fixture(t)
		stock := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: f.rootCAs}, ForceAttemptHTTP2: true}
		hc := &http.Client{Transport: stock, Timeout: 10 * time.Second}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
			"https://"+f.addr+"/open-apis/im/v1/messages/om_1/reactions",
			strings.NewReader(`{"reaction_type":{"emoji_type":"DONE"}}`))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("stock transport must negotiate h2 and replay to success: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("replayed response status: %d", resp.StatusCode)
		}
		if f.h2Conns.Load() < 1 || f.h2Writes.Load() != 2 || f.h1Writes.Load() != 0 {
			t.Fatalf("fixture must have served one refused + one replayed h2 write, got conns=%d writes=%d h1=%d",
				f.h2Conns.Load(), f.h2Writes.Load(), f.h1Writes.Load())
		}
	}

	// Production dynamic write path over the same h2-advertising TLS peer:
	// exactly one HTTP/1.1 write, the torn-connection failure surfaced, and
	// no second write — a replaying client would have observed success.
	for _, method := range []string{"create", "delete"} {
		t.Run(method, func(t *testing.T) {
			f := startH2H1Fixture(t)
			stock := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: f.rootCAs}, ForceAttemptHTTP2: true}
			m := newMockFeishu(t) // plain-HTTP mock: only primes the token cache
			c := newTestClient(m.srv.URL, &http.Client{Transport: stock})
			if _, err := c.tokens.get(context.Background()); err != nil {
				t.Fatalf("prime token cache: %v", err)
			}
			c.domain = "https://" + f.addr
			_, err1, err2 := dynamicReaction(method, c)
			err := err1
			if err == nil {
				err = err2
			}
			assertSafeFailure(t, err)
			cause := strings.TrimPrefix(err.Error(), "feishu "+method+" reaction: ")
			if cause != "connection closed" && cause != "connection reset" {
				t.Fatalf("%s: unexpected cause %q", method, cause)
			}
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, syscall.ECONNRESET) {
				t.Fatalf("%s: cause not errors.Is-inspectable: %v", method, err)
			}
			if got := f.h2Writes.Load(); got != 0 {
				t.Fatalf("%s: dynamic write must never use HTTP/2, got %d h2 writes", method, got)
			}
			if got := f.h1Writes.Load(); got != 1 {
				t.Fatalf("%s: exactly one HTTP/1.1 write expected, got %d (a second write would have been served success)", method, got)
			}
		})
	}
}

// countingRoundTripper stands in for an arbitrary custom RoundTripper whose
// replay behavior cannot be verified.
type countingRoundTripper struct{}

func (countingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	panic("must never be reached: dynamic writes fail closed before transport use")
}

func TestReactionDynamicTransportPolicy(t *testing.T) {
	// nil transport: derived from http.DefaultTransport; the shared default
	// is never mutated and the derived transport is HTTP/1.1-only with fresh
	// connections.
	c := newTestClient("http://127.0.0.1:1", &http.Client{Timeout: 5 * time.Second})
	dyn, err := dynamicReactionClient(c.httpClient)
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	dtr := dyn.Transport.(*http.Transport)
	if !dtr.Protocols.HTTP1() || dtr.Protocols.HTTP2() || dtr.Protocols.UnencryptedHTTP2() {
		t.Fatalf("dynamic transport must be HTTP/1.1-only, got %v", dtr.Protocols)
	}
	if !dtr.DisableKeepAlives {
		t.Fatal("dynamic transport must not keep connections alive (reuse replay)")
	}
	if dtr.Protocols == nil || dtr.TLSNextProto != nil || dtr.ForceAttemptHTTP2 {
		t.Fatalf("inherited h2 knobs must be cleared: protocols=%v nextproto=%v force=%v",
			dtr.Protocols, dtr.TLSNextProto, dtr.ForceAttemptHTTP2)
	}
	if dyn.Timeout != 5*time.Second || dyn.CheckRedirect == nil {
		t.Fatalf("client timeout / redirect refusal not preserved: %+v", dyn)
	}
	if def, ok := http.DefaultTransport.(*http.Transport); !ok || def.Protocols != nil || def.DisableKeepAlives {
		t.Fatalf("shared default transport mutated: ok=%v protocols=%v keepalive=%v",
			ok, def.Protocols, def.DisableKeepAlives)
	}

	// injected stock transport: TLS trust, proxy and timeout settings are
	// preserved on the clone; h2 capabilities (ForceAttemptHTTP2, inherited
	// "h2" ALPN) are stripped; the injected transport itself stays untouched.
	injected := &http.Transport{
		TLSClientConfig: &tls.Config{
			RootCAs:    x509.NewCertPool(),
			NextProtos: []string{"h2", "http/1.1"},
			ServerName: "feishu.test",
		},
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 3 * time.Second,
		Proxy:               func(*http.Request) (*url.URL, error) { return url.Parse("http://proxy.invalid:3128") },
	}
	base := &http.Client{Transport: injected, Timeout: 9 * time.Second}
	dyn2, err := dynamicReactionClient(base)
	if err != nil {
		t.Fatalf("derive injected: %v", err)
	}
	dtr2 := dyn2.Transport.(*http.Transport)
	if dtr2.TLSClientConfig == injected.TLSClientConfig {
		t.Fatal("TLS config must be cloned, not shared")
	}
	if dtr2.TLSClientConfig.RootCAs != injected.TLSClientConfig.RootCAs || dtr2.TLSClientConfig.ServerName != "feishu.test" {
		t.Fatal("TLS trust settings not preserved")
	}
	if got := dtr2.TLSClientConfig.NextProtos; len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("inherited h2 ALPN must be stripped, got %v", got)
	}
	if !dtr2.Protocols.HTTP1() || dtr2.Protocols.HTTP2() {
		t.Fatalf("ForceAttemptHTTP2 must be overridden to HTTP/1.1-only, got %v", dtr2.Protocols)
	}
	if dtr2.TLSNextProto != nil || dtr2.ForceAttemptHTTP2 {
		t.Fatalf("injected h2 knobs must be cleared on the clone: nextproto=%v force=%v",
			dtr2.TLSNextProto, dtr2.ForceAttemptHTTP2)
	}
	if dtr2.Proxy == nil || dtr2.TLSHandshakeTimeout != 3*time.Second || !dtr2.DisableKeepAlives {
		t.Fatalf("dial/handshake-timeout/no-keep-alive not preserved: proxy-nil=%v handshake-timeout=%v keepalive=%v",
			dtr2.Proxy == nil, dtr2.TLSHandshakeTimeout, dtr2.DisableKeepAlives)
	}
	if injected.Protocols != nil || injected.DisableKeepAlives || len(injected.TLSClientConfig.NextProtos) != 2 {
		t.Fatalf("injected transport mutated: protocols=%v keepalive=%v nextprotos=%v",
			injected.Protocols, injected.DisableKeepAlives, injected.TLSClientConfig.NextProtos)
	}
	if base.Transport != injected {
		t.Fatal("base client transport was swapped")
	}

	// custom RoundTripper: single-write semantics cannot be proven — fail
	// closed before any request is issued, with a bounded single-line error.
	base3 := &http.Client{Transport: countingRoundTripper{}}
	policyErr := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("custom RoundTripper must fail closed, not be used: %v", r)
			}
		}()
		_, err = dynamicReactionClient(base3)
		return err
	}()
	if policyErr == nil || !strings.Contains(policyErr.Error(), "unsupported custom transport policy") {
		t.Fatalf("custom RoundTripper must fail closed, got %v", policyErr)
	}
	if strings.ContainsAny(policyErr.Error(), "\n\r") || len(policyErr.Error()) > 200 {
		t.Fatalf("policy error must stay bounded and single-line: %q", policyErr.Error())
	}

	// custom TLS dialer: its own handshake bypasses the cloned TLSClientConfig
	// and its ALPN policy, so h2 negotiation cannot be ruled out — fail closed.
	base4 := &http.Client{Transport: &http.Transport{
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return tls.Dial(network, addr, &tls.Config{RootCAs: x509.NewCertPool(), NextProtos: []string{"h2"}})
		},
	}}
	policyErr4 := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("custom TLS dialer must fail closed, not be used: %v", r)
			}
		}()
		_, err = dynamicReactionClient(base4)
		return err
	}()
	if policyErr4 == nil || !strings.Contains(policyErr4.Error(), "unsupported custom TLS dialer policy") {
		t.Fatalf("custom TLS dialer must fail closed, got %v", policyErr4)
	}
	if strings.ContainsAny(policyErr4.Error(), "\n\r") || len(policyErr4.Error()) > 200 {
		t.Fatalf("policy error must stay bounded and single-line: %q", policyErr4.Error())
	}
}

// --- F3 regression: body-read failures keep the known HTTP status ---

func TestReactionAckBodyReadFailureCarriesStatus(t *testing.T) {
	// The response head (status line and headers) is delivered, then the
	// chunked body dies mid-chunk: the body read fails while the known HTTP
	// status must survive alongside the typed cause. Both methods.
	truncated := func(status string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijacker", http.StatusInternalServerError)
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			fmt.Fprintf(conn, "HTTP/1.1 %s\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n40\r\n", status)
			// Announce a 64-byte chunk, deliver nothing, then FIN: the client
			// read fails with an unexpected EOF (or RST on some stacks).
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.CloseWrite()
			}
		}
	}
	for _, method := range []string{"create", "delete"} {
		t.Run(method, func(t *testing.T) {
			m, hits := newReactionRoutes(t, truncated("200 OK"), truncated("502 Bad Gateway"))
			c := newTestClient(m.srv.URL, m.srv.Client())
			_, err1, err2 := dynamicReaction(method, c)
			err := err1
			if err == nil {
				err = err2
			}
			assertSafeFailure(t, err)
			wantStatus := "status=200"
			if method == "delete" {
				wantStatus = "status=502"
			}
			for _, want := range []string{"read failed", wantStatus, "connection closed"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q missing %q", err.Error(), want)
				}
			}
			var te *transportError
			if !errors.As(err, &te) || te.status == 0 {
				t.Fatalf("known status not preserved on typed error: %v", err)
			}
			if !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
				t.Fatalf("read failure cause not inspectable: %v", err)
			}
			if got := hits.count(); got != 1 {
				t.Fatalf("expected exactly one request, got %d", got)
			}
		})
	}
}

// --- F3 regression: typed, redacted causes for the shared classifier ---

type staticTimeoutError struct{}

func (e *staticTimeoutError) Error() string {
	return "leaky i/o timeout detail https://secret.invalid/endpoint"
}
func (e *staticTimeoutError) Timeout() bool   { return true }
func (e *staticTimeoutError) Temporary() bool { return true }

func TestReactionTransportCauseClassification(t *testing.T) {
	// Typed, offline-derivable causes keep their concise category while the
	// underlying error text (URLs, hosts, credentials) is never echoed.
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"dns", &url.Error{Op: "Post", URL: "https://secret.invalid/open-apis/token", Err: &net.DNSError{Err: "no such host", Name: "secret.invalid"}}, "dns failure"},
		{"tls-cert", &tls.CertificateVerificationError{Err: errors.New("x509: certificate signed by unknown authority")}, "tls failure"},
		{"tls-record", &tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}, "tls failure"},
		// crypto/tls surfaces RecordHeaderError as a value, so the value form
		// must classify as TLS too (errors.As misses it via pointer targets).
		{"tls-record-value", tls.RecordHeaderError{Msg: "invalid TLS record header"}, "tls failure"},
		{"timeout", &staticTimeoutError{}, "timeout"},
		{"reset", fmt.Errorf("read tcp 10.0.0.1:1: %w", syscall.ECONNRESET), "connection reset"},
		{"refused", fmt.Errorf("dial: %w", syscall.ECONNREFUSED), "connection refused"},
		{"cancelled", fmt.Errorf("request: %w", context.Canceled), "cancelled"},
		{"generic", errors.New("something odd happened https://secret.invalid"), "transport failure"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			te := &transportError{op: "feishu probe", reason: reactionTransportCause(tc.err), err: tc.err}
			if got := te.Error(); got != "feishu probe: "+tc.want {
				t.Fatalf("cause = %q, want %q", got, tc.want)
			}
			if strings.Contains(te.Error(), "secret.invalid") || strings.ContainsAny(te.Error(), "\n\r") {
				t.Fatalf("cause must stay redacted and single-line: %q", te.Error())
			}
			if !errors.Is(te, tc.err) {
				t.Fatalf("underlying cause not inspectable: %v", te)
			}
		})
	}
	// Unknown status stays 0 on request-phase failures; the status only
	// appears once a response was received and its body read failed.
	if (&transportError{op: "op", reason: "timeout"}).Error() != "op: timeout" {
		t.Fatal("request-phase failure must not carry a status")
	}
}
