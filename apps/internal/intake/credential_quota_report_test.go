package intake

// Issue #1195: the Intake's quota-observation reporting through the real
// reporting-loop entry, over a real local HTTP operations server and a
// real local stand-in for the fixed vendor endpoint. The BigModel test
// transport changes only the connection destination, so the collector's
// fixed vendor URL is what the application logic formed. Covered here:
// the bootstrap-version gate, the fresh observation for the confirmed
// builtin domestic Coding Plan identity, the old-Server compatibility,
// failure isolation, and the absence of any credential material.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/credrecog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// quotaLoopback is a real local HTTP service standing in for the fixed
// vendor endpoint; quotaRewriteTransport is the only thing that moves the
// connection there, keeping the request's fixed vendor URL and Host header.
type quotaLoopback struct {
	srv    *httptest.Server
	status atomic.Int32
	body   atomic.Value
	calls  atomic.Int32
	auths  atomic.Value
}

func newQuotaLoopback(t *testing.T, status int, body string) *quotaLoopback {
	t.Helper()
	l := &quotaLoopback{}
	l.status.Store(int32(status))
	l.body.Store(body)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/monitor/usage/quota/limit", func(w http.ResponseWriter, r *http.Request) {
		l.calls.Add(1)
		auths, _ := l.auths.Load().([]string)
		l.auths.Store(append(append([]string(nil), auths...), r.Header.Get("Authorization")))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(l.status.Load()))
		_, _ = w.Write([]byte(l.body.Load().(string)))
	})
	l.srv = httptest.NewServer(mux)
	t.Cleanup(l.srv.Close)
	return l
}

type quotaRewriteTransport struct {
	dest string
	base http.RoundTripper
}

func (t *quotaRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u := *req.URL
	du, err := url.Parse(t.dest)
	if err != nil {
		return nil, err
	}
	u.Scheme, u.Host = du.Scheme, du.Host
	directed := req.Clone(req.Context())
	directed.URL = &u
	directed.Host = req.Host
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(directed)
}

// quotaTestCollector builds the quota collector whose provider calls ride
// the destination-only rewriting transport (internal dependency injection
// through the loop's collector entry — no global seam).
func quotaTestCollector(l *quotaLoopback) *credrecog.QuotaCollector {
	return credrecog.NewQuotaCollectorWithTransport(&quotaRewriteTransport{dest: l.srv.URL})
}

// intakeQuotaFixture writes the Pi builtin domestic Coding Plan provider:
// the provider identity recognition resolves without endpoint evidence and
// the key stays in the fixture models.json only.
func intakeQuotaFixture(t *testing.T, key string) {
	t.Helper()
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"models.json": `{"providers":{"zai-coding-cn":{"apiKey":"` + key + `"}}}`,
	})
}

func intakeQuotaConfig(server, dataDir string) Config {
	return Config{
		Server:  server,
		Model:   []string{"pi", "--provider", "zai-coding-cn", "-m", "zai-coding-cn/glm"},
		DataDir: dataDir,
	}
}

func quotaLoopbackBody() string {
	return `{"success":true,"code":200,"data":{"level":"max","limits":[` +
		`{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":64,"nextResetTime":` + fmtIntMilli(time.Now().Add(2*time.Hour)) + `},` +
		`{"type":"TIME_LIMIT","unit":5,"number":1,"percentage":7}]}}`
}

func fmtIntMilli(t time.Time) string {
	b, _ := json.Marshal(t.UnixMilli())
	return string(b)
}

// runIntakeCredentialReportOnce runs the real loop entry until one report
// is accepted (or the deadline passes), then stops it.
func runIntakeCredentialReportOnce(t *testing.T, cfg Config, token string, s *credentialOpsServer, qc *credrecog.QuotaCollector) protocol.CredentialReport {
	t.Helper()
	client := intakeapi.NewClient(cfg.Server, token, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runCredentialReportLoop(ctx, cfg, token, client, qc)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for s.gotReports.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("runCredentialReportLoop did not stop after context cancel")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastReport
}

// TestIntakeCredentialReportQuotaEndToEnd: the intake's own identified
// credential carries a fresh observation with the provider snapshot, the
// provider is called exactly once with the raw key, and the report stays
// material-free.
func TestIntakeCredentialReportQuotaEndToEnd(t *testing.T) {
	const key = "sk-intake-quota-secret"
	const token = "intake-quota-token"
	clearCredentialEnv(t)
	intakeQuotaFixture(t, key)
	l := newQuotaLoopback(t, http.StatusOK, quotaLoopbackBody())

	s, srv := newCredentialOpsServer(t, token)
	s.mu.Lock()
	s.key = []byte(strings.Repeat("K", 32))
	s.quotaVersion = protocol.CredentialQuotaReportVersion
	s.mu.Unlock()
	cfg := intakeQuotaConfig(srv.URL, t.TempDir())
	report := runIntakeCredentialReportOnce(t, cfg, token, s, quotaTestCollector(l))

	if err := report.Validate(); err != nil {
		t.Fatalf("report invalid: %v", err)
	}
	if l.calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want one", l.calls.Load())
	}
	if auths, _ := l.auths.Load().([]string); len(auths) != 1 || auths[0] != key {
		t.Fatalf("authorization = %v, want the raw key without a Bearer prefix", auths)
	}
	if len(report.QuotaObservations) != 1 {
		t.Fatalf("observations = %+v, want one for the identified credential", report.QuotaObservations)
	}
	o := report.QuotaObservations[0]
	if o.CredentialID != s.reportID(t) {
		t.Fatal("observation not linked to the report's own derived credential ID")
	}
	if o.State != protocol.CredentialQuotaStateFresh || o.LastSuccess == nil {
		t.Fatalf("observation = %+v, want fresh with a snapshot", o)
	}
	snap := o.LastSuccess
	if snap.Tier != protocol.CredentialQuotaTierMax {
		t.Fatalf("tier = %q, want max", snap.Tier)
	}
	var fiveHour, monthly bool
	for _, w := range snap.Windows {
		switch w.Kind {
		case protocol.CredentialQuotaWindowFiveHour:
			fiveHour = true
			if w.UsedRatio == nil || *w.UsedRatio != 0.64 {
				t.Fatalf("five-hour ratio = %v, want 0.64", w.UsedRatio)
			}
		case protocol.CredentialQuotaWindowMCPMonthly:
			monthly = true
			if w.UsedRatio == nil || *w.UsedRatio != 0.07 {
				t.Fatalf("monthly ratio = %v, want 0.07", w.UsedRatio)
			}
		default:
			t.Fatalf("unexpected window %q", w.Kind)
		}
	}
	if !fiveHour || !monthly {
		t.Fatalf("windows missing: five-hour=%v monthly=%v", fiveHour, monthly)
	}
	raw, _ := json.Marshal(report)
	if strings.Contains(string(raw), key) {
		t.Fatalf("report leaks material: %s", raw)
	}
}

// TestIntakeCredentialReportQuotaGateOldServer: without the version the
// Server advertised, no quota field is sent and no provider call happens.
func TestIntakeCredentialReportQuotaGateOldServer(t *testing.T) {
	const key = "sk-intake-gate-secret"
	const token = "intake-gate-token"
	clearCredentialEnv(t)
	intakeQuotaFixture(t, key)
	l := newQuotaLoopback(t, http.StatusOK, quotaLoopbackBody())

	s, srv := newCredentialOpsServer(t, token)
	cfg := intakeQuotaConfig(srv.URL, t.TempDir())
	report := runIntakeCredentialReportOnce(t, cfg, token, s, quotaTestCollector(l))

	if len(report.QuotaObservations) != 0 || l.calls.Load() != 0 {
		t.Fatalf("observations = %+v, calls = %d, want none", report.QuotaObservations, l.calls.Load())
	}
	raw, _ := json.Marshal(report)
	if strings.Contains(string(raw), "quota_observations") {
		t.Fatalf("old-Server report carries the quota field: %s", raw)
	}
}

// TestIntakeCredentialReportQuotaFailureIsolation: a provider failure does
// not block the report or the discussion path; the no-history state is
// honest unknown.
func TestIntakeCredentialReportQuotaFailureIsolation(t *testing.T) {
	const key = "sk-intake-fail-secret"
	const token = "intake-fail-token"
	clearCredentialEnv(t)
	intakeQuotaFixture(t, key)
	l := newQuotaLoopback(t, http.StatusUnauthorized, `{"code":401,"msg":"invalid"}`)

	s, srv := newCredentialOpsServer(t, token)
	s.mu.Lock()
	s.key = []byte(strings.Repeat("K", 32))
	s.quotaVersion = protocol.CredentialQuotaReportVersion
	s.mu.Unlock()
	cfg := intakeQuotaConfig(srv.URL, t.TempDir())
	report := runIntakeCredentialReportOnce(t, cfg, token, s, quotaTestCollector(l))

	if s.gotReports.Load() == 0 {
		t.Fatal("the report was not accepted despite the provider failure")
	}
	if len(report.QuotaObservations) != 1 {
		t.Fatalf("observations = %+v", report.QuotaObservations)
	}
	// With no previous success the failed first attempt is unavailable
	// with its fixed reason and no snapshot — the protocol's honest
	// "latest attempt failed, history unknown" shape.
	o := report.QuotaObservations[0]
	if o.State != protocol.CredentialQuotaStateUnavailable || o.Reason != protocol.CredentialQuotaReasonDenied || o.LastSuccess != nil {
		t.Fatalf("observation = %+v, want unavailable/denied without history", o)
	}
	if err := o.Validate(); err != nil {
		t.Fatalf("observation invalid: %v", err)
	}
	raw, _ := json.Marshal(report)
	if strings.Contains(string(raw), key) || strings.Contains(string(raw), "invalid") {
		t.Fatalf("report leaks material or vendor detail: %s", raw)
	}
}

// clearCredentialEnv empties every documented provider API-key environment
// variable so ambient developer credentials cannot influence recognition.
func clearCredentialEnv(t *testing.T) {
	t.Helper()
	for _, name := range procenv.CredentialEnvNames() {
		t.Setenv(name, "")
	}
}
