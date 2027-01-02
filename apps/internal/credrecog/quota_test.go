package credrecog

// Issue #1195: the shared BigModel quota collection tests. Every HTTP test
// runs a real loopback HTTP service; the test transport changes only the
// connection destination, keeping the request's fixed vendor URL and Host
// header intact so the collector's original target is verified at the
// receiving end. Fixture bodies are redacted public samples plus the
// documented response variants; no real credential is ever used.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	fixtureKeyA = "fixture-key-alpha-0001"
	fixtureKeyB = "fixture-key-beta-0002"
)

// loopbackQuotaServer is a real local HTTP service standing in for the
// fixed vendor endpoint; the destinationRewriteTransport is the only thing
// that moves the connection there.
type loopbackQuotaServer struct {
	mu       sync.Mutex
	status   int
	body     string
	redirect string
	delay    time.Duration
	handler  func(w http.ResponseWriter, r *http.Request) bool

	srv      *httptest.Server
	request  *http.Request // latest request as the collector formed it
	auths    []string      // Authorization header per received call, in order
	received int
}

func newLoopbackQuotaServer(t *testing.T) (*loopbackQuotaServer, http.RoundTripper) {
	t.Helper()
	l := &loopbackQuotaServer{status: http.StatusOK}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/monitor/usage/quota/limit", func(w http.ResponseWriter, r *http.Request) {
		l.countCall(r.Header.Get("Authorization"))
		l.mu.Lock()
		status, body, redirect, delay, custom := l.status, l.body, l.redirect, l.delay, l.handler
		l.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		if custom != nil && custom(w, r) {
			return
		}
		if redirect != "" {
			w.Header().Set("Location", redirect)
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	l.srv = httptest.NewServer(mux)
	t.Cleanup(l.srv.Close)
	l.request = nil
	return l, &destinationRewriteTransport{dest: l.srv.URL, server: l}
}

// countCall records one real call that reached the loopback service.
func (l *loopbackQuotaServer) countCall(auth string) {
	l.mu.Lock()
	l.received++
	l.auths = append(l.auths, auth)
	l.mu.Unlock()
}

func (l *loopbackQuotaServer) latestRequestCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.received
}

func (l *loopbackQuotaServer) requestAuths() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.auths...)
}

// destinationRewriteTransport changes only the connection destination of
// the collector's request: the request keeps its fixed vendor URL, Host
// header and headers, and the latest formed request is recorded so the
// test can assert the original target the application logic chose.
type destinationRewriteTransport struct {
	dest   string
	server *loopbackQuotaServer
	base   http.RoundTripper
}

func (t *destinationRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	formed := req.Clone(req.Context())
	if formed.Host == "" {
		formed.Host = req.URL.Host
	}
	t.server.mu.Lock()
	t.server.request = formed
	t.server.mu.Unlock()
	u := *req.URL
	du, err := url.Parse(t.dest)
	if err != nil {
		return nil, err
	}
	u.Scheme = du.Scheme
	u.Host = du.Host
	directed := req.Clone(req.Context())
	directed.URL = &u
	directed.Host = req.Host // keep the original Host header: only the connection moves
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(directed)
}

func (l *loopbackQuotaServer) setBody(status int, body string) {
	l.mu.Lock()
	l.status, l.body = status, body
	l.mu.Unlock()
}

func (l *loopbackQuotaServer) latestRequest(t *testing.T) *http.Request {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.request == nil {
		t.Fatal("no request reached the loopback service")
	}
	return l.request
}

// quotaTestCredential builds a collection input whose credential ID passes
// the protocol's ID shape: it is derived from the fixed test key exactly
// like the report's own IDs.
var quotaTestDeriveKey = []byte(strings.Repeat("K", 32))

func quotaTestCredential(label, material string, svc protocol.ServiceIdentity) QuotaCredential {
	id, err := protocol.DeriveCredentialID(quotaTestDeriveKey, svc, protocol.CredentialSubjectAPIKey, label+"/"+material)
	if err != nil {
		panic(err)
	}
	return QuotaCredential{ID: id, Material: material, Service: svc}
}

func piBuiltinBigModel() protocol.ServiceIdentity {
	return protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: BigModelPiBuiltinProvider}
}

func claudeBigModel() protocol.ServiceIdentity {
	return protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: BigModelAnthropicURL}
}

func piCustomBigModel() protocol.ServiceIdentity {
	return protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "zhipu", BaseURL: BigModelCodingBaseURL}
}

func TestBigModelQuotaSourceMatching(t *testing.T) {
	cases := []struct {
		name string
		svc  protocol.ServiceIdentity
		want bool
	}{
		{"pi builtin domestic coding plan", piBuiltinBigModel(), true},
		{"pi custom confirmed coding URL", piCustomBigModel(), true},
		{"claude confirmed anthropic URL", claudeBigModel(), true},
		{"trailing slash on confirmed URL", protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: BigModelAnthropicURL + "/"}, true},
		{"pi builtin international zai", protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "zai"}, false},
		{"pi builtin anthropic", protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "anthropic"}, false},
		{"pi builtin openai", protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "openai"}, false},
		{"international zai coding URL", protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "zhipu", BaseURL: "https://api.z.ai/api/coding/paas/v4"}, false},
		{"non-coding bigmodel path", protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "zhipu", BaseURL: "https://open.bigmodel.cn/api/paas/v4"}, false},
		{"bigmodel host only", protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "zhipu", BaseURL: "https://open.bigmodel.cn"}, false},
		{"http downgrade", protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "zhipu", BaseURL: "http://open.bigmodel.cn/api/coding/paas/v4"}, false},
		{"lookalike host", protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "zhipu", BaseURL: "https://open.bigmodel.cn.evil.example/api/coding/paas/v4"}, false},
		{"builtin without name", protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin}, false},
		{"empty identity", protocol.ServiceIdentity{}, false},
	}
	for _, tc := range cases {
		if got := BigModelQuotaSource(tc.svc); got != tc.want {
			t.Errorf("%s: BigModelQuotaSource = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestQuotaSinkDeduplicatesByID(t *testing.T) {
	key := []byte(strings.Repeat("K", 32))
	sink := NewQuotaSink()
	ev := Evidence{State: protocol.CredentialStateIdentified, Service: piBuiltinBigModel(), Subject: protocol.CredentialSubjectAPIKey, material: fixtureKeyA}
	sink.Add(ev, key)
	sink.Add(ev, key)
	other := ev
	other.material = fixtureKeyB
	sink.Add(other, key)
	unknown := Evidence{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnrecognized, material: "ghost"}
	sink.Add(unknown, key)
	creds := sink.Credentials()
	if len(creds) != 2 {
		t.Fatalf("sink = %d credentials, want 2 (deduplicated by ID)", len(creds))
	}
	if creds[0].Material != fixtureKeyA || creds[1].Material != fixtureKeyB {
		t.Fatalf("materials = %q, %q", creds[0].Material, creds[1].Material)
	}
	// The sink's IDs equal the report's derived IDs.
	ref := ev.Ref(key)
	if creds[0].ID != ref.ID {
		t.Fatalf("sink ID %q does not match the report's derived ID %q", creds[0].ID, ref.ID)
	}
}

// TestFetchQuotaRequestShape walks the real loopback service and verifies
// the exact request the collector forms: the fixed vendor URL, the raw
// Authorization value without a Bearer prefix, and a plain GET.
func TestFetchQuotaRequestShape(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.setBody(http.StatusOK, `{"success":true,"code":200,"data":{"level":"pro","limits":[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":42}]}}`)

	snap, reason, err := fetchQuota(context.Background(), transport, fixtureKeyA, time.Now())
	if err != nil {
		t.Fatalf("fetchQuota failed: %v", err)
	}
	if reason != "" || snap.Tier != protocol.CredentialQuotaTierPro || len(snap.Windows) != 1 {
		t.Fatalf("snapshot = %+v, reason %q", snap, reason)
	}
	req := l.latestRequest(t)
	if got := req.URL.String(); got != BigModelQuotaURL {
		t.Fatalf("request URL = %q, want the fixed vendor URL %q", got, BigModelQuotaURL)
	}
	if req.Host != "open.bigmodel.cn" {
		t.Fatalf("request host = %q, want open.bigmodel.cn", req.Host)
	}
	if req.Method != http.MethodGet {
		t.Fatalf("method = %q, want GET", req.Method)
	}
	if auth := req.Header.Get("Authorization"); auth != fixtureKeyA {
		t.Fatalf("authorization = %q, want the raw key without a Bearer prefix", auth)
	}
	if req.Header.Get("X-ClickVibe-Runner-ID") != "" {
		t.Fatal("node identity headers must not ride the provider call")
	}
}

func TestFetchQuotaParsesDocumentedShapes(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name     string
		body     string
		tier     string
		windows  map[string]bool // expected kinds
		week     *float64        // weekly ratio expectation, when present
		weekZero bool            // weekly window present with an explicit zero
	}{
		{
			name: "new plan envelope with both credit windows",
			body: `{"success":true,"code":200,"msg":"ok","data":{"level":"pro","limits":[` +
				`{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":42,"nextResetTime":` + fmt.Sprint(now.Add(2*time.Hour).UnixMilli()) + `},` +
				`{"type":"CREDIT_LIMIT","unit":6,"number":1,"percentage":31,"nextResetTime":` + fmt.Sprint(now.Add(72*time.Hour).UnixMilli()) + `}]}}`,
			tier:    "pro",
			windows: map[string]bool{"five-hour": true, "weekly": true},
			week:    ptrF(0.31),
		},
		{
			name: "old plan envelope with only the five-hour token window",
			body: `{"success":true,"code":200,"data":{"level":"lite","limits":[` +
				`{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":2,"nextResetTime":` + fmt.Sprint(now.Add(90*time.Minute).UnixMilli()) + `}]}}`,
			tier:    "lite",
			windows: map[string]bool{"five-hour": true},
		},
		{
			name: "old plan with the legacy MCP monthly window",
			body: `{"success":true,"code":200,"data":{"level":"max","limits":[` +
				`{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":10},` +
				`{"type":"TIME_LIMIT","unit":5,"number":1,"percentage":7,"nextResetTime":` + fmt.Sprint(now.Add(30*24*time.Hour).UnixMilli()) + `}]}}`,
			tier:    "max",
			windows: map[string]bool{"five-hour": true, "mcp-monthly": true},
		},
		{
			name: "bare limits array without an envelope or a tier",
			body: `[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":55},` +
				`{"type":"CREDIT_LIMIT","unit":6,"number":1,"percentage":0}]`,
			windows:  map[string]bool{"five-hour": true, "weekly": true},
			week:     ptrF(0),
			weekZero: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, transport := newLoopbackQuotaServer(t)
			l.setBody(http.StatusOK, tc.body)
			snap, reason, err := fetchQuota(context.Background(), transport, fixtureKeyA, now)
			if err != nil {
				t.Fatalf("fetchQuota failed: %v", err)
			}
			if reason != "" {
				t.Fatalf("unexpected failure reason %q", reason)
			}
			if snap.Tier != tc.tier {
				t.Fatalf("tier = %q, want %q", snap.Tier, tc.tier)
			}
			if len(snap.Windows) != len(tc.windows) {
				t.Fatalf("windows = %+v, want kinds %v", snap.Windows, tc.windows)
			}
			for _, w := range snap.Windows {
				if !tc.windows[w.Kind] {
					t.Fatalf("unexpected window kind %q", w.Kind)
				}
				if w.Kind == protocol.CredentialQuotaWindowWeekly && tc.week != nil && (w.UsedRatio == nil || *w.UsedRatio != *tc.week) {
					t.Fatalf("weekly ratio = %v, want %v", w.UsedRatio, *tc.week)
				}
				if w.UsedRatio != nil && (*w.UsedRatio < 0 || *w.UsedRatio > 1) {
					t.Fatalf("window %q ratio %v out of range", w.Kind, *w.UsedRatio)
				}
			}
			if err := snap.Validate(); err != nil {
				t.Fatalf("snapshot invalid: %v", err)
			}
			if !snap.ObservedAt.Equal(now) {
				t.Fatalf("observed_at = %v, want the attempt time %v", snap.ObservedAt, now)
			}
		})
	}
}

func TestFetchQuotaKeepsMissingFieldsAbsent(t *testing.T) {
	now := time.Now()
	l, transport := newLoopbackQuotaServer(t)
	l.setBody(http.StatusOK, `[{"type":"CREDIT_LIMIT","unit":3,"number":5,"nextResetTime":`+fmt.Sprint(now.Add(90*time.Minute).UnixMilli())+`},`+
		`{"type":"CREDIT_LIMIT","unit":6,"number":1,"percentage":null,"nextResetTime":`+fmt.Sprint(now.Add(72*time.Hour).UnixMilli())+`},`+
		`{"type":"TIME_LIMIT","unit":5,"number":1,"percentage":null}]`)
	snap, reason, err := fetchQuota(context.Background(), transport, fixtureKeyA, now)
	if err != nil {
		t.Fatalf("fetchQuota failed: %v", err)
	}
	if reason != "" {
		t.Fatalf("unexpected reason %q", reason)
	}
	if len(snap.Windows) != 2 {
		t.Fatalf("windows = %+v, want the two windows with at least one fact each", snap.Windows)
	}
	for _, w := range snap.Windows {
		switch w.Kind {
		case protocol.CredentialQuotaWindowFiveHour:
			if w.UsedRatio != nil {
				t.Fatalf("five-hour ratio = %v, want absent (missing field is never zero)", *w.UsedRatio)
			}
			if w.ResetAt == nil {
				t.Fatal("five-hour reset missing, want the reported one")
			}
		case protocol.CredentialQuotaWindowWeekly:
			if w.UsedRatio != nil {
				t.Fatalf("weekly ratio = %v, want absent (null stays null, never zero)", *w.UsedRatio)
			}
			if w.ResetAt == nil {
				t.Fatal("weekly reset missing, want the reported one")
			}
		default:
			t.Fatalf("unexpected window %q", w.Kind)
		}
	}
	if err := snap.Validate(); err != nil {
		t.Fatalf("snapshot invalid: %v", err)
	}
}

func TestFetchQuotaFailureClassification(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name   string
		status int
		body   string
		reason string
	}{
		{"invalid credential", http.StatusUnauthorized, `{"code":401}`, protocol.CredentialQuotaReasonDenied},
		{"forbidden", http.StatusForbidden, `{}`, protocol.CredentialQuotaReasonDenied},
		{"rate limited", http.StatusTooManyRequests, `{}`, protocol.CredentialQuotaReasonRateLimited},
		{"server error", http.StatusInternalServerError, `{}`, protocol.CredentialQuotaReasonUnexpectedResponse},
		{"http 200 business failure denied", http.StatusOK, `{"success":false,"code":401,"msg":"鉴权失败"}`, protocol.CredentialQuotaReasonDenied},
		{"http 200 business failure rate limited", http.StatusOK, `{"success":false,"code":429,"msg":"限流"}`, protocol.CredentialQuotaReasonRateLimited},
		{"http 200 business failure other", http.StatusOK, `{"success":false,"code":1002,"msg":"参数错误"}`, protocol.CredentialQuotaReasonUnexpectedResponse},
		{"missing success flag", http.StatusOK, `{"code":200,"data":{"level":"pro","limits":[]}}`, protocol.CredentialQuotaReasonUnexpectedResponse},
		{"no data", http.StatusOK, `{"success":true,"code":200,"data":null}`, protocol.CredentialQuotaReasonUnexpectedResponse},
		{"not json", http.StatusOK, `<html>under maintenance</html>`, protocol.CredentialQuotaReasonUnexpectedResponse},
		{"no readable window", http.StatusOK, `{"success":true,"code":200,"data":{"level":"pro","limits":[{"type":"CREDIT_LIMIT","unit":9,"number":9}]}}`, protocol.CredentialQuotaReasonUnexpectedResponse},
		{"empty limits", http.StatusOK, `{"success":true,"code":200,"data":{"level":"pro","limits":[]}}`, protocol.CredentialQuotaReasonUnexpectedResponse},
		{"duplicate window", http.StatusOK, `[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":1},{"type":"TOKENS_LIMIT","unit":3,"number":5,"percentage":2}]`, protocol.CredentialQuotaReasonUnexpectedResponse},
		{"impossible percentage", http.StatusOK, `[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":120}]`, protocol.CredentialQuotaReasonUnexpectedResponse},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, transport := newLoopbackQuotaServer(t)
			l.setBody(tc.status, tc.body)
			snap, reason, err := fetchQuota(context.Background(), transport, fixtureKeyA, now)
			if err == nil {
				t.Fatalf("want a failure, got snapshot %+v", snap)
			}
			if reason != tc.reason {
				t.Fatalf("reason = %q, want %q", reason, tc.reason)
			}
			// The vendor's free text never escapes the classification.
			for _, leak := range []string{"鉴权", "限流", "参数错误", "maintenance", "html"} {
				if strings.Contains(fmt.Sprintf("%v %v", err, reason), leak) {
					t.Fatalf("failure detail leaks vendor text %q", leak)
				}
			}
		})
	}
}

func TestFetchQuotaRejectsRedirects(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.mu.Lock()
	l.status = http.StatusFound
	l.redirect = "https://evil.example/api/monitor/usage/quota/limit"
	l.mu.Unlock()
	_, reason, err := fetchQuota(context.Background(), transport, fixtureKeyA, time.Now())
	if err == nil {
		t.Fatal("want a redirect to be a failed attempt")
	}
	if reason != protocol.CredentialQuotaReasonUnexpectedResponse {
		t.Fatalf("reason = %q, want unexpected-response", reason)
	}
	if strings.Contains(fmt.Sprint(err), "evil.example") {
		t.Fatalf("failure carries the redirect target: %v", err)
	}
}

func TestFetchQuotaTimeout(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.mu.Lock()
	l.delay = 2 * time.Second
	l.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, reason, err := fetchQuota(ctx, transport, fixtureKeyA, time.Now())
	if err == nil {
		t.Fatal("want a timeout failure")
	}
	if reason != protocol.CredentialQuotaReasonTimeout {
		t.Fatalf("reason = %q, want timeout", reason)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("attempt ran %v, want it bounded by the caller's context", elapsed)
	}
}

type fakeNetTimeoutError struct{}

func (fakeNetTimeoutError) Error() string   { return "read: connection timed out" }
func (fakeNetTimeoutError) Timeout() bool   { return true }
func (fakeNetTimeoutError) Temporary() bool { return true }

func TestQuotaTransportReasonClassification(t *testing.T) {
	if got := quotaTransportReason(errQuotaRedirect); got != protocol.CredentialQuotaReasonUnexpectedResponse {
		t.Fatalf("redirect classified %q", got)
	}
	if got := quotaTransportReason(fakeNetTimeoutError{}); got != protocol.CredentialQuotaReasonTimeout {
		t.Fatalf("net timeout classified %q", got)
	}
	if got := quotaTransportReason(context.DeadlineExceeded); got != protocol.CredentialQuotaReasonTimeout {
		t.Fatalf("context deadline classified %q", got)
	}
	if got := quotaTransportReason(errors.New("connection refused")); got != protocol.CredentialQuotaReasonUnexpectedResponse {
		t.Fatalf("other transport error classified %q", got)
	}
}

func TestFetchQuotaRejectsOversizedBody(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.mu.Lock()
	l.handler = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"data":{"limits":[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":`))
		pad := strings.Repeat("1", maxQuotaResponseBytes)
		_, _ = w.Write([]byte(pad))
		_, _ = w.Write([]byte(`}}]}`))
		return true
	}
	l.mu.Unlock()
	_, reason, err := fetchQuota(context.Background(), transport, fixtureKeyA, time.Now())
	if err == nil {
		t.Fatal("want an oversized body to fail")
	}
	if reason != protocol.CredentialQuotaReasonUnexpectedResponse {
		t.Fatalf("reason = %q, want unexpected-response", reason)
	}
}

// TestQuotaCollectorDeduplicationAndIsolation: one key shared by Pi and
// Claude identities is queried once and both IDs carry the same snapshot;
// a different key is always queried and reported separately.
func TestQuotaCollectorDeduplicationAndIsolation(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.setBody(http.StatusOK, `{"success":true,"code":200,"data":{"level":"pro","limits":[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":13}]}}`)

	c := NewQuotaCollector()
	c.Transport = transport
	base := time.Now()
	c.now = func() time.Time { return base }

	sameKeyOtherID := quotaTestCredential("claude-same-key", fixtureKeyA, claudeBigModel())
	otherKey := quotaTestCredential("pi-other-key", fixtureKeyB, piBuiltinBigModel())
	firstID := quotaTestCredential("pi-a", fixtureKeyA, piBuiltinBigModel())
	obs := c.Collect(context.Background(), []QuotaCredential{firstID, sameKeyOtherID, otherKey})
	if len(obs) != 3 {
		t.Fatalf("observations = %+v", obs)
	}
	if calls := l.latestRequestCount(); calls != 2 {
		t.Fatalf("provider calls = %d, want one per distinct key", calls)
	}
	byID := map[string]protocol.CredentialQuotaObservation{}
	for _, o := range obs {
		byID[o.CredentialID] = o
		if err := o.Validate(); err != nil {
			t.Fatalf("observation invalid: %v", err)
		}
	}
	a, b, other := byID[firstID.ID], byID[sameKeyOtherID.ID], byID[otherKey.ID]
	if a.State != protocol.CredentialQuotaStateFresh || b.State != protocol.CredentialQuotaStateFresh {
		t.Fatalf("states = %q, %q, want fresh", a.State, b.State)
	}
	if a.LastSuccess == nil || b.LastSuccess == nil || a.LastSuccess.Tier != "pro" || len(a.LastSuccess.Windows) != 1 {
		t.Fatalf("snapshots = %+v, %+v", a.LastSuccess, b.LastSuccess)
	}
	if a.LastSuccess.ObservedAt != b.LastSuccess.ObservedAt {
		t.Fatal("the two IDs sharing one key must carry the same observation")
	}
	if other.LastSuccess == nil || other.State != protocol.CredentialQuotaStateFresh {
		t.Fatalf("other key isolated: %+v", other)
	}
	if other.LastSuccess.ObservedAt == a.LastSuccess.ObservedAt && len(l.requestAuths()) != 2 {
		t.Fatalf("distinct keys must be queried separately")
	}
	if len(l.requestAuths()) != 2 || l.requestAuths()[0] == l.requestAuths()[1] {
		t.Fatalf("authorization values = %v, want one per distinct key", l.requestAuths())
	}
}

// TestQuotaCollectorNotProvidedAndUnknown: an identified credential with no
// confirmed BigModel source is an explicit not-provided and never queried;
// a matching credential with no history is unknown after a failed attempt.
func TestQuotaCollectorNotProvidedAndUnknown(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.setBody(http.StatusInternalServerError, `oops`)
	c := NewQuotaCollector()
	c.Transport = transport
	obs := c.Collect(context.Background(), []QuotaCredential{
		quotaTestCredential("id-untrusted", fixtureKeyA, protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "zhipu", BaseURL: "https://api.z.ai/api/coding/paas/v4"}),
		quotaTestCredential("id-bigmodel", fixtureKeyB, piBuiltinBigModel()),
	})
	if len(obs) != 2 {
		t.Fatalf("observations = %+v", obs)
	}
	if calls := l.latestRequestCount(); calls != 1 {
		t.Fatalf("provider calls = %d, want only the trusted source queried", calls)
	}
	if obs[0].State != protocol.CredentialQuotaStateNotProvided || obs[0].Reason != "" || obs[0].LastSuccess != nil {
		t.Fatalf("untrusted credential observation = %+v, want not-provided with nothing attached", obs[0])
	}
	if obs[1].State != protocol.CredentialQuotaStateUnknown || obs[1].LastSuccess != nil {
		t.Fatalf("no-history observation = %+v, want unknown", obs[1])
	}
	if err := obs[1].Validate(); err != nil {
		t.Fatalf("unknown observation invalid: %v", err)
	}
}

// TestQuotaCollectorFailureKeepsHistoryAndRecovers: a failure after a
// success keeps the old value with its own time and one fixed reason; a
// later success replaces it.
func TestQuotaCollectorFailureKeepsHistoryAndRecovers(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	base := time.Now()
	body := `{"success":true,"code":200,"data":{"level":"max","limits":[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":64}]}}`
	l.setBody(http.StatusOK, body)

	c := NewQuotaCollector()
	c.Transport = transport
	c.now = func() time.Time { return base }
	cred := quotaTestCredential("id-recover", fixtureKeyA, piBuiltinBigModel())
	first := c.Collect(context.Background(), []QuotaCredential{cred})
	if first[0].State != protocol.CredentialQuotaStateFresh {
		t.Fatalf("first state = %q", first[0].State)
	}
	successAt := first[0].LastSuccess.ObservedAt

	l.setBody(http.StatusTooManyRequests, `{}`)
	c.now = func() time.Time { return base.Add(5 * time.Minute) }
	second := c.Collect(context.Background(), []QuotaCredential{cred})
	s := second[0]
	if s.State != protocol.CredentialQuotaStateUnavailable || s.Reason != protocol.CredentialQuotaReasonRateLimited {
		t.Fatalf("failed observation = %+v, want unavailable/rate-limited", s)
	}
	if s.LastSuccess == nil || !s.LastSuccess.ObservedAt.Equal(successAt) || s.LastSuccess.Tier != "max" {
		t.Fatalf("retained snapshot = %+v, want the previous success with its own time", s.LastSuccess)
	}
	if !s.LastAttempt.After(successAt) {
		t.Fatalf("last attempt %v must be after the success %v", s.LastAttempt, successAt)
	}

	l.setBody(http.StatusOK, body)
	c.now = func() time.Time { return base.Add(10 * time.Minute) }
	third := c.Collect(context.Background(), []QuotaCredential{cred})
	if third[0].State != protocol.CredentialQuotaStateFresh || third[0].Reason != "" {
		t.Fatalf("recovered observation = %+v, want fresh without a reason", third[0])
	}
	if third[0].LastSuccess.ObservedAt.Equal(successAt) {
		t.Fatal("recovery must replace the snapshot, not keep the old one")
	}
	if err := third[0].Validate(); err != nil {
		t.Fatalf("recovered observation invalid: %v", err)
	}
}

func TestQuotaCollectorStaleRetainedSnapshot(t *testing.T) {
	c := NewQuotaCollector()
	base := time.Now()
	c.now = func() time.Time { return base }
	cred := quotaTestCredential("id-stale", fixtureKeyA, piBuiltinBigModel())
	c.memory[fixtureKeyA] = &quotaMemory{
		material:    fixtureKeyA,
		lastAttempt: base.Add(-30 * time.Minute),
		snapshot:    &protocol.CredentialQuotaSnapshot{ObservedAt: base.Add(-45 * time.Minute), Tier: "pro"},
	}
	obs := c.buildObservation(cred, base)
	if obs.State != protocol.CredentialQuotaStateStale || obs.LastSuccess == nil {
		t.Fatalf("observation = %+v, want stale with the retained snapshot", obs)
	}
	if err := obs.Validate(); err != nil {
		t.Fatalf("stale observation invalid: %v", err)
	}
}

// TestQuotaObservationNeverCarriesMaterial: the collector's output, as it
// enters the credential report, never contains the key material or any
// vendor free text.
func TestQuotaObservationNeverCarriesMaterial(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.setBody(http.StatusOK, `{"success":true,"code":200,"data":{"level":"pro","limits":[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":50}]}}`)
	c := NewQuotaCollector()
	c.Transport = transport
	obs := c.Collect(context.Background(), []QuotaCredential{
		quotaTestCredential("id-leak", fixtureKeyA, piBuiltinBigModel()),
	})
	raw, _ := json.Marshal(obs)
	if strings.Contains(string(raw), fixtureKeyA) {
		t.Fatalf("observations leak material: %s", raw)
	}
	if strings.Contains(string(raw), "ok") || strings.Contains(string(raw), "msg") {
		t.Fatalf("observations carry vendor free text: %s", raw)
	}
}

// TestQuotaLoopbackNeverContactsTheRealVendor guards the whole test file:
// the destinationRewriteTransport is the only path the collector's requests
// take, so nothing in these tests reaches open.bigmodel.cn over the network.
func TestQuotaLoopbackNeverContactsTheRealVendor(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.setBody(http.StatusOK, `{"success":true,"data":{"limits":[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":1}]}}`)
	req, err := http.NewRequest(http.MethodGet, BigModelQuotaURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		t.Fatalf("loopback call failed: %v", err)
	}
	resp.Body.Close()
	host, _, _ := net.SplitHostPort(strings.TrimPrefix(l.srv.URL, "http://"))
	if !strings.HasPrefix(host, "127.0.0.1") {
		t.Fatalf("loopback service at %s, want a local address", host)
	}
}

func ptrF(v float64) *float64 { return &v }
