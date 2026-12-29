package server

// #1024 final wave: the task-scoped EnvMissing receipt carries a bounded
// delivery in the Runner's production path. A proxy sits in front of the
// real Handler and makes the first result write's outcome ambiguous:
// once by applying the write and truncating its receipt (already-applied
// case), once by withholding the completion entirely (in-flight window:
// the Server may apply it at any moment). The production Execute entry
// must never replay the write in either case — a live heartbeat cannot
// prove the write was never executed — and only the already-applied case
// settles; both keep a bounded diagnostic instead of apparent success.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// receiptTruncatingProxy forwards every request to the real Handler. The
// first result POST is applied by the Handler and its receipt is then
// thrown away: the connection closes with no response.
type receiptTruncatingProxy struct {
	inner *httptest.Server

	mu      sync.Mutex
	dropped bool
	results int
}

func receiptProxy(t *testing.T, s *Server) (string, *receiptTruncatingProxy) {
	t.Helper()
	inner := httptest.NewServer(acc639Handler(t, s))
	t.Cleanup(inner.Close)
	tp := &receiptTruncatingProxy{inner: inner}
	outer := httptest.NewServer(tp)
	t.Cleanup(outer.Close)
	return outer.URL, tp
}

func (tp *receiptTruncatingProxy) resultCount() int {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	return tp.results
}

func (tp *receiptTruncatingProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v1/exec/result" {
		tp.mu.Lock()
		tp.results++
		first := !tp.dropped
		tp.dropped = true
		tp.mu.Unlock()
		if first {
			// The real Handler applies the write; only the receipt dies.
			tp.forward(r)
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
	}
	proxyPassthrough(tp.inner, w, r)
}

func (tp *receiptTruncatingProxy) forward(r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	u, err := url.Parse(tp.inner.URL + r.URL.RequestURI())
	if err != nil {
		return
	}
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header = r.Header.Clone()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
}

// receiptWithholdingProxy forwards everything except the first result
// POST, which it receives and never answers: the Runner's outcome is
// unknown while the Server may still be in flight or never receive the
// write at all — the deterministic withheld completion.
type receiptWithholdingProxy struct {
	inner *httptest.Server

	mu       sync.Mutex
	withheld bool
	results  int
	release  chan struct{} // closed at cleanup to end the withheld handler
}

func withholdingProxy(t *testing.T, s *Server) (string, *receiptWithholdingProxy) {
	t.Helper()
	inner := httptest.NewServer(acc639Handler(t, s))
	t.Cleanup(inner.Close)
	tp := &receiptWithholdingProxy{inner: inner, release: make(chan struct{})}
	outer := httptest.NewServer(tp)
	t.Cleanup(outer.Close)
	return outer.URL, tp
}

func (tp *receiptWithholdingProxy) resultCount() int {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	return tp.results
}

func (tp *receiptWithholdingProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v1/exec/result" {
		tp.mu.Lock()
		tp.results++
		first := !tp.withheld
		tp.withheld = true
		tp.mu.Unlock()
		if first {
			// The write is received but never answered and never forwarded:
			// the completion is withheld until the test releases it.
			select {
			case <-tp.release:
				http.Error(w, "withheld", http.StatusGatewayTimeout)
			case <-r.Context().Done():
			}
			return
		}
	}
	proxyPassthrough(tp.inner, w, r)
}

func proxyPassthrough(inner *httptest.Server, w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "proxy read", http.StatusBadGateway)
		return
	}
	u, err := url.Parse(inner.URL + r.URL.RequestURI())
	if err != nil {
		return
	}
	if err != nil {
		http.Error(w, "proxy url", http.StatusBadGateway)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), bytes.NewReader(body))
	if err != nil {
		http.Error(w, "proxy request", http.StatusBadGateway)
		return
	}
	req.Header = r.Header.Clone()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		http.Error(w, "proxy upstream", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func receiptGapRun(j p.Job) func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error) {
	return func(_ context.Context, _ p.Job, _ p.Models, _ string, _ p.Sink, _ ...team.RunOption) (p.Result, error) {
		return p.Result{
			Status:  "wait",
			Summary: "等待环境恢复：tmpdir 缺项",
			EnvMissing: &p.EnvMissing{
				Scope: p.EnvScopeTask, Base: j.Base, Head: j.Head,
				Stage:    p.EnvStageTmpDir,
				Cause:    "temp directory is not writable",
				Platform: p.RunnerPlatform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH},
			},
		}, nil
	}
}

// The ordinary run shape: a real claim directory with a real working
// checkout, the team run reporting the task gap, and the receipt
// truncated after the Server applied the write. The Runner's outcome is
// unknown, so the production Execute entry must report the bounded
// diagnostic — never apparent success — and never replay the settled
// write.
func TestEnvGapReceiptTruncatedOrdinaryRunReconciles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the truncating proxy's hijack semantics are exercised on POSIX")
	}
	s, _, pr, _ := setup(t, false)
	proxy, tp := receiptProxy(t, s)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	const token = "exec-secret"
	cl := node.NewClient(proxy, token, "", t.TempDir())
	j, err := cl.Claim(ctx, p.ClaimWork, true)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %v %+v", err, j)
	}
	cfg := node.Config{Server: proxy, Runtime: t.TempDir(), Models: p.Models{TimeoutSeconds: 20}}
	if err := node.Execute(ctx, cfg, token, j, receiptGapRun(j)); err == nil {
		t.Fatal("a lost receipt must never return apparent success")
	}
	if got := tp.resultCount(); got != 1 {
		t.Fatalf("a write the Server settled must never be replayed, got %d result posts", got)
	}
	d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "env" || d.Wait.Count != 1 {
		t.Fatalf("the gap must settle on the environment backoff: %+v", d.Wait)
	}
	if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key != "" {
		t.Fatalf("the claim must be released, got %q", key)
	}
}

// The clientless shape: the runtime root itself refuses a write, so no
// claim directory ever exists; the truncated receipt still travels the
// production Execute entry under the same no-replay rule.
func TestEnvGapReceiptTruncatedClientlessTmpDirReconciles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission-bit refusal not reproducible on this platform")
	}
	s, _, pr, _ := setup(t, false)
	proxy, tp := receiptProxy(t, s)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	const token = "exec-secret"
	cl := node.NewClient(proxy, token, "", t.TempDir())
	j, err := cl.Claim(ctx, p.ClaimWork, true)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %v %+v", err, j)
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	cfg := node.Config{Server: proxy, Runtime: root, Models: p.Models{TimeoutSeconds: 20}}
	if err := node.Execute(ctx, cfg, token, j, func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error) {
		t.Fatal("a tmpdir gap must stop before the team starts")
		return p.Result{}, nil
	}); err == nil {
		t.Fatal("a lost clientless receipt must never return apparent success")
	}
	if got := tp.resultCount(); got != 1 {
		t.Fatalf("a write the Server settled must never be replayed, got %d result posts", got)
	}
	d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "env" || d.Wait.Count != 1 {
		t.Fatalf("the gap must settle on the environment backoff: %+v", d.Wait)
	}
	if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key != "" {
		t.Fatalf("the claim must be released, got %q", key)
	}
}

// The in-flight window: the first result POST is received but its
// completion is withheld, so the Runner's outcome stays unknown while
// the Server may or may not apply the write. The production Execute
// entry must stay bounded, never replay the write, and leave nothing
// settled — the lease stays live for the ordinary expiry path, and the
// gap re-proves itself on the issue's next claim.
func TestEnvGapReceiptWithheldCompletionLeavesNothingSettled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the withholding proxy's hang semantics are exercised on POSIX")
	}
	s, _, pr, _ := setup(t, false)
	proxy, tp := withholdingProxy(t, s)
	// Registered after the proxies' cleanups, so this runs first: the held
	// result handler must end before httptest.Server.Close waits on it.
	t.Cleanup(func() { close(tp.release) })
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	const token = "exec-secret"
	cl := node.NewClient(proxy, token, "", t.TempDir())
	j, err := cl.Claim(ctx, p.ClaimWork, true)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %v %+v", err, j)
	}
	cfg := node.Config{Server: proxy, Runtime: t.TempDir(), Models: p.Models{TimeoutSeconds: 20}}
	if err := node.Execute(ctx, cfg, token, j, receiptGapRun(j)); err == nil {
		t.Fatal("a withheld completion must never return apparent success")
	}
	if got := tp.resultCount(); got != 1 {
		t.Fatalf("a write whose completion is withheld must never be replayed, got %d result posts", got)
	}
	d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	if d.Wait != nil {
		t.Fatalf("nothing may settle while the completion is withheld: %+v", d.Wait)
	}
	if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key == "" {
		t.Fatal("an unsettled delivery must leave the lease live, not released")
	}
}
