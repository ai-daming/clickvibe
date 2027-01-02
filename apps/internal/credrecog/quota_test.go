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

func (l *loopbackQuotaServer) setDelay(d time.Duration) {
	l.mu.Lock()
	l.delay = d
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

// The test derivation key, exactly like the reporting loops deliver it, and
// the evidence builders whose IDs equal the report's own derived IDs.
var quotaTestDeriveKey = []byte(strings.Repeat("K", 32))

func quotaTestEvidence(material string, svc protocol.ServiceIdentity) Evidence {
	return Evidence{
		State:    protocol.CredentialStateIdentified,
		Service:  svc,
		Subject:  protocol.CredentialSubjectAPIKey,
		material: material,
	}
}

func oauthTestEvidence(material string, svc protocol.ServiceIdentity) Evidence {
	return Evidence{
		State:    protocol.CredentialStateIdentified,
		Service:  svc,
		Subject:  protocol.CredentialSubjectOAuthAccount,
		material: material,
	}
}

// quotaTestSink records the evidences into one sink and returns it with the
// derived IDs the report would carry.
func quotaTestSink(evs ...Evidence) *QuotaSink {
	s := NewQuotaSink()
	for _, ev := range evs {
		s.Add(ev, quotaTestDeriveKey)
	}
	return s
}

func quotaTestID(ev Evidence) string {
	return ev.Ref(quotaTestDeriveKey).ID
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

// TestQuotaCredentialOfOnlyAPIKeyIsSendable: only an API-key subject's
// material may ever be recorded as sendable; an OAuth account identifier —
// even under a trusted source — is recorded as an observation subject but
// never as request material, and the material stays inside the package.
func TestQuotaCredentialOfOnlyAPIKeyIsSendable(t *testing.T) {
	apiKey := quotaTestEvidence(fixtureKeyA, piBuiltinBigModel())
	entry, ok := quotaCredentialOf(apiKey, quotaTestDeriveKey)
	if !ok || !entry.sendable || entry.material != fixtureKeyA {
		t.Fatalf("api-key entry = %+v ok=%v, want sendable with the material", entry, ok)
	}
	oauth := oauthTestEvidence("acct_1", claudeBigModel())
	entry, ok = quotaCredentialOf(oauth, quotaTestDeriveKey)
	if !ok {
		t.Fatal("an identified OAuth credential still yields an observation entry")
	}
	if entry.sendable || entry.material != "" {
		t.Fatalf("oauth entry = %+v, want not sendable with no material recorded", entry)
	}
	if entry.id != oauth.Ref(quotaTestDeriveKey).ID {
		t.Fatal("oauth entry must keep the report's own derived ID")
	}
	unknown := Evidence{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnrecognized, material: "ghost"}
	if _, ok := quotaCredentialOf(unknown, quotaTestDeriveKey); ok {
		t.Fatal("an unknown evidence yields no collection input")
	}
}

// TestQuotaSinkDeduplicatesByID: the sink keeps one entry per derived ID
// and exposes no credential set.
func TestQuotaSinkDeduplicatesByID(t *testing.T) {
	ev := quotaTestEvidence(fixtureKeyA, piBuiltinBigModel())
	sink := quotaTestSink(ev, ev, quotaTestEvidence(fixtureKeyB, piBuiltinBigModel()))
	if len(sink.entries) != 2 {
		t.Fatalf("sink = %d entries, want 2 (deduplicated by ID)", len(sink.entries))
	}
	if sink.entries[0].material != fixtureKeyA || sink.entries[1].material != fixtureKeyB {
		t.Fatalf("materials = %q, %q", sink.entries[0].material, sink.entries[1].material)
	}
	if sink.entries[0].id != ev.Ref(quotaTestDeriveKey).ID {
		t.Fatalf("sink ID does not match the report's derived ID")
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

// TestSnapshotFromLimitsTierAndWindows pins the level/window compatibility
// rules: an unknown level is omitted while its readable windows are kept; a
// legal level with no readable window returns the tier-only snapshot; a
// response with no verifiable fact at all fails; and a reset time this
// version cannot represent stays absent instead of poisoning the report's
// JSON.
func TestSnapshotFromLimitsTierAndWindows(t *testing.T) {
	now := time.Now()
	t.Run("unknown level omitted, valid windows kept", func(t *testing.T) {
		snap, err := snapshotFromLimits([]quotaLimitEntry{{Type: "CREDIT_LIMIT", Unit: 3, Number: 5, Percentage: ptrF(42)}}, "ultra", now)
		if err != nil {
			t.Fatalf("snapshot rejected: %v", err)
		}
		if snap.Tier != "" {
			t.Fatalf("tier = %q, want omitted", snap.Tier)
		}
		if len(snap.Windows) != 1 || snap.Windows[0].Kind != protocol.CredentialQuotaWindowFiveHour {
			t.Fatalf("windows = %+v, want the readable window kept", snap.Windows)
		}
		if err := snap.Validate(); err != nil {
			t.Fatalf("snapshot invalid: %v", err)
		}
	})
	t.Run("legal level with no readable window is tier-only", func(t *testing.T) {
		snap, err := snapshotFromLimits(nil, "pro", now)
		if err != nil {
			t.Fatalf("tier-only snapshot rejected: %v", err)
		}
		if snap.Tier != protocol.CredentialQuotaTierPro || len(snap.Windows) != 0 {
			t.Fatalf("snapshot = %+v, want tier pro and no windows", snap)
		}
	})
	t.Run("no verifiable fact at all fails", func(t *testing.T) {
		if _, err := snapshotFromLimits(nil, "", now); err == nil {
			t.Fatal("want a failure when nothing is verifiable")
		}
		if _, err := snapshotFromLimits([]quotaLimitEntry{{Type: "CREDIT_LIMIT", Unit: 9, Number: 9}}, "", now); err == nil {
			t.Fatal("want a failure when no window is readable and no tier is named")
		}
	})
	t.Run("huge reset time stays absent, the report still marshals", func(t *testing.T) {
		snap, err := snapshotFromLimits([]quotaLimitEntry{{Type: "CREDIT_LIMIT", Unit: 3, Number: 5, Percentage: ptrF(10), NextResetTime: ptrI(1 << 62)}}, "", now)
		if err != nil {
			t.Fatalf("snapshot rejected: %v", err)
		}
		if len(snap.Windows) != 1 || snap.Windows[0].ResetAt != nil {
			t.Fatalf("window = %+v, want the ratio kept and the unrepresentable reset absent", snap.Windows)
		}
		if _, merr := json.Marshal(snap); merr != nil {
			t.Fatalf("snapshot JSON must marshal: %v", merr)
		}
		if err := snap.Validate(); err != nil {
			t.Fatalf("snapshot invalid: %v", err)
		}
	})
	t.Run("representable reset time is kept", func(t *testing.T) {
		reset := now.Add(time.Hour).UnixMilli()
		snap, err := snapshotFromLimits([]quotaLimitEntry{{Type: "CREDIT_LIMIT", Unit: 3, Number: 5, NextResetTime: ptrI(reset)}}, "", now)
		if err != nil {
			t.Fatalf("snapshot rejected: %v", err)
		}
		if len(snap.Windows) != 1 || snap.Windows[0].ResetAt == nil {
			t.Fatalf("window = %+v, want the reset kept", snap.Windows)
		}
	})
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
		{"empty bare array", http.StatusOK, `[]`, protocol.CredentialQuotaReasonUnexpectedResponse},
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

// TestFetchQuotaTierOnlyAndUnknownLevelOverHTTP: a legal level with no
// windows and an unknown level with windows both succeed over the real
// loop, per the compatibility rules.
func TestFetchQuotaTierOnlyAndUnknownLevelOverHTTP(t *testing.T) {
	now := time.Now()
	l, transport := newLoopbackQuotaServer(t)
	l.setBody(http.StatusOK, `{"success":true,"code":200,"data":{"level":"pro","limits":[]}}`)
	snap, reason, err := fetchQuota(context.Background(), transport, fixtureKeyA, now)
	if err != nil || reason != "" {
		t.Fatalf("tier-only snapshot must succeed: %v %q", err, reason)
	}
	if snap.Tier != protocol.CredentialQuotaTierPro || len(snap.Windows) != 0 {
		t.Fatalf("snapshot = %+v, want tier pro without windows", snap)
	}
	l.setBody(http.StatusOK, `{"success":true,"code":200,"data":{"level":"ultra","limits":[{"type":"CREDIT_LIMIT","unit":6,"number":1,"percentage":5}]}}`)
	snap, reason, err = fetchQuota(context.Background(), transport, fixtureKeyA, now)
	if err != nil || reason != "" {
		t.Fatalf("unknown level with a readable window must succeed: %v %q", err, reason)
	}
	if snap.Tier != "" || len(snap.Windows) != 1 || snap.Windows[0].Kind != protocol.CredentialQuotaWindowWeekly {
		t.Fatalf("snapshot = %+v, want the tier omitted and the window kept", snap)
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
	l.setDelay(2 * time.Second)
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

// TestFetchQuotaBodyReadTimeout: a stalled response body — headers already
// delivered, body never arriving within the bound — classifies as timeout,
// like every other incomplete attempt.
func TestFetchQuotaBodyReadTimeout(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.mu.Lock()
	l.handler = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(2 * time.Second)
		_, _ = w.Write([]byte(`{"success":true}`))
		return true
	}
	l.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, reason, err := fetchQuota(ctx, transport, fixtureKeyA, time.Now())
	if err == nil {
		t.Fatal("want a body-read timeout failure")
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

	c := NewQuotaCollectorWithTransport(transport)
	base := time.Now()
	c.now = func() time.Time { return base }

	piA := quotaTestEvidence(fixtureKeyA, piBuiltinBigModel())
	claudeA := quotaTestEvidence(fixtureKeyA, claudeBigModel())
	piB := quotaTestEvidence(fixtureKeyB, piBuiltinBigModel())
	obs := c.Collect(context.Background(), quotaTestSink(piA, claudeA, piB))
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
	a, b, other := byID[quotaTestID(piA)], byID[quotaTestID(claudeA)], byID[quotaTestID(piB)]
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
	auths := l.requestAuths()
	if len(auths) != 2 || auths[0] == auths[1] {
		t.Fatalf("authorization values = %v, want one per distinct key", auths)
	}
}

// TestQuotaCollectorNotProvidedNeverQueried: an identified credential with
// no sendable material on a confirmed BigModel source — an OAuth login, or
// an API key on an untrusted source — is an explicit not-provided and no
// request is ever formed for it. The OAuth material never reaches the
// transport even when the service identity itself is trusted.
func TestQuotaCollectorNotProvidedNeverQueried(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.setBody(http.StatusOK, `{"success":true,"code":200,"data":{"level":"pro","limits":[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":13}]}}`)
	c := NewQuotaCollectorWithTransport(transport)
	oauth := oauthTestEvidence("acct_1", claudeBigModel())
	untrusted := quotaTestEvidence(fixtureKeyA, protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "zhipu", BaseURL: "https://api.z.ai/api/coding/paas/v4"})
	obs := c.Collect(context.Background(), quotaTestSink(oauth, untrusted))
	if len(obs) != 2 {
		t.Fatalf("observations = %+v", obs)
	}
	if calls := l.latestRequestCount(); calls != 0 {
		t.Fatalf("provider calls = %d, want zero for credentials with no sendable material", calls)
	}
	if auths := l.requestAuths(); len(auths) != 0 {
		t.Fatalf("authorization values = %v, want none", auths)
	}
	byID := map[string]protocol.CredentialQuotaObservation{}
	for _, o := range obs {
		byID[o.CredentialID] = o
		if err := o.Validate(); err != nil {
			t.Fatalf("observation invalid: %v", err)
		}
	}
	for name, ev := range map[string]Evidence{"oauth": oauth, "untrusted": untrusted} {
		o := byID[quotaTestID(ev)]
		if o.State != protocol.CredentialQuotaStateNotProvided || o.Reason != "" || o.LastSuccess != nil || !o.LastAttempt.IsZero() {
			t.Fatalf("%s observation = %+v, want not-provided with nothing attached", name, o)
		}
	}
	raw, _ := json.Marshal(obs)
	if strings.Contains(string(raw), "acct_1") || strings.Contains(string(raw), fixtureKeyA) {
		t.Fatalf("observations leak material: %s", raw)
	}
}

// TestQuotaCollectorFirstFailureUnavailable: the first failed attempt is
// unavailable with its fixed reason and no snapshot — the protocol's
// "latest attempt failed, history unknown" shape — never downgraded to
// unknown and never emptied of its reason.
func TestQuotaCollectorFirstFailureUnavailable(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.setBody(http.StatusTooManyRequests, `{}`)
	c := NewQuotaCollectorWithTransport(transport)
	base := time.Now()
	c.now = func() time.Time { return base }
	ev := quotaTestEvidence(fixtureKeyA, piBuiltinBigModel())
	obs := c.Collect(context.Background(), quotaTestSink(ev))
	if len(obs) != 1 {
		t.Fatalf("observations = %+v", obs)
	}
	o := obs[0]
	if o.State != protocol.CredentialQuotaStateUnavailable || o.Reason != protocol.CredentialQuotaReasonRateLimited {
		t.Fatalf("observation = %+v, want unavailable/rate-limited", o)
	}
	if o.LastSuccess != nil {
		t.Fatalf("no-history failure must not carry a snapshot: %+v", o.LastSuccess)
	}
	if o.LastAttempt.IsZero() {
		t.Fatal("a failed attempt must carry its attempt time")
	}
	if err := o.Validate(); err != nil {
		t.Fatalf("observation invalid: %v", err)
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

	c := NewQuotaCollectorWithTransport(transport)
	c.now = func() time.Time { return base }
	ev := quotaTestEvidence(fixtureKeyA, piBuiltinBigModel())
	sink := quotaTestSink(ev)
	first := c.Collect(context.Background(), sink)
	if first[0].State != protocol.CredentialQuotaStateFresh {
		t.Fatalf("first state = %q", first[0].State)
	}
	successAt := first[0].LastSuccess.ObservedAt

	l.setBody(http.StatusTooManyRequests, `{}`)
	c.now = func() time.Time { return base.Add(5 * time.Minute) }
	second := c.Collect(context.Background(), sink)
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
	third := c.Collect(context.Background(), sink)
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
	ev := quotaTestEvidence(fixtureKeyA, piBuiltinBigModel())
	c.memory[fixtureKeyA] = &quotaMemory{
		lastAttempt: base.Add(-30 * time.Minute),
		snapshot:    &protocol.CredentialQuotaSnapshot{ObservedAt: base.Add(-45 * time.Minute), Tier: "pro"},
	}
	entry, ok := quotaCredentialOf(ev, quotaTestDeriveKey)
	if !ok {
		t.Fatal("test evidence must yield a collection input")
	}
	obs := c.buildObservation(entry, base)
	if obs.State != protocol.CredentialQuotaStateStale || obs.LastSuccess == nil {
		t.Fatalf("observation = %+v, want stale with the retained snapshot", obs)
	}
	if err := obs.Validate(); err != nil {
		t.Fatalf("stale observation invalid: %v", err)
	}
}

// TestQuotaCollectorCycleBudgetRotatesFairly: two slow keys fail within the
// cycle's own budget, the observation for the key the budget never reached
// stays honest unknown, and the next cycle starts with the skipped key — no
// key starves behind a slower one, and each distinct key is attempted at
// most once per cycle.
func TestQuotaCollectorCycleBudgetRotatesFairly(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.setBody(http.StatusOK, `{"success":true,"code":200,"data":{"level":"pro","limits":[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":1}]}}`)
	l.setDelay(3 * time.Second)

	c := NewQuotaCollectorWithTransport(transport)
	c.cycleBudget = 1500 * time.Millisecond
	base := time.Now()
	c.now = func() time.Time { return base }
	keyA := quotaTestEvidence(fixtureKeyA, piBuiltinBigModel())
	keyB := quotaTestEvidence(fixtureKeyB, piCustomBigModel())
	keyC := quotaTestEvidence("fixture-key-gamma-0003", claudeBigModel())
	sink := quotaTestSink(keyA, keyB, keyC)

	start := time.Now()
	obs := c.Collect(context.Background(), sink)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("collect ran %v, want it bounded by the cycle's own budget", elapsed)
	}
	if calls := l.latestRequestCount(); calls != 2 {
		t.Fatalf("provider calls = %d, want only the two keys the budget allowed, each once", calls)
	}
	byID := map[string]protocol.CredentialQuotaObservation{}
	for _, o := range obs {
		byID[o.CredentialID] = o
		if err := o.Validate(); err != nil {
			t.Fatalf("observation invalid: %v", err)
		}
	}
	a, b, cKey := byID[quotaTestID(keyA)], byID[quotaTestID(keyB)], byID[quotaTestID(keyC)]
	if a.State != protocol.CredentialQuotaStateUnavailable || a.Reason != protocol.CredentialQuotaReasonTimeout || a.LastSuccess != nil {
		t.Fatalf("slow key A = %+v, want unavailable/timeout with no snapshot", a)
	}
	if b.State != protocol.CredentialQuotaStateUnavailable || b.Reason != protocol.CredentialQuotaReasonTimeout {
		t.Fatalf("slow key B = %+v, want unavailable/timeout", b)
	}
	if cKey.State != protocol.CredentialQuotaStateUnknown || cKey.LastSuccess != nil {
		t.Fatalf("unattempted key C = %+v, want unknown with nothing attached", cKey)
	}

	// The next cycle starts with the skipped key: the budget now suffices
	// for every key, and each gets exactly one attempt.
	l.setDelay(0)
	c.now = func() time.Time { return base.Add(5 * time.Minute) }
	before := l.latestRequestCount()
	obs = c.Collect(context.Background(), sink)
	if calls := l.latestRequestCount() - before; calls != 3 {
		t.Fatalf("second-cycle provider calls = %d, want one per distinct key with the skipped key first", calls)
	}
	for _, o := range obs {
		if o.State != protocol.CredentialQuotaStateFresh {
			t.Fatalf("observation = %+v, want every key collected in its turn", o)
		}
	}
}

// TestQuotaObservationNeverCarriesMaterial: the collector's output, as it
// enters the credential report, never contains the key material or any
// vendor free text.
func TestQuotaObservationNeverCarriesMaterial(t *testing.T) {
	l, transport := newLoopbackQuotaServer(t)
	l.setBody(http.StatusOK, `{"success":true,"code":200,"data":{"level":"pro","limits":[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":50}]}}`)
	c := NewQuotaCollectorWithTransport(transport)
	obs := c.Collect(context.Background(), quotaTestSink(quotaTestEvidence(fixtureKeyA, piBuiltinBigModel())))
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
func ptrI(v int64) *int64     { return &v }
