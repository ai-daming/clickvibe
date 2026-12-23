package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// platformVerifyTestJob builds the Job the Team would hold for issue 689.
func platformVerifyTestJob(claim, digest string) p.Job {
	return p.Job{
		Claim:   claim,
		Project: p.Project{Name: "proj"},
		Issue:   p.Issue{ID: "689"},
		Digest:  digest,
	}
}

func platformVerifySyntheticBinding(t *testing.T, issue, session string) p.PlatformVerifyBinding {
	t.Helper()
	ref, err := p.ProgressRef(issue)
	if err != nil {
		t.Fatal(err)
	}
	binding := p.PlatformVerifyBinding{
		Project:         "proj",
		Issue:           issue,
		OriginSession:   session,
		Head:            strings.Repeat("a", 40),
		Base:            strings.Repeat("b", 40),
		Digest:          "digest-one",
		ProgressRef:     ref,
		ProgressVersion: strings.Repeat("c", 40),
	}
	if err := binding.Validate(); err != nil {
		t.Fatalf("synthetic binding invalid: %v", err)
	}
	return binding
}

func platformVerifyTestRequest(t *testing.T, binding p.PlatformVerifyBinding, requestID string) p.PlatformVerifyRequest {
	t.Helper()
	req := p.PlatformVerifyRequest{
		RequestID: requestID,
		Binding:   binding,
		Target:    p.PlatformTarget{HostOS: "darwin"},
		Scope:     "macOS acceptance commands",
		Commands: []p.PlatformVerifyCommand{
			{Name: "build", Argv: []string{"go", "build", "./..."}},
			{Name: "vet", Argv: []string{"go", "vet", "./..."}},
		},
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("test request invalid: %v", err)
	}
	return req
}

func platformVerifyPendingStatus(t *testing.T, req p.PlatformVerifyRequest) p.PlatformVerifyStatus {
	t.Helper()
	status := p.PlatformVerifyStatus{
		Request:    req,
		State:      p.PlatformVerifyPending,
		Deadline:   time.Now().Add(req.WaitDuration()),
		Applicable: true,
		UpdatedAt:  time.Now(),
	}
	if err := status.Validate(); err != nil {
		t.Fatalf("test status invalid: %v", err)
	}
	return status
}

// TestPlatformVerifyBindingMatchesConfirmedUploadedProgress pins the binding
// to the progress version the Server actually confirmed, never to the in
// flight or requested one.
func TestPlatformVerifyBindingMatchesConfirmedUploadedProgress(t *testing.T) {
	token := "platform-verify-token"
	claim := strings.Repeat("ef", 24)
	repo, base, source, candidate := newProgressHistory(t)
	f := newProgressFixture(t, repo, token, claim, base)
	local := cloneClaimRepo(t, repo)
	c := NewClient(f.srv.URL, token, claim, t.TempDir())
	c.initProgress(platformVerifyTestJob(claim, "digest-one"))
	meta := progressMeta(candidate, base, source, "digest-one")
	if err := c.SaveProgress(t.Context(), local, meta, ""); err != nil {
		t.Fatalf("SaveProgress: %v", err)
	}
	uploads := f.uploadsSnapshot()
	if len(uploads) != 1 {
		t.Fatalf("uploads = %d, want 1", len(uploads))
	}
	ref, err := p.ProgressRef("689")
	if err != nil {
		t.Fatal(err)
	}
	confirmed := uploads[0].Progress

	binding, err := c.PlatformVerifyBinding(t.Context(), platformVerifyTestJob(claim, "digest-one"), candidate, base)
	if err != nil {
		t.Fatalf("PlatformVerifyBinding: %v", err)
	}
	if binding.Head != candidate || binding.Base != base || binding.Digest != "digest-one" {
		t.Fatalf("binding = %+v", binding)
	}
	if binding.Project != "proj" || binding.Issue != "689" {
		t.Fatalf("binding project/issue = %+v", binding)
	}
	if binding.ProgressRef != ref || binding.ProgressVersion != confirmed.Version {
		t.Fatalf("binding progress = ref %s version %s, want confirmed %s at %s", binding.ProgressRef, binding.ProgressVersion, confirmed.Version, ref)
	}
	if binding.OriginSession != p.RunSession(claim) {
		t.Fatalf("binding session = %s, want RunSession(claim)", binding.OriginSession)
	}
	if strings.Contains(binding.OriginSession, claim) {
		t.Fatalf("binding leaks the origin claim: %+v", binding)
	}
	if err := binding.Validate(); err != nil {
		t.Fatalf("binding invalid: %v", err)
	}

	// A later in-flight save must not change the binding until the Server
	// confirms it: no further uploads happened, so the binding stays at the
	// first confirmed version even though the client advanced its expected
	// CAS value.
	binding2, err := c.PlatformVerifyBinding(t.Context(), platformVerifyTestJob(claim, "digest-one"), candidate, base)
	if err != nil || binding2 != binding {
		t.Fatalf("second binding = %+v err %v, want identical", binding2, err)
	}
}

// TestPlatformVerifyBindingWaitsForAsyncSave proves the async save window is
// a bounded wait, not a failure, and that an unmatchable expectation fails
// with a diagnostic that names the facts instead of blocking or guessing.
func TestPlatformVerifyBindingWaitsForAsyncSave(t *testing.T) {
	token := "platform-verify-token"
	claim := strings.Repeat("ab", 24)
	repo, base, source, candidate := newProgressHistory(t)
	f := newProgressFixture(t, repo, token, claim, base)
	local := cloneClaimRepo(t, repo)
	c := NewClient(f.srv.URL, token, claim, t.TempDir())
	c.initProgress(platformVerifyTestJob(claim, "digest-one"))

	const saveDelay = 400 * time.Millisecond
	var once sync.Once
	f.onUpload = func(f *progressFixture, up p.ProgressUpload, bundle []byte) (int, string, bool) {
		once.Do(func() { time.Sleep(saveDelay) })
		status, body := f.apply(up, bundle)
		return status, body, false
	}
	meta := progressMeta(candidate, base, source, "digest-one")
	go func() {
		if err := c.SaveProgress(t.Context(), local, meta, ""); err != nil {
			t.Errorf("SaveProgress: %v", err)
		}
	}()

	// The binding is requested while the save is still unconfirmed.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	binding, err := c.PlatformVerifyBinding(ctx, platformVerifyTestJob(claim, "digest-one"), candidate, base)
	if err != nil {
		t.Fatalf("PlatformVerifyBinding during async save: %v", err)
	}
	uploads := f.uploadsSnapshot()
	if len(uploads) != 1 || binding.ProgressVersion != uploads[0].Progress.Version {
		t.Fatalf("binding version %s not the confirmed upload %+v", binding.ProgressVersion, uploads)
	}

	// An expectation nothing will ever confirm returns a bounded, factual
	// error instead of reporting a pass or waiting forever.
	missing := strings.Repeat("9", 40)
	start := time.Now()
	shortCtx, shortCancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	_, err = c.PlatformVerifyBinding(shortCtx, platformVerifyTestJob(claim, "digest-one"), missing, base)
	shortCancel()
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("mismatched head error = %v, want bounded deadline error", err)
	}
	if !strings.Contains(err.Error(), missing) || !strings.Contains(err.Error(), "base") {
		t.Fatalf("error must name the expected head and base: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("bounded wait took %s", elapsed)
	}
}

// TestPlatformVerifyBindingImmediateFailures covers the cases that can never
// match: an unconfigured claim, a different requirement version and invalid
// expectations. None of them may wait out the context.
func TestPlatformVerifyBindingImmediateFailures(t *testing.T) {
	token := "platform-verify-token"
	claim := strings.Repeat("cd", 24)
	repo, base, source, candidate := newProgressHistory(t)
	f := newProgressFixture(t, repo, token, claim, base)
	local := cloneClaimRepo(t, repo)

	unconfigured := NewClient(f.srv.URL, token, claim, t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	_, err := unconfigured.PlatformVerifyBinding(ctx, platformVerifyTestJob(claim, "digest-one"), candidate, base)
	cancel()
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("unconfigured claim error = %v", err)
	}

	c := NewClient(f.srv.URL, token, claim, t.TempDir())
	c.initProgress(platformVerifyTestJob(claim, "digest-one"))
	if err := c.SaveProgress(t.Context(), local, progressMeta(candidate, base, source, "digest-one"), ""); err != nil {
		t.Fatalf("SaveProgress: %v", err)
	}

	ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	// A different requirement version never satisfies this Job's binding.
	_, err = c.PlatformVerifyBinding(ctx, platformVerifyTestJob(claim, "other-digest"), candidate, base)
	if err == nil || !strings.Contains(err.Error(), "requirement version") {
		t.Fatalf("digest mismatch error = %v", err)
	}
	// Invalid expectations are rejected without any server round trip.
	_, err = c.PlatformVerifyBinding(ctx, platformVerifyTestJob(claim, "digest-one"), "short", base)
	if err == nil || !strings.Contains(err.Error(), "OID") {
		t.Fatalf("invalid head error = %v", err)
	}
	if uploads := f.uploadsSnapshot(); len(uploads) != 1 {
		t.Fatalf("failure paths must not upload: %d uploads", len(uploads))
	}
}

// platformVerifyRoutes records the wire the fixture saw.
type platformVerifyRoutes struct {
	mu       sync.Mutex
	requests []p.PlatformVerifyRequest
	queries  []p.PlatformVerifyQuery
	failNext int // hijack-and-drop this many request POSTs (unknown outcome)
}

func (pv *platformVerifyRoutes) newServer(t *testing.T, token, claim string, status p.PlatformVerifyStatus) *httptest.Server {
	srv := httptest.NewServer(pv.routes(t, token, claim, status))
	t.Cleanup(srv.Close)
	return srv
}

func (pv *platformVerifyRoutes) routes(t *testing.T, token, claim string, status p.PlatformVerifyStatus) http.Handler {
	mux := http.NewServeMux()
	checkAuth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-ClickVibe-Claim") != claim {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux.HandleFunc("/api/v1/exec/platform-verify/request", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var req p.PlatformVerifyRequest
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		pv.mu.Lock()
		pv.requests = append(pv.requests, req)
		fail := pv.failNext > 0
		if fail {
			pv.failNext--
		}
		pv.mu.Unlock()
		if fail {
			// Drop the connection after the body was read: the client cannot
			// know whether the Server applied the request.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("cannot hijack")
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Fatal(err)
			}
			conn.Close()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(status)
	})
	mux.HandleFunc("/api/v1/exec/platform-verify/query", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var q p.PlatformVerifyQuery
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&q); err != nil {
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		pv.mu.Lock()
		pv.queries = append(pv.queries, q)
		pv.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(status)
	})
	return mux
}

func (pv *platformVerifyRoutes) counts() (int, int) {
	pv.mu.Lock()
	defer pv.mu.Unlock()
	return len(pv.requests), len(pv.queries)
}

// TestRequestPlatformVerifyUnknownResultQueriesFirst proves an ambiguous
// request write is reconciled by querying under the idempotent RequestID,
// and that a definitive answer is returned without a query.
func TestRequestPlatformVerifyUnknownResultQueriesFirst(t *testing.T) {
	token := "platform-verify-token"
	claim := strings.Repeat("12", 24)
	binding := platformVerifySyntheticBinding(t, "689", p.RunSession(claim))
	req := platformVerifyTestRequest(t, binding, "req-1")
	status := platformVerifyPendingStatus(t, req)

	newRoutes := func() (*platformVerifyRoutes, *httptest.Server) {
		pv := &platformVerifyRoutes{}
		return pv, pv.newServer(t, token, claim, status)
	}

	t.Run("definitive answer returns without query", func(t *testing.T) {
		pv, srv := newRoutes()
		c := NewClient(srv.URL, token, claim, t.TempDir())
		got, err := c.RequestPlatformVerify(t.Context(), req)
		if err != nil {
			t.Fatalf("RequestPlatformVerify: %v", err)
		}
		if got.State != p.PlatformVerifyPending || !got.Applicable {
			t.Fatalf("status = %+v", got)
		}
		requests, queries := pv.counts()
		if requests != 1 || queries != 0 {
			t.Fatalf("requests=%d queries=%d, want 1/0", requests, queries)
		}
		if !pv.requests[0].Equal(req) {
			t.Fatalf("wire request = %+v", pv.requests[0])
		}
	})

	t.Run("unknown outcome reconciles by query", func(t *testing.T) {
		pv, srv := newRoutes()
		pv.mu.Lock()
		pv.failNext = 1
		pv.mu.Unlock()
		c := NewClient(srv.URL, token, claim, t.TempDir())
		got, err := c.RequestPlatformVerify(t.Context(), req)
		if err != nil {
			t.Fatalf("RequestPlatformVerify after unknown outcome: %v", err)
		}
		if got.Request.RequestID != "req-1" || got.State != p.PlatformVerifyPending {
			t.Fatalf("reconciled status = %+v", got)
		}
		requests, queries := pv.counts()
		if requests != 1 || queries != 1 {
			t.Fatalf("requests=%d queries=%d, want exactly one of each", requests, queries)
		}
		if pv.queries[0].RequestID != "req-1" {
			t.Fatalf("query = %+v", pv.queries[0])
		}
	})

	t.Run("invalid request never reaches the server", func(t *testing.T) {
		pv, srv := newRoutes()
		c := NewClient(srv.URL, token, claim, t.TempDir())
		bad := req
		bad.RequestID = "bad id!"
		if _, err := c.RequestPlatformVerify(t.Context(), bad); err == nil {
			t.Fatal("invalid request accepted")
		}
		if requests, _ := pv.counts(); requests != 0 {
			t.Fatalf("invalid request reached the server: %d", requests)
		}
	})
}

// TestQueryPlatformVerifyAndOldServerCompatibility covers the query read and
// the additive 404 contract: an older Server leaves the capability off via a
// typed error and never disturbs ordinary delivery.
func TestQueryPlatformVerifyAndOldServerCompatibility(t *testing.T) {
	token := "platform-verify-token"
	claim := strings.Repeat("34", 24)
	binding := platformVerifySyntheticBinding(t, "689", p.RunSession(claim))
	req := platformVerifyTestRequest(t, binding, "req-2")
	status := platformVerifyPendingStatus(t, req)
	pv := &platformVerifyRoutes{}
	srv := pv.newServer(t, token, claim, status)
	defer srv.Close()
	c := NewClient(srv.URL, token, claim, t.TempDir())

	got, err := c.QueryPlatformVerify(t.Context(), p.PlatformVerifyQuery{RequestID: "req-2"})
	if err != nil {
		t.Fatalf("QueryPlatformVerify: %v", err)
	}
	if got.State != p.PlatformVerifyPending || got.Request.RequestID != "req-2" {
		t.Fatalf("query status = %+v", got)
	}
	if _, err := c.QueryPlatformVerify(t.Context(), p.PlatformVerifyQuery{RequestID: ""}); err == nil {
		t.Fatal("empty request id accepted")
	}

	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(old.Close)
	oldClient := NewClient(old.URL, token, claim, t.TempDir())
	_, err = oldClient.RequestPlatformVerify(t.Context(), req)
	if !errors.Is(err, ErrPlatformVerifyUnsupported) {
		t.Fatalf("request on old server = %v, want ErrPlatformVerifyUnsupported", err)
	}
	_, err = oldClient.QueryPlatformVerify(t.Context(), p.PlatformVerifyQuery{RequestID: "req-2"})
	if !errors.Is(err, ErrPlatformVerifyUnsupported) {
		t.Fatalf("query on old server = %v, want ErrPlatformVerifyUnsupported", err)
	}
}
