package feishu

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// tinyPNG is a valid 1x1 PNG so image downloads exercise real content
// sniffing instead of fake literal bytes.
var tinyPNG = mustBase64PNG()

func mustBase64PNG() []byte {
	b, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	if err != nil {
		panic(err)
	}
	return b
}

func newDownloadMock(t *testing.T, body []byte, status int, kind string) (*mockFeishu, string) {
	t.Helper()
	m := newMockFeishu(t)
	mux := m.srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("/open-apis/im/v1/messages/{id}/resources/{key}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != "om_msg1" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("type") != kind {
			t.Errorf("want type=%s, got %q", kind, r.URL.Query().Get("type"))
		}
		if r.Header.Get("Authorization") != "Bearer t-mock-token" {
			t.Errorf("bad auth header")
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(body)
	})
	return m, m.srv.URL
}

func TestDownloadSuccessAndNaming(t *testing.T) {
	payload := tinyPNG
	_, base := newDownloadMock(t, payload, http.StatusOK, "image")
	c := newTestClient(base, nil)
	dir := t.TempDir()

	att, err := c.Download(context.Background(), "om_msg1", Resource{Key: "img_k1", Kind: "image", Name: "截图 一.png"}, dir, 1<<20)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if att.Size != int64(len(payload)) || att.Kind != "image" {
		t.Fatalf("attachment wrong: %+v", att)
	}
	got, err := os.ReadFile(att.Path)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("content mismatch: %v", err)
	}
	if !strings.HasSuffix(att.Name, ".png") {
		t.Fatalf("sniffed PNG must end with .png, got %q", att.Name)
	}
	wantPrefix := idempotencyUUID("img_k1")[:12]
	if !strings.HasPrefix(att.Name, wantPrefix+"-") {
		t.Fatalf("name missing key digest prefix: %q", att.Name)
	}
	if !strings.HasSuffix(att.Name, "截图 一.png") || strings.ContainsAny(att.Name, "/") {
		t.Fatalf("bad filename: %q", att.Name)
	}
	fi, err := os.Stat(att.Path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode want 0600, got %v", fi.Mode())
	}
	di, _ := os.Stat(dir)
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode want 0700, got %v", di.Mode())
	}
}

func TestDownloadFakeImageBytesRefused(t *testing.T) {
	// Non-image bytes downloaded as an image must be refused, not saved.
	_, base := newDownloadMock(t, []byte("PNGDATA-payload"), http.StatusOK, "image")
	c := newTestClient(base, nil)
	if _, err := c.Download(context.Background(), "om_msg1", Resource{Key: "img_k1", Kind: "image", Name: "a.png"}, t.TempDir(), 1<<20); !errors.Is(err, ErrNotRealImage) {
		t.Fatalf("want ErrNotRealImage, got %v", err)
	}
}

func TestDownloadSameDisplayNameNoOverwrite(t *testing.T) {
	_, base := newDownloadMock(t, tinyPNG, http.StatusOK, "image")
	c := newTestClient(base, nil)
	dir := t.TempDir()

	_, err := c.Download(context.Background(), "om_msg1", Resource{Key: "img_k1", Kind: "image", Name: "shot.png"}, dir, 1024)
	if err != nil {
		t.Fatalf("download1: %v", err)
	}
	// Different key, same display name: must not overwrite the first file.
	att2, err := c.Download(context.Background(), "om_msg1", Resource{Key: "img_k2", Kind: "image", Name: "shot.png"}, dir, 1024)
	if err != nil {
		t.Fatalf("download2: %v", err)
	}
	names := map[string]bool{}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		names[e.Name()] = true
	}
	if len(entries) != 2 {
		t.Fatalf("want 2 distinct files, got %v", names)
	}
	want2 := idempotencyUUID("img_k2")[:12]
	if !strings.HasPrefix(att2.Name, want2+"-") {
		t.Fatalf("second name wrong: %q", att2.Name)
	}
}

func TestDownloadTooLargeCleansUp(t *testing.T) {
	payload := tinyPNG
	_, base := newDownloadMock(t, payload, http.StatusOK, "image")
	c := newTestClient(base, nil)
	dir := t.TempDir()

	_, err := c.Download(context.Background(), "om_msg1", Resource{Key: "img_k1", Kind: "image"}, dir, 10)
	if !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("want ErrAttachmentTooLarge, got %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("temp files must be cleaned up, found %v", entries)
	}
}

func TestDownloadServerErrorAndRateLimit(t *testing.T) {
	_, base429 := newDownloadMock(t, nil, http.StatusTooManyRequests, "image")
	c := newTestClient(base429, nil)
	_, err := c.Download(context.Background(), "om_msg1", Resource{Key: "img_k1", Kind: "image"}, t.TempDir(), 1024)
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("429 must error, got %v", err)
	}

	_, base500 := newDownloadMock(t, nil, http.StatusInternalServerError, "image")
	c = newTestClient(base500, nil)
	_, err = c.Download(context.Background(), "om_msg1", Resource{Key: "img_k1", Kind: "image"}, t.TempDir(), 1024)
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("500 must error, got %v", err)
	}
}

func TestDownloadTraversalSafe(t *testing.T) {
	// File scenario: traversal lives in the display name, not in image
	// sniffing; the name must be sanitized into the dest dir.
	_, base := newDownloadMock(t, []byte("plain file bytes"), http.StatusOK, "file")
	c := newTestClient(base, nil)
	dir := t.TempDir()

	att, err := c.Download(context.Background(), "om_msg1", Resource{Key: "img_k1", Kind: "file", Name: "../../evil/secret.png"}, dir, 1024)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if !strings.HasPrefix(filepath.Base(att.Path), idempotencyUUID("img_k1")[:12]+"-") {
		t.Fatalf("traversal name not sanitized: %q", att.Name)
	}
	if strings.Contains(att.Path, "..") {
		t.Fatalf("path escapes dest dir: %q", att.Path)
	}
	if _, err := os.Stat(att.Path); err != nil {
		t.Fatalf("file not stored: %v", err)
	}
}

func TestResourceSegmentRegexTraversal(t *testing.T) {
	for _, bad := range []string{
		"", "../x", "a/b", "a\\b", "..", "k with space", "k;rm", "key?key",
		"key#frag", "k%2F", strings.Repeat("k", 129), "键",
	} {
		if validResourceSegment(bad) {
			t.Errorf("resource segment %q must be rejected", bad)
		}
	}
	for _, ok := range []string{"k", "img_k-9", "AbC_123-456", strings.Repeat("k", 128)} {
		if !validResourceSegment(ok) {
			t.Errorf("resource segment %q must be accepted", ok)
		}
	}
	// Safe message ids and keys can never form traversal URL segments.
	if _, err := cDownloadTraversalProbe(t, "../img"); err == nil {
		t.Fatal("traversal resource key must error before any request")
	}
}

func cDownloadTraversalProbe(t *testing.T, key string) (Attachment, error) {
	t.Helper()
	_, base := newDownloadMock(t, nil, http.StatusOK, "file")
	c := newTestClient(base, nil)
	return c.Download(context.Background(), "om_msg1", Resource{Key: key, Kind: "file"}, t.TempDir(), 1024)
}

func TestDownloadInvalidArgs(t *testing.T) {
	_, base := newDownloadMock(t, tinyPNG, http.StatusOK, "image")
	c := newTestClient(base, nil)
	dir := t.TempDir()
	if _, err := c.Download(context.Background(), "", Resource{Key: "k", Kind: "image"}, dir, 10); err == nil {
		t.Fatal("empty message id must error")
	}
	if _, err := c.Download(context.Background(), "om", Resource{Key: "", Kind: "image"}, dir, 10); err == nil {
		t.Fatal("empty key must error")
	}
	if _, err := c.Download(context.Background(), "om", Resource{Key: "k", Kind: "audio"}, dir, 10); err == nil {
		t.Fatal("unsupported kind must error")
	}
	if _, err := c.Download(context.Background(), "om", Resource{Key: "k", Kind: "image"}, dir, 0); err == nil {
		t.Fatal("non-positive maxBytes must error")
	}
}

// boundedSingleLine asserts the failure-path UX invariant shared by all
// token diagnostics: bounded, single-line, and free of URLs/hosts/tokens.
func boundedSingleLine(t *testing.T, err error) {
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
	for _, leak := range []string{"127.0.0.1", "http://", "app_secret", "t-mock-token", "tenant_access_token", "/open-apis"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("error leaks %q: %q", leak, msg)
		}
	}
}

func TestTokenFetchTypedCauses(t *testing.T) {
	// Cold token fetch over a dead server: typed "connection refused" cause
	// that stays errors.Is-inspectable through the redacted wrapper.
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"tenant_access_token":"t-typed","expire":7200}`)
	}))
	c := newTestClient(ok.URL, nil)
	ok.Close()
	_, err := c.tokens.get(context.Background())
	boundedSingleLine(t, err)
	if err == nil || err.Error() != "feishu token: connection refused" {
		t.Fatalf("refused wording: %v", err)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("refused cause not inspectable: %v", err)
	}

	// Download passes the same typed, redacted token cause through.
	if _, dlErr := c.Download(context.Background(), "om_msg1", Resource{Key: "img_k1", Kind: "image"}, t.TempDir(), 1024); dlErr == nil || dlErr.Error() != "feishu token: connection refused" {
		t.Fatalf("download must surface the token cause unchanged, got %v", dlErr)
	}

	// Cold token fetch against a stalled endpoint with a client-level
	// timeout: shared concise "timeout" category, no raw dial detail.
	rel := make(chan struct{})
	stall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-rel:
		case <-r.Context().Done():
		}
	}))
	c2 := newTestClient(stall.URL, &http.Client{Timeout: 100 * time.Millisecond})
	t.Cleanup(stall.Close)
	t.Cleanup(func() { close(rel) }) // LIFO: releases the handler BEFORE Close waits
	_, err = c2.tokens.get(context.Background())
	boundedSingleLine(t, err)
	if err == nil || err.Error() != "feishu token: timeout" {
		t.Fatalf("timeout wording: %v", err)
	}

	// Non-2xx token rejections keep both the HTTP status and the unknown
	// semantic code (internal wording; no decodable envelope was served).
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	c3 := newTestClient(bad.URL, nil)
	_, err = c3.tokens.get(context.Background())
	boundedSingleLine(t, err)
	if err == nil || err.Error() != "feishu token: rejected status=500 code=unknown" {
		t.Fatalf("status wording: %v", err)
	}

	// Explicit nonzero semantic code rides with the HTTP status.
	coded := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":230001,"msg":"bad app_id"}`)
	}))
	defer coded.Close()
	c4 := newTestClient(coded.URL, nil)
	_, err = c4.tokens.get(context.Background())
	boundedSingleLine(t, err)
	if err == nil || err.Error() != "feishu token: rejected status=200 code=230001" {
		t.Fatalf("code wording: %v", err)
	}
}

// newTokenMock serves only the token endpoint with a caller-controlled
// response; hits counts token endpoint requests so tests can prove failed
// exchanges are never cached.
func newTokenMock(t *testing.T, write func(w http.ResponseWriter), hits *atomic.Int64) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(tokenPath, func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		write(w)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return newTestClient(srv.URL, nil)
}

func TestTokenEnvelopeDiagnostics(t *testing.T) {
	// Every token auth failure that received a response consistently
	// carries the known HTTP status and the trustworthy semantic code (or
	// "unknown") plus a short distinct reason; vendor bodies, descriptions,
	// URLs and tokens are never echoed, and no failed exchange ever caches
	// a token. A wrong-typed unrelated field must not mask a decodable
	// numeric code, while wrong-typed/truncated/oversized bodies never
	// yield a guessed one.
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"non-2xx-with-code", 403, `{"code":10003,"msg":"invalid app credentials"}`, "rejected status=403 code=10003"},
		{"non-2xx-absent-code", 403, `{"msg":"forbidden"}`, "rejected status=403 code=unknown"},
		{"non-2xx-garbage", 503, "<html>busy</html>", "rejected status=503 code=unknown"},
		{"non-2xx-wrong-code-type", 502, `{"code":"10003"}`, "rejected status=502 code=unknown"},
		{"non-2xx-wrong-expire-with-code", 403, `{"code":10003,"expire":"soon"}`, "rejected status=403 code=10003"},
		{"non-2xx-explicit-zero-code", 503, `{"code":0,"msg":"unavailable"}`, "rejected status=503 code=0"},
		{"2xx-nonzero-code", 200, `{"code":230001,"msg":"bad app_id"}`, "rejected status=200 code=230001"},
		{"2xx-nonzero-code-wrong-expire", 200, `{"code":230001,"expire":"soon"}`, "rejected status=200 code=230001"},
		{"2xx-absent-code", 200, `{"msg":"missing application result"}`, "malformed status=200 code=unknown"},
		{"2xx-garbage", 200, "<html>not json</html>", "malformed status=200 code=unknown"},
		{"2xx-wrong-code-type", 200, `{"code":"zero"}`, "malformed status=200 code=unknown"},
		{"2xx-zero-code-wrong-expire", 200, `{"code":0,"expire":"soon"}`, "malformed status=200 code=0"},
		{"2xx-zero-code-wrong-token-type", 200, `{"code":0,"tenant_access_token":123,"expire":7200}`, "malformed status=200 code=0"},
		{"2xx-zero-code-missing-token", 200, `{"code":0,"msg":"ok","expire":7200}`, "missing access token status=200 code=0"},
		{"2xx-oversized", 200, `{"code":0,"tenant_access_token":"t","msg":"` + strings.Repeat("a", maxTokenAckBytes) + `"}`, "oversize status=200 code=unknown"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			c := newTokenMock(t, func(w http.ResponseWriter) {
				respondJSON(w, tc.status, tc.body)
			}, nil)
			_, err := c.tokens.get(context.Background())
			boundedSingleLine(t, err)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q missing %q", err, tc.want)
			}
			for _, leak := range []string{"invalid app credentials", "bad app_id", "forbidden", "missing application result", strings.Repeat("a", 64)} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("vendor/body content leaked: %q", err.Error())
				}
			}
		})
	}

	// Unknown extra fields never break a strictly valid success envelope.
	t.Run("success ignores unknown extra fields", func(t *testing.T) {
		var hits atomic.Int64
		c := newTokenMock(t, func(w http.ResponseWriter) {
			respondJSON(w, 200, `{"code":0,"tenant_access_token":"t-extra","expire":7200,"msg":"ok","data":{"x":1}}`)
		}, &hits)
		if _, err := c.tokens.get(context.Background()); err != nil {
			t.Fatalf("valid envelope with extra fields must succeed: %v", err)
		}
		if _, err := c.tokens.get(context.Background()); err != nil {
			t.Fatalf("cached second get: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("success must cache the token, endpoint hits=%d", hits.Load())
		}
	})

	t.Run("truncated-200-body is a typed read failure", func(t *testing.T) {
		var hits atomic.Int64
		c := newTokenMock(t, func(w http.ResponseWriter) {
			// Declare more body bytes than delivered: the client body read
			// fails while the known HTTP status survives.
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"code":`)
		}, &hits)
		_, err := c.tokens.get(context.Background())
		boundedSingleLine(t, err)
		for _, want := range []string{"read failed", "status=200", "connection closed"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err.Error(), want)
			}
		}
		var te *transportError
		if !errors.As(err, &te) || te.status != http.StatusOK {
			t.Fatalf("typed status lost on read failure: %v", err)
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("read failure cause not inspectable: %v", err)
		}
		// A failed exchange must not cache anything: the retry refetches.
		if _, err2 := c.tokens.get(context.Background()); err2 == nil {
			t.Fatal("second get must fail too")
		}
		if hits.Load() != 2 {
			t.Fatalf("failed token must not be cached, endpoint hits=%d", hits.Load())
		}
	})

	// Download surfaces the same redacted token diagnostics unchanged.
	t.Run("download passthrough", func(t *testing.T) {
		c := newTokenMock(t, func(w http.ResponseWriter) {
			respondJSON(w, 403, `{"code":10003,"msg":"invalid app credentials"}`)
		}, nil)
		if _, dlErr := c.Download(context.Background(), "om_msg1", Resource{Key: "k1", Kind: "image"}, t.TempDir(), 1024); dlErr == nil || !strings.Contains(dlErr.Error(), "rejected status=403 code=10003") {
			t.Fatalf("download must surface token diagnostics unchanged, got %v", dlErr)
		}
	})
}

func TestTokenCacheReuse(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != tokenPath {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"tenant_access_token":"t-x","expire":7200}`)
	}))
	t.Cleanup(srv.Close)
	c := newTestClient(srv.URL, nil)
	for i := 0; i < 3; i++ {
		if _, err := c.tokens.get(context.Background()); err != nil {
			t.Fatalf("token get: %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("token should be cached, endpoint hit %d times", calls.Load())
	}
}

// TestTokenCacheInvalidateIf pins the conditional invalidation contract:
// only the exact credential that was used and explicitly refused is evicted;
// a newer refresh survives and an empty used token is a no-op.
func TestTokenCacheInvalidateIf(t *testing.T) {
	tc := newTokenCache("cli_a", "sec", "https://example.invalid", nil)
	current := func() string {
		tc.mu.Lock()
		defer tc.mu.Unlock()
		return tc.token
	}
	warm := func(tok string) {
		tc.mu.Lock()
		defer tc.mu.Unlock()
		tc.token, tc.expireAt = tok, time.Now().Add(time.Hour)
	}
	warm("t-a")
	tc.invalidateIf("t-b") // a newer refresh must never be evicted
	if got := current(); got != "t-a" {
		t.Fatalf("unrelated invalidation changed cache: %q", got)
	}
	tc.invalidateIf("t-a")
	if got := current(); got != "" {
		t.Fatalf("matching invalidation must evict, got %q", got)
	}
	warm("t-a")
	tc.invalidateIf("") // no used credential: never clears
	if got := current(); got != "t-a" {
		t.Fatalf("empty used token must be a no-op, got %q", got)
	}
}
