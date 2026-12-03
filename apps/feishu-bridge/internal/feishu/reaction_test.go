package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Reaction endpoints under test (offline mock server):
//   create: POST   /open-apis/im/v1/messages/:message_id/reactions
//   delete: DELETE /open-apis/im/v1/messages/:message_id/reactions/:reaction_id

// docStyleReactionID mirrors the reaction_id shape documented by the im/v1
// SDK (base64url alphabet, ~64 chars).
const docStyleReactionID = "ZCaCIjUBVVWSrm5L-3ZTwABcdefghsNa8dHVplEzzSfJVUVLMLcS_"

// reactionHits records reaction requests seen by the mock (method, path,
// auth, body). Handlers run on server goroutines, so access is mutex-guarded.
type reactionHits struct {
	mu     sync.Mutex
	method []string
	path   []string
	auth   []string
	body   []string
}

func (h *reactionHits) add(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.method = append(h.method, r.Method)
	h.path = append(h.path, r.URL.EscapedPath())
	h.auth = append(h.auth, r.Header.Get("Authorization"))
	h.body = append(h.body, string(body))
}

func (h *reactionHits) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.method)
}

func (h *reactionHits) last() (method, path, auth, body string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.method) == 0 {
		return "", "", "", ""
	}
	return h.method[len(h.method)-1], h.path[len(h.path)-1], h.auth[len(h.auth)-1], h.body[len(h.body)-1]
}

// respondJSON writes a Feishu-style JSON envelope.
func respondJSON(w http.ResponseWriter, status int, payload string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, payload)
}

// assertBoundedRedacted asserts failure-path UX invariants: the error exists,
// is single-line, bounded, and carries no URL/host/path/token/emoji/body
// fragments from the mock exchange.
func assertBoundedRedacted(t *testing.T, err error) {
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

// newReactionMock extends the shared text-send mock with reaction routes.
func newReactionMock(t *testing.T) (*mockFeishu, *reactionHits) {
	t.Helper()
	m := newMockFeishu(t)
	hits := &reactionHits{}
	mux := m.srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		hits.add(r)
		respondJSON(w, http.StatusOK, `{"code":0,"msg":"success","data":{"reaction_id":"`+docStyleReactionID+`"}}`)
	})
	mux.HandleFunc("DELETE /open-apis/im/v1/messages/om_1/reactions/{reaction_id}", func(w http.ResponseWriter, r *http.Request) {
		hits.add(r)
		respondJSON(w, http.StatusOK, `{"code":0,"msg":"success"}`)
	})
	return m, hits
}

func TestCreateReactionSuccessShape(t *testing.T) {
	m, hits := newReactionMock(t)
	c := newTestClient(m.srv.URL, m.srv.Client())

	id, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP")
	if err != nil {
		t.Fatalf("CreateReaction: %v", err)
	}
	if id != docStyleReactionID {
		t.Fatalf("reaction id mismatch: %q", id)
	}
	if got := hits.count(); got != 1 {
		t.Fatalf("expected exactly one create request, got %d", got)
	}
	method, path, auth, body := hits.last()
	if method != http.MethodPost || path != "/open-apis/im/v1/messages/om_1/reactions" {
		t.Fatalf("wrong wire method/path: %s %s", method, path)
	}
	if auth != "Bearer t-mock-token" {
		t.Fatalf("bad auth header: %q", auth)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	rt, _ := got["reaction_type"].(map[string]any)
	if rt == nil || rt["emoji_type"] != "THUMBSUP" {
		t.Fatalf("emoji body wrong: %v", got)
	}
}

func TestCreateReactionRequiresAcknowledgedReactionID(t *testing.T) {
	cases := []string{
		`{"code":0,"msg":"success","data":{}}`,                 // no id in data
		`{"code":0,"msg":"success","data":{"reaction_id":""}}`, // empty id
		`{"code":0,"msg":"success"}`,                           // data missing entirely
	}
	for _, payload := range cases {
		payload := payload
		t.Run(payload, func(t *testing.T) {
			m := newMockFeishu(t)
			mux := m.srv.Config.Handler.(*http.ServeMux)
			mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, http.StatusOK, payload)
			})
			c := newTestClient(m.srv.URL, m.srv.Client())
			_, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP")
			if err == nil {
				t.Fatal("malformed/missing create acknowledgement must fail")
			}
			assertBoundedRedacted(t, err)
		})
	}
}

func TestCreateReactionSemanticRejectionCarriesStatusAndCode(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		payload string
		want    []string
	}{
		{"code-nonzero-http-200", 200, `{"code":99991668,"msg":"too many requests"}`, []string{"status=200", "code=99991668"}},
		{"http-400-code-0", 400, `{"code":0,"msg":"success"}`, []string{"status=400", "code=0"}},
		{"http-500-code", 500, `{"code":230099,"msg":"internal"}`, []string{"status=500", "code=230099"}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			m := newMockFeishu(t)
			mux := m.srv.Config.Handler.(*http.ServeMux)
			mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, tc.status, tc.payload)
			})
			c := newTestClient(m.srv.URL, m.srv.Client())
			_, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP")
			assertBoundedRedacted(t, err)
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q missing %q", err.Error(), want)
				}
			}
		})
	}
}

func TestCreateReactionMalformedAckIsFailure(t *testing.T) {
	cases := []struct {
		name    string
		ct      string
		payload string
	}{
		{"html-body", "text/html", "<html>busy</html>"},
		{"truncated-json", "application/json", `{"code":0,`},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			m := newMockFeishu(t)
			mux := m.srv.Config.Handler.(*http.ServeMux)
			mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ct)
				_, _ = io.WriteString(w, tc.payload)
			})
			c := newTestClient(m.srv.URL, m.srv.Client())
			_, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP")
			assertBoundedRedacted(t, err)
		})
	}
}

func TestReactionInputValidationIssuesNoRequest(t *testing.T) {
	m, hits := newReactionMock(t)
	c := newTestClient(m.srv.URL, m.srv.Client())
	ctx := context.Background()

	badCreates := [][2]string{
		{"", "OK"},           // empty message id
		{"evil/../om", "OK"}, // path-hostile message id
		{"not-an-id", "OK"},  // wrong id format
		{"om_1", ""},         // empty emoji
	}
	for _, in := range badCreates {
		if _, err := c.CreateReaction(ctx, in[0], in[1]); err == nil {
			t.Fatalf("CreateReaction(%q,%q) must fail", in[0], in[1])
		}
	}
	badDeletes := [][2]string{
		{"", "rid"},                        // empty message id
		{"om_1", ""},                       // empty reaction id
		{"om_1", "a/b"},                    // path separator
		{"om_1", ".."},                     // dot-dot traversal
		{"om_1", "%2e%2e"},                 // percent encoding
		{"om_1", "a b"},                    // whitespace
		{"om_1", strings.Repeat("a", 129)}, // over-long
	}
	for _, in := range badDeletes {
		if err := c.DeleteReaction(ctx, in[0], in[1]); err == nil {
			t.Fatalf("DeleteReaction(%q,%q) must fail", in[0], in[1])
		}
	}
	if got := hits.count(); got != 0 {
		t.Fatalf("no requests should have been issued, got %d", got)
	}
}

func TestReactionIDValidationKeepsDocumentedSDKFormats(t *testing.T) {
	// Documented shapes must pass: single-char ids, ~64-char base64url ids
	// (SDK doc example alphabet), and the 128-char bound edge.
	for _, s := range []string{
		"r",
		"ZCaCIjUBVVWSrm5L-3ZTw1234567890sNa8dHVplEzzSfJVUVLMLcS_",
		strings.Repeat("A", 128),
		"a-b_9",
	} {
		if !validReactionID(s) {
			t.Fatalf("documented reaction id shape rejected: %q", s)
		}
	}
	if !validMessageID("om_" + strings.Repeat("a", 32)) {
		t.Fatal("documented message id shape rejected")
	}
}

func TestDeleteReactionSuccessShape(t *testing.T) {
	m, hits := newReactionMock(t)
	c := newTestClient(m.srv.URL, m.srv.Client())

	if err := c.DeleteReaction(context.Background(), "om_1", docStyleReactionID); err != nil {
		t.Fatalf("DeleteReaction: %v", err)
	}
	if got := hits.count(); got != 1 {
		t.Fatalf("expected exactly one delete request, got %d", got)
	}
	method, path, auth, body := hits.last()
	if method != http.MethodDelete {
		t.Fatalf("delete must use DELETE, got %s", method)
	}
	if path != "/open-apis/im/v1/messages/om_1/reactions/"+docStyleReactionID {
		t.Fatalf("wrong delete path: %s", path)
	}
	if auth != "Bearer t-mock-token" {
		t.Fatalf("bad auth header: %q", auth)
	}
	if body != "" {
		t.Fatalf("delete must carry no body, got %q", body)
	}
}

func TestDeleteReactionSemanticRejectionCarriesStatusAndCode(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		payload string
		want    []string
	}{
		{"code-nonzero-http-200", 200, `{"code":230002,"msg":"not found"}`, []string{"status=200", "code=230002"}},
		{"http-404-code-0", 404, `{"code":0,"msg":"success"}`, []string{"status=404", "code=0"}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			m := newMockFeishu(t)
			mux := m.srv.Config.Handler.(*http.ServeMux)
			mux.HandleFunc("DELETE /open-apis/im/v1/messages/om_1/reactions/{reaction_id}", func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, tc.status, tc.payload)
			})
			c := newTestClient(m.srv.URL, m.srv.Client())
			err := c.DeleteReaction(context.Background(), "om_1", docStyleReactionID)
			assertBoundedRedacted(t, err)
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q missing %q", err.Error(), want)
				}
			}
		})
	}
}

func TestReactStaticOKCompatibilityUnchanged(t *testing.T) {
	staticOK := `{"code":0,"msg":"success","data":{}}`
	m := newMockFeishu(t)
	mux := m.srv.Config.Handler.(*http.ServeMux)
	var hits atomic.Int64
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		respondJSON(w, http.StatusOK, staticOK)
	})
	c := newTestClient(m.srv.URL, m.srv.Client())

	// Legacy wrapper: static OK without reaction_id stays a success.
	if err := c.React(context.Background(), "om_1", "THUMBSUP"); err != nil {
		t.Fatalf("React on static OK body must succeed: %v", err)
	}
	// Dynamic API on the identical wire response: failure (missing ack id).
	if _, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP"); err == nil {
		t.Fatal("CreateReaction must require a reaction_id acknowledgement")
	}
	if hits.Load() != 2 {
		t.Fatalf("expected two create requests, got %d", hits.Load())
	}
}

func TestReactLegacyErrorWordingsUnchanged(t *testing.T) {
	semantic := newMockFeishu(t)
	smux := semantic.srv.Config.Handler.(*http.ServeMux)
	smux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, `{"code":99991668,"msg":"too many requests"}`)
	})
	sc := newTestClient(semantic.srv.URL, semantic.srv.Client())
	err := sc.React(context.Background(), "om_1", "THUMBSUP")
	if err == nil || err.Error() != "feishu react: semantic code=99991668" {
		t.Fatalf("legacy semantic wording changed: %v", err)
	}

	// Transport failure keeps the legacy wording too (closed server: dial
	// failure; the SDK may re-attempt dial failures internally, still error).
	m := newMockFeishu(t)
	c := newTestClient(m.srv.URL, m.srv.Client())
	m.srv.Close()
	if err := c.React(context.Background(), "om_1", "THUMBSUP"); err == nil || err.Error() != "feishu react: transport error" {
		t.Fatalf("legacy transport wording changed: %v", err)
	}
}

func TestCreateReactionTimeoutCauseRedacted(t *testing.T) {
	m := newMockFeishu(t)
	mux := m.srv.Config.Handler.(*http.ServeMux)
	release := make(chan struct{})
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		<-release // hang until the client times out
		respondJSON(w, http.StatusOK, `{"code":0,"msg":"success","data":{"reaction_id":"x"}}`)
	})
	t.Cleanup(func() { close(release) })

	hc := &http.Client{Timeout: 120 * time.Millisecond}
	c := newTestClient(m.srv.URL, hc)
	_, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP")
	assertBoundedRedacted(t, err)
	if got := err.Error(); got != "feishu create reaction: client timeout" {
		t.Fatalf("expected typed client timeout cause, got %q", got)
	}
}

func TestCreateReactionContextCancelIsInspectablyCancelled(t *testing.T) {
	m, _ := newReactionMock(t)
	c := newTestClient(m.srv.URL, m.srv.Client())

	// Prime the token cache so the cancelled request fails at HTTP Do, not
	// during token fetch.
	if _, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP"); err != nil {
		t.Fatalf("prime create: %v", err)
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.CreateReaction(cctx, "om_1", "THUMBSUP")
	if err == nil {
		t.Fatal("cancelled create must fail")
	}
	if got := err.Error(); got != "feishu create reaction: cancelled" {
		t.Fatalf("expected cancelled cause, got %q", got)
	}
	assertBoundedRedacted(t, err)
	// The caller must be able to inspect the underlying cancellation through
	// the redacted wrapper.
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("underlying cancellation not inspectable: %v", err)
	}
}

func TestDeleteReactionTimeoutCauseRedacted(t *testing.T) {
	m := newMockFeishu(t)
	mux := m.srv.Config.Handler.(*http.ServeMux)
	release := make(chan struct{})
	mux.HandleFunc("DELETE /open-apis/im/v1/messages/om_1/reactions/{reaction_id}", func(w http.ResponseWriter, r *http.Request) {
		<-release
		respondJSON(w, http.StatusOK, `{"code":0,"msg":"success"}`)
	})
	t.Cleanup(func() { close(release) })

	hc := &http.Client{Timeout: 120 * time.Millisecond}
	c := newTestClient(m.srv.URL, hc)
	err := c.DeleteReaction(context.Background(), "om_1", docStyleReactionID)
	assertBoundedRedacted(t, err)
	if got := err.Error(); got != "feishu delete reaction: client timeout" {
		t.Fatalf("expected typed client timeout cause, got %q", got)
	}
}

func TestReactionWritesNotRetriedAfterFailure(t *testing.T) {
	m := newMockFeishu(t)
	mux := m.srv.Config.Handler.(*http.ServeMux)
	var creates, deletes atomic.Int64
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		creates.Add(1)
		respondJSON(w, http.StatusOK, `{"code":99991668,"msg":"too many requests"}`)
	})
	mux.HandleFunc("DELETE /open-apis/im/v1/messages/om_1/reactions/{reaction_id}", func(w http.ResponseWriter, r *http.Request) {
		deletes.Add(1)
		respondJSON(w, http.StatusOK, `{"code":99991668,"msg":"too many requests"}`)
	})
	c := newTestClient(m.srv.URL, m.srv.Client())

	if _, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP"); err == nil {
		t.Fatal("semantic failure must be an error")
	}
	if err := c.DeleteReaction(context.Background(), "om_1", docStyleReactionID); err == nil {
		t.Fatal("semantic failure must be an error")
	}
	if creates.Load() != 1 {
		t.Fatalf("create must not be retried after failure, got %d requests", creates.Load())
	}
	if deletes.Load() != 1 {
		t.Fatalf("delete must not be retried after failure, got %d requests", deletes.Load())
	}
}

func TestReactionWritesNotRetriedAfterTransportTimeout(t *testing.T) {
	m := newMockFeishu(t)
	mux := m.srv.Config.Handler.(*http.ServeMux)
	release := make(chan struct{})
	var creates atomic.Int64
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		creates.Add(1)
		<-release // first (only) request hangs past the client timeout
		respondJSON(w, http.StatusOK, `{"code":0,"msg":"success","data":{"reaction_id":"x"}}`)
	})
	t.Cleanup(func() { close(release) })

	hc := &http.Client{Timeout: 120 * time.Millisecond}
	c := newTestClient(m.srv.URL, hc)
	if _, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP"); err == nil {
		t.Fatal("timeout must be an error")
	}
	if creates.Load() != 1 {
		t.Fatalf("create write must not be re-issued after timeout, got %d requests", creates.Load())
	}
}

func TestCreateReactionSDKTokenInvalidRetryIsBounded(t *testing.T) {
	// The SDK re-sends once on a token-invalid semantic code (server-side
	// pre-write rejection) — bounded at two total attempts, then success.
	m := newMockFeishu(t)
	mux := m.srv.Config.Handler.(*http.ServeMux)
	var creates atomic.Int64
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		n := creates.Add(1)
		if n == 1 {
			respondJSON(w, http.StatusOK, `{"code":99991663,"msg":"tenant token invalid"}`)
			return
		}
		respondJSON(w, http.StatusOK, `{"code":0,"msg":"success","data":{"reaction_id":"`+docStyleReactionID+`"}}`)
	})
	c := newTestClient(m.srv.URL, m.srv.Client())

	id, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP")
	if err != nil {
		t.Fatalf("CreateReaction after bounded token retry: %v", err)
	}
	if id != docStyleReactionID {
		t.Fatalf("reaction id mismatch: %q", id)
	}
	if creates.Load() != 2 {
		t.Fatalf("expected exactly 2 attempts (1 bounded token retry), got %d", creates.Load())
	}
}

func TestCreateReactionRedirectDoesNotResendWrite(t *testing.T) {
	// Go's default client rewrites POST→GET on 302: the write body is never
	// re-sent to the redirect target. The final (non-JSON) response must
	// surface as a failure, not a false success.
	m := newMockFeishu(t)
	mux := m.srv.Config.Handler.(*http.ServeMux)
	var creates atomic.Int64
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		creates.Add(1)
		if r.Method != http.MethodPost {
			t.Errorf("unexpected %s on create path", r.Method)
		}
		http.Redirect(w, r, "/open-apis/im/v1/redirected-reactions", http.StatusFound)
	})
	mux.HandleFunc("/open-apis/im/v1/redirected-reactions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("redirect target must see GET, got %s", r.Method)
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html>gone</html>")
	})
	c := newTestClient(m.srv.URL, m.srv.Client())

	_, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP")
	assertBoundedRedacted(t, err)
	if creates.Load() != 1 {
		t.Fatalf("create write must not be re-POSTed on redirect, got %d", creates.Load())
	}
}

func TestReactionFailureKeepsNumericCodeUnderRedaction(t *testing.T) {
	// The SDK config logs at LogLevelError only, so nothing in the reaction
	// failure path emits diagnostics above that level; every surfaced
	// message stays redacted while the numeric Feishu code survives.
	m := newMockFeishu(t)
	mux := m.srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("POST /open-apis/im/v1/messages/om_1/reactions", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusInternalServerError, `{"code":99991668,"msg":"boom om_1 secret t-mock-token"}`)
	})
	c := newTestClient(m.srv.URL, m.srv.Client())
	_, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP")
	assertBoundedRedacted(t, err)
	if !strings.Contains(err.Error(), "code=99991668") {
		t.Fatalf("numeric code must survive redaction: %q", err.Error())
	}
}

func TestReactionTransportFailureOnRefusedConnection(t *testing.T) {
	m := newMockFeishu(t)
	c := newTestClient(m.srv.URL, m.srv.Client())
	m.srv.Close() // connection refused (dial failure)

	_, err := c.CreateReaction(context.Background(), "om_1", "THUMBSUP")
	assertBoundedRedacted(t, err)
	if got := err.Error(); got != "feishu create reaction: connection failed" {
		t.Fatalf("expected connection failed cause, got %q", got)
	}
	err = c.DeleteReaction(context.Background(), "om_1", docStyleReactionID)
	assertBoundedRedacted(t, err)
	if got := err.Error(); got != "feishu delete reaction: connection failed" {
		t.Fatalf("expected connection failed cause, got %q", got)
	}
}
