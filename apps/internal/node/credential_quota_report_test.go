package node

// Issue #1195: the Runner's quota-observation reporting through the real
// reporting-loop entry. The provider call runs against a real local HTTP
// service; the test transport changes only the connection destination, so
// the collector's fixed vendor URL is what the application logic formed
// and the loopback receives the original Host header. Covered here: the
// bootstrap-version gate, per-credential observations linked to the
// report's own derived IDs, the not-provided state for an identified
// credential with no confirmed BigModel source, failure classification on
// the real loop, and the absence of any credential material on the wire.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/credrecog"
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

func useBigModelLoopback(t *testing.T, l *bigModelLoopback) {
	t.Helper()
	prev := credrecog.DefaultQuotaTransport
	credrecog.DefaultQuotaTransport = l.transport()
	t.Cleanup(func() { credrecog.DefaultQuotaTransport = prev })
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
	useBigModelLoopback(t, l)

	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	s.setBootstrap(protocol.CredentialBootstrap{
		Key:                []byte(strings.Repeat("K", 32)),
		QuotaReportVersion: protocol.CredentialQuotaReportVersion,
	})
	cfg := runnerCredentialConfig(srv.URL)
	cfg.Models = quotaRunnerModels()
	report := runRunnerCredentialReportOnce(t, cfg, NewClient(srv.URL, runnerCredentialToken, "", cfg.Runtime), s)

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
	useBigModelLoopback(t, l)

	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	s.setBootstrap(protocol.CredentialBootstrap{Key: []byte(strings.Repeat("K", 32))})
	cfg := runnerCredentialConfig(srv.URL)
	report := runRunnerCredentialReportOnce(t, cfg, NewClient(srv.URL, runnerCredentialToken, "", cfg.Runtime), s)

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
// business loop unblocked.
func TestRunnerCredentialReportQuotaFailureIsolation(t *testing.T) {
	const keyA = "sk-runner-fail-alpha"
	clearRunnerCredentialEnv(t)
	quotaRunnerFixture(t, keyA, "")
	l := newBigModelLoopback(t, http.StatusTooManyRequests, `{"code":429}`)
	useBigModelLoopback(t, l)

	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	s.setBootstrap(protocol.CredentialBootstrap{
		Key:                []byte(strings.Repeat("K", 32)),
		QuotaReportVersion: protocol.CredentialQuotaReportVersion,
	})
	cfg := runnerCredentialConfig(srv.URL)
	cfg.Models = quotaRunnerModels()
	report := runRunnerCredentialReportOnce(t, cfg, NewClient(srv.URL, runnerCredentialToken, "", cfg.Runtime), s)

	if s.gotReports.Load() == 0 {
		t.Fatal("the report was not accepted despite the provider failure: the business loop must not be blocked")
	}
	if len(report.QuotaObservations) != 1 {
		t.Fatalf("observations = %+v", report.QuotaObservations)
	}
	o := report.QuotaObservations[0]
	// No previous success exists, so the failed first attempt is honest
	// unknown — distinguishable from an old value, never rendered as zero.
	if o.State != protocol.CredentialQuotaStateUnknown || o.Reason != "" {
		t.Fatalf("observation = %+v, want unknown with no history", o)
	}
	if o.LastSuccess != nil {
		t.Fatalf("observation carries a snapshot despite never succeeding: %+v", o.LastSuccess)
	}
	if err := o.Validate(); err != nil {
		t.Fatalf("observation invalid: %v", err)
	}
	raw, _ := json.Marshal(report)
	if strings.Contains(string(raw), keyA) || strings.Contains(string(raw), "429") {
		t.Fatalf("report leaks material or vendor detail: %s", raw)
	}
}
