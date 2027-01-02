package node

// Issue #1195: the Runner's quota-observation reporting through the real
// reporting-loop entry. The provider call runs against a real local HTTP
// service; the test transport changes only the connection destination, so
// the collector's fixed vendor URL is what the application logic formed
// and the loopback receives the original Host header. The collector's
// transport is injected through the loop's dependency-injection entry —
// no global seam. Covered here: the bootstrap-version gate,
// per-credential observations linked to the report's own derived IDs, the
// not-provided state for an identified credential with no supported quota
// source, first-failure classification on the real loop (unavailable with
// one fixed reason and no snapshot), the cycle budget keeping the report's
// upload path alive under slow providers, and the absence of any
// credential material on the wire.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// bigModelLoopback is a real local HTTP service standing in for the fixed
// vendor endpoint, plus the destination-only rewriting transport.
type bigModelLoopback struct {
	srv    *httptest.Server
	status atomic.Int32
	body   atomic.Value // string
	calls  atomic.Int32
	auths  atomic.Value // []string
}

func newBigModelLoopback(t *testing.T, status int, body string) *bigModelLoopback {
	t.Helper()
	l := &bigModelLoopback{}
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

// transport returns the destination-only rewriting transport: the request
// keeps its fixed vendor URL and Host header, only the connection moves to
// the loopback service.
func (l *bigModelLoopback) transport() http.RoundTripper {
	return &loopbackRewriteTransport{dest: l.srv.URL}
}

type loopbackRewriteTransport struct {
	dest string
	base http.RoundTripper
}

func (t *loopbackRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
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

// quotaRunnerFixture writes two Pi providers: a custom provider whose
// endpoint is exactly the confirmed domestic BigModel Coding Plan URL, and
// an untrusted custom provider. Same-host recognition never reads any
// production login.
func quotaRunnerFixture(t *testing.T, keyA, keyB string) {
	t.Helper()
	runnerCredentialFixture(t, map[string]string{
		"models.json": `{"providers":{` +
			`"prov":{"baseUrl":"https://open.bigmodel.cn/api/coding/paas/v4","apiKey":"` + keyA + `"},` +
			`"other":{"baseUrl":"https://api.example.com/v1","apiKey":"` + keyB + `"}}}`,
	})
}

// quotaRunnerTwoKeysFixture writes two trusted BigModel providers with two
// distinct keys — the confirmed Coding Plan URL and the confirmed Claude
// URL — plus one untrusted provider.
func quotaRunnerTwoKeysFixture(t *testing.T, keyA, keyB string) {
	t.Helper()
	runnerCredentialFixture(t, map[string]string{
		"models.json": `{"providers":{` +
			`"prov":{"baseUrl":"https://open.bigmodel.cn/api/coding/paas/v4","apiKey":"` + keyA + `"},` +
			`"prov2":{"baseUrl":"https://open.bigmodel.cn/api/anthropic","apiKey":"` + keyB + `"},` +
			`"other":{"baseUrl":"https://api.example.com/v1","apiKey":"sk-runner-untrusted"}}}`,
	})
}

func quotaLoopbackBody() string {
	return `{"success":true,"code":200,"data":{"level":"pro","limits":[` +
		`{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":42,"nextResetTime":` + fmtSprintMilli(time.Now().Add(2*time.Hour)) + `},` +
		`{"type":"CREDIT_LIMIT","unit":6,"number":1,"percentage":31}]}}`
}

// quotaRunnerModels uses the confirmed BigModel custom provider for lead
// and worker and the untrusted provider for the reviewer, so one report
// cycle covers both observation kinds.
func quotaRunnerModels() protocol.Models {
	return protocol.Models{
		Lead:     []string{"pi", "--provider", "prov", "-m", "prov/glm"},
		Worker:   []string{"pi", "-m", "prov/glm"},
		Reviewer: []string{"pi", "--provider", "other", "-m", "other/glm"},
	}
}

// quotaRunnerTwoKeysModels puts each of the two trusted keys on one role
// and the untrusted provider on the reviewer.
func quotaRunnerTwoKeysModels() protocol.Models {
	return protocol.Models{
		Lead:     []string{"pi", "--provider", "prov", "-m", "prov/glm"},
		Worker:   []string{"pi", "--provider", "prov2", "-m", "prov2/glm"},
		Reviewer: []string{"pi", "--provider", "other", "-m", "other/glm"},
	}
}

func fmtSprintMilli(t time.Time) string {
	b, _ := json.Marshal(t.UnixMilli())
	return string(b)
}

// TestRunnerCredentialReportQuotaEndToEnd: the reporting loop collects one
// quota observation per identified credential — one query for the
// confirmed BigModel source, an explicit not-provided for the untrusted
// one — and the report stays valid and material-free.
func TestRunnerCredentialReportQuotaEndToEnd(t *testing.T) {
	const keyA = "sk-runner-quota-alpha"
	const keyB = "sk-runner-quota-beta"
	clearRunnerCredentialEnv(t)
	quotaRunnerFixture(t, keyA, keyB)
	l := newBigModelLoopback(t, http.StatusOK, quotaLoopbackBody())

	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	s.setBootstrap(protocol.CredentialBootstrap{
		Key:                []byte(strings.Repeat("K", 32)),
		QuotaReportVersion: protocol.CredentialQuotaReportVersion,
	})
	cfg := runnerCredentialConfig(srv.URL)
	cfg.Models = quotaRunnerModels()
	report := runRunnerCredentialReportOnceQuota(t, cfg, NewClient(srv.URL, runnerCredentialToken, "", cfg.Runtime), s, l.transport())

	if err := report.Validate(); err != nil {
		t.Fatalf("report invalid: %v", err)
	}
	if len(report.QuotaObservations) != 2 {
		t.Fatalf("quota observations = %+v, want one per identified credential", report.QuotaObservations)
	}
	if l.calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want one for the single confirmed key", l.calls.Load())
	}

	// Link every observation to the identified candidate it belongs to.
	identified := map[string]protocol.CredentialCandidate{}
	for _, u := range report.Usages {
		for _, c := range u.Candidates {
			if c.Credential.State == protocol.CredentialStateIdentified {
				identified[c.Credential.ID] = c
			}
		}
	}
	states := map[string]protocol.CredentialQuotaObservation{}
	for _, o := range report.QuotaObservations {
		if _, ok := identified[o.CredentialID]; !ok {
			t.Fatalf("observation %s not linked to an identified candidate", o.CredentialID)
		}
		states[o.CredentialID] = o
	}
	if len(states) != 2 {
		t.Fatalf("observations not unique per credential ID: %+v", report.QuotaObservations)
	}
	var fresh, notProvided int
	for _, o := range states {
		switch o.State {
		case protocol.CredentialQuotaStateFresh:
			fresh++
			if o.LastSuccess == nil || o.LastSuccess.Tier != protocol.CredentialQuotaTierPro {
				t.Fatalf("fresh observation = %+v, want the pro snapshot", o)
			}
			if len(o.LastSuccess.Windows) != 2 {
				t.Fatalf("fresh observation windows = %+v, want both credit windows", o.LastSuccess.Windows)
			}
			for _, w := range o.LastSuccess.Windows {
				if w.Kind == protocol.CredentialQuotaWindowWeekly && w.UsedRatio != nil && *w.UsedRatio != 0.31 {
					t.Fatalf("weekly ratio = %v, want 0.31", *w.UsedRatio)
				}
			}
		case protocol.CredentialQuotaStateNotProvided:
			notProvided++
			if o.Reason != "" || o.LastSuccess != nil {
				t.Fatalf("not-provided observation = %+v", o)
			}
		default:
			t.Fatalf("unexpected observation state %q", o.State)
		}
	}
	if fresh != 1 || notProvided != 1 {
		t.Fatalf("states = %d fresh, %d not-provided, want 1 and 1", fresh, notProvided)
	}

	raw, _ := json.Marshal(report)
	for _, leak := range []string{keyA, keyB, "open.bigmodel.cn", "api.example.com"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("report leaks %q", leak)
		}
	}
}

// TestRunnerCredentialReportQuotaGateOldServer: a Server that did not
// advertise the quota-report version receives a report without any
// quota-shaped field and triggers no provider call.
func TestRunnerCredentialReportQuotaGateOldServer(t *testing.T) {
	const keyA = "sk-runner-gate-alpha"
	clearRunnerCredentialEnv(t)
	quotaRunnerFixture(t, keyA, "")
	l := newBigModelLoopback(t, http.StatusOK, quotaLoopbackBody())

	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	s.setBootstrap(protocol.CredentialBootstrap{Key: []byte(strings.Repeat("K", 32))})
	cfg := runnerCredentialConfig(srv.URL)
	report := runRunnerCredentialReportOnceQuota(t, cfg, NewClient(srv.URL, runnerCredentialToken, "", cfg.Runtime), s, l.transport())

	if len(report.QuotaObservations) != 0 {
		t.Fatalf("quota observations = %+v, want none without the version gate", report.QuotaObservations)
	}
	if l.calls.Load() != 0 {
		t.Fatalf("provider calls = %d, want none", l.calls.Load())
	}
	raw, _ := json.Marshal(report)
	if strings.Contains(string(raw), "quota_observations") {
		t.Fatalf("old-Server report carries the quota field: %s", raw)
	}
	if err := report.Validate(); err != nil {
		t.Fatalf("report invalid: %v", err)
	}
}

// TestRunnerCredentialReportQuotaFailureIsolation: a provider failure on
// the real loop classifies redacted, keeps the report acceptable and the
// business loop unblocked. With no previous success the failed first
// attempt is unavailable with its fixed reason and no snapshot — the
// protocol's honest "latest attempt failed, history unknown" shape,
// distinguishable from an old value, never rendered as zero.
func TestRunnerCredentialReportQuotaFailureIsolation(t *testing.T) {
	const keyA = "sk-runner-fail-alpha"
	const vendorMessage = "private-provider-quota-detail"
	clearRunnerCredentialEnv(t)
	quotaRunnerFixture(t, keyA, "")
	l := newBigModelLoopback(t, http.StatusTooManyRequests, `{"code":429,"message":"`+vendorMessage+`"}`)

	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	s.setBootstrap(protocol.CredentialBootstrap{
		Key:                []byte(strings.Repeat("K", 32)),
		QuotaReportVersion: protocol.CredentialQuotaReportVersion,
	})
	cfg := runnerCredentialConfig(srv.URL)
	cfg.Models = quotaRunnerModels()
	report := runRunnerCredentialReportOnceQuota(t, cfg, NewClient(srv.URL, runnerCredentialToken, "", cfg.Runtime), s, l.transport())

	if s.gotReports.Load() == 0 {
		t.Fatal("the report was not accepted despite the provider failure: the business loop must not be blocked")
	}
	if len(report.QuotaObservations) != 1 {
		t.Fatalf("observations = %+v", report.QuotaObservations)
	}
	o := report.QuotaObservations[0]
	if o.State != protocol.CredentialQuotaStateUnavailable || o.Reason != protocol.CredentialQuotaReasonRateLimited {
		t.Fatalf("observation = %+v, want unavailable/rate-limited", o)
	}
	if o.LastSuccess != nil {
		t.Fatalf("observation carries a snapshot despite never succeeding: %+v", o.LastSuccess)
	}
	if o.LastAttempt.IsZero() {
		t.Fatal("the failed attempt must carry its attempt time")
	}
	if err := o.Validate(); err != nil {
		t.Fatalf("observation invalid: %v", err)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if strings.Contains(string(raw), keyA) || strings.Contains(string(raw), vendorMessage) {
		t.Fatalf("report leaks material or vendor detail: %s", raw)
	}
	// Fractional seconds in the validated attempt time can contain "429".
	attemptTime, err := o.LastAttempt.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal last_attempt: %v", err)
	}
	before, after, found := strings.Cut(string(raw), `"last_attempt":`+string(attemptTime))
	if !found {
		t.Fatalf("report does not carry the validated last_attempt %s: %s", attemptTime, raw)
	}
	if strings.Contains(before, "429") || strings.Contains(after, "429") {
		t.Fatalf("report leaks vendor status detail: %s", raw)
	}
}

// TestRunnerCredentialReportQuotaSlowKeysStillReport: two slow, failing
// keys are attempted concurrently under the collector's own cycle budget —
// the provider is called once per key, both observations arrive on the
// wire, and the report is accepted with the loop's upload budget intact.
func TestRunnerCredentialReportQuotaSlowKeysStillReport(t *testing.T) {
	const keyA = "sk-runner-slow-alpha"
	const keyB = "sk-runner-slow-beta"
	clearRunnerCredentialEnv(t)
	quotaRunnerTwoKeysFixture(t, keyA, keyB)

	// Each provider call stalls before answering; the serial 15s-per-key
	// behaviour would exhaust the report's own budget, the bounded
	// concurrent collection must not.
	slowMux := http.NewServeMux()
	var calls atomic.Int32
	slowMux.HandleFunc("/api/monitor/usage/quota/limit", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(1200 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":429}`))
	})
	slowSrv := httptest.NewServer(slowMux)
	defer slowSrv.Close()

	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	s.setBootstrap(protocol.CredentialBootstrap{
		Key:                []byte(strings.Repeat("K", 32)),
		QuotaReportVersion: protocol.CredentialQuotaReportVersion,
	})
	cfg := runnerCredentialConfig(srv.URL)
	cfg.Models = quotaRunnerTwoKeysModels()
	start := time.Now()
	report := runRunnerCredentialReportOnceQuota(t, cfg, NewClient(srv.URL, runnerCredentialToken, "", cfg.Runtime), s, &loopbackRewriteTransport{dest: slowSrv.URL})
	elapsed := time.Since(start)

	if s.gotReports.Load() == 0 {
		t.Fatal("the report was not accepted despite the slow failing providers")
	}
	if calls.Load() != 2 {
		t.Fatalf("provider calls = %d, want one per distinct key", calls.Load())
	}
	if elapsed > 25*time.Second {
		t.Fatalf("the reporting cycle took %v: the collection consumed the upload budget", elapsed)
	}
	if len(report.QuotaObservations) != 3 {
		t.Fatalf("observations = %+v, want one per identified credential", report.QuotaObservations)
	}
	var unavailable, notProvided int
	for _, o := range report.QuotaObservations {
		switch o.State {
		case protocol.CredentialQuotaStateUnavailable:
			unavailable++
			if o.Reason != protocol.CredentialQuotaReasonRateLimited || o.LastSuccess != nil {
				t.Fatalf("observation = %+v, want unavailable/rate-limited with no snapshot", o)
			}
			if err := o.Validate(); err != nil {
				t.Fatalf("observation invalid: %v", err)
			}
		case protocol.CredentialQuotaStateNotProvided:
			notProvided++
		default:
			t.Fatalf("unexpected observation state %q", o.State)
		}
	}
	if unavailable != 2 || notProvided != 1 {
		t.Fatalf("states = %d unavailable, %d not-provided, want 2 and 1", unavailable, notProvided)
	}
	raw, _ := json.Marshal(report)
	if strings.Contains(string(raw), keyA) || strings.Contains(string(raw), keyB) {
		t.Fatalf("report leaks material: %s", raw)
	}
}
