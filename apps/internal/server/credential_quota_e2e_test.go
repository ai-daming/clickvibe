package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	quotaTestPro  = "fixture-quota-pro-key"
	quotaTestMax  = "fixture-quota-max-key"
	quotaTestRaw  = "fixture-vendor-account-marker"
	quotaTestHost = "open.bigmodel.cn"
)

func quotaTestModels(t *testing.T) p.Models {
	t.Helper()
	for _, name := range append(procenv.CredentialEnvNames(), "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL") {
		t.Setenv(name, "")
	}
	pi, claude := t.TempDir(), t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", pi)
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	for path, body := range map[string]string{
		filepath.Join(pi, "models.json"):       fmt.Sprintf(`{"providers":{"pro":{"baseUrl":"https://open.bigmodel.cn/api/coding/paas/v4","apiKey":%q},"max":{"baseUrl":"https://open.bigmodel.cn/api/coding/paas/v4","apiKey":%q}}}`, quotaTestPro, quotaTestMax),
		filepath.Join(claude, "settings.json"): fmt.Sprintf(`{"env":{"ANTHROPIC_BASE_URL":"https://open.bigmodel.cn/api/anthropic","ANTHROPIC_AUTH_TOKEN":%q}}`, quotaTestPro),
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return p.Models{
		Lead:     []string{"pi", "-m", "pro/glm"},
		Worker:   []string{"claude", "--model", "glm"},
		Reviewer: []string{"pi", "-m", "max/glm"},
	}
}

// Retain the production HTTPS request and TLS hostname verification. The
// vendor connection uses a loopback destination and fixture trust root.
func quotaTestTLS(t *testing.T, handler http.Handler) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{quotaTestHost},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	vendor := httptest.NewUnstartedServer(handler)
	vendor.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}}
	vendor.StartTLS()
	t.Cleanup(vendor.Close)

	original := http.DefaultTransport.(*http.Transport)
	tr := original.Clone()
	tr.Proxy = func(r *http.Request) (*url.URL, error) {
		if r.URL.Hostname() == quotaTestHost {
			return nil, nil
		}
		return original.Proxy(r)
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == quotaTestHost+":443" {
			addr = vendor.Listener.Addr().String()
		}
		return original.DialContext(ctx, network, addr)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	tr.TLSClientConfig = &tls.Config{RootCAs: roots}
	http.DefaultTransport = tr
	t.Cleanup(func() {
		http.DefaultTransport = original
		tr.CloseIdleConnections()
	})
}

func quotaTestNoLeak(t *testing.T, body []byte) {
	t.Helper()
	for _, marker := range []string{quotaTestPro, quotaTestMax, quotaTestRaw, quotaTestHost} {
		if bytes.Contains(body, []byte(marker)) {
			t.Error("quota surface leaked a fixture credential, endpoint or raw response marker")
		}
	}
}

func quotaTestRun(t *testing.T, run func(context.Context)) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx)
	}()
	stop := func() {
		cancel()
		quotaTestAwait(t, done, "report loop shutdown")
	}
	t.Cleanup(stop)
	return stop
}

func quotaTestAwait[T any](t *testing.T, ch <-chan T, event string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", event)
		var zero T
		return zero
	}
}

func quotaTestAdmin(t *testing.T, srv *httptest.Server, bearer string, admin bool) CredentialAdminView {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/model-credentials", nil)
	if err != nil {
		t.Fatal(err)
	}
	if admin {
		req.SetBasicAuth("admin", "pass")
	} else if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	quotaTestNoLeak(t, body)
	if !admin {
		if resp.StatusCode != http.StatusUnauthorized || bytes.Contains(body, []byte("quota_observations")) || bytes.Contains(body, []byte(p.CredentialIDPrefix+"-")) {
			t.Fatalf("non-admin credential read returned HTTP %d or disclosed credential facts", resp.StatusCode)
		}
		return CredentialAdminView{}
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("admin GET HTTP %d Cache-Control=%q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	var view CredentialAdminView
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	return view
}

func quotaTestReport(t *testing.T, view CredentialAdminView, id string) *p.CredentialReport {
	t.Helper()
	for _, entry := range view.Nodes {
		if entry.Node == id && entry.Report != nil {
			if _, err := time.Parse(time.RFC3339Nano, entry.ReportedAt); err != nil {
				t.Fatalf("invalid server report time: %v", err)
			}
			return entry.Report
		}
	}
	t.Fatalf("admin view has no accepted report for %s", id)
	return nil
}

func quotaTestGroupedObservations(t *testing.T, view CredentialAdminView, report *p.CredentialReport) {
	t.Helper()
	var count int
	for _, group := range view.Credentials {
		for _, grouped := range group.Quota {
			if grouped.Node != report.Node {
				continue
			}
			count++
			matched := false
			for _, obs := range report.QuotaObservations {
				if obs.CredentialID == group.ID && reflect.DeepEqual(obs, grouped.CredentialQuotaObservation) {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("admin group %s quota did not match the observation for node %s", group.ID, report.Node)
			}
		}
	}
	if count != len(report.QuotaObservations) {
		t.Fatalf("admin groups listed %d observations for node %s, want %d", count, report.Node, len(report.QuotaObservations))
	}
}

func quotaTestFresh(t *testing.T, observations []p.CredentialQuotaObservation, id, tier string, start time.Time, want []p.CredentialQuotaWindow) {
	t.Helper()
	for _, obs := range observations {
		if obs.CredentialID != id {
			continue
		}
		snap := obs.LastSuccess
		if obs.State != p.CredentialQuotaStateFresh || obs.Reason != "" || snap == nil ||
			snap.Tier != tier || snap.ObservedAt.Before(start) || snap.ObservedAt.After(obs.LastAttempt) ||
			obs.LastAttempt.After(time.Now()) {
			t.Fatalf("%s observation has invalid tier, state or times: %+v", tier, obs)
		}
		if len(snap.Windows) != len(want) {
			t.Fatalf("%s reported %d windows, want %d", tier, len(snap.Windows), len(want))
		}
		for i, got := range snap.Windows {
			expect := want[i]
			if got.Kind != expect.Kind || !reflect.DeepEqual(got.UsedRatio, expect.UsedRatio) {
				t.Fatalf("%s window %d has the wrong kind or usage ratio: %+v", tier, i, got)
			}
			if (got.ResetAt == nil) != (expect.ResetAt == nil) || got.ResetAt != nil && !got.ResetAt.Equal(*expect.ResetAt) {
				t.Fatalf("%s window %s reset = %v, want %v", tier, got.Kind, got.ResetAt, expect.ResetAt)
			}
		}
		return
	}
	t.Fatalf("%s credential has no quota observation", tier)
}

// These loops use default configuration and the real Server over HTTP.
// Git hosting uses the existing local claimable-issue fixture.
func TestCredentialQuotaE2E1195(t *testing.T) {
	models := quotaTestModels(t)
	start := time.Now()
	reset := start.Add(time.Hour).UTC().Truncate(time.Millisecond)
	var proCalls, maxCalls atomic.Int32
	var rateLimited atomic.Bool
	entered, release, released := make(chan struct{}), make(chan struct{}), make(chan struct{})
	quotaTestTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Host != quotaTestHost || r.TLS.ServerName != quotaTestHost ||
			r.URL.RequestURI() != "/api/monitor/usage/quota/limit" || r.Header.Get("Accept") != "application/json" {
			t.Error("incorrect provider quota request method, host, URI or Accept header")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case quotaTestPro:
			if proCalls.Add(1) == 1 {
				close(entered)
				select {
				case <-r.Context().Done():
					return
				case <-release:
					close(released)
				}
			}
			if rateLimited.Load() {
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprintf(w, `{"message":%q}`, quotaTestRaw)
				return
			}
			fmt.Fprintf(w, `{"success":true,"code":200,"data":{"level":"pro","account":%q,"limits":[{"type":"CREDIT_LIMIT","unit":3,"number":5,"percentage":42,"nextResetTime":%d},{"type":"CREDIT_LIMIT","unit":6,"number":1,"percentage":31}]}}`, quotaTestRaw, reset.UnixMilli())
		case quotaTestMax:
			maxCalls.Add(1)
			fmt.Fprintf(w, `{"success":true,"code":200,"data":{"level":"max","limits":[{"type":"TOKENS_LIMIT","unit":3,"number":5,"nextResetTime":%d}]}}`, reset.UnixMilli())
		default:
			t.Error("unexpected Authorization on provider quota request")
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))

	s, handler := credentialEnv(t, credentialIntakeTkn)
	posted := make(chan int, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != p.CredentialReportPath {
			handler.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("capture report: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		quotaTestNoLeak(t, body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		record := httptest.NewRecorder()
		handler.ServeHTTP(record, r)
		for name, values := range record.Header() {
			w.Header()[name] = values
		}
		w.WriteHeader(record.Code)
		_, _ = w.Write(record.Body.Bytes())
		posted <- record.Code
	}))
	t.Cleanup(srv.Close)

	cfg := node.Config{Server: srv.URL, Runtime: t.TempDir(), Models: models}
	runnerID := node.RunnerID(cfg.Runtime)
	client := node.NewClient(srv.URL, credentialRunnerToken, "", cfg.Runtime)
	stopRunner := quotaTestRun(t, func(ctx context.Context) { node.RunCredentialReport(ctx, cfg, client) })
	quotaTestAwait(t, entered, "Runner's blocked provider read")
	quotaTestClaimAndRenew(t, s, srv, client, runnerID)
	close(release)
	quotaTestAwait(t, released, "provider release before request expired")
	if status := quotaTestAwait(t, posted, "Runner report"); status != http.StatusOK {
		t.Fatalf("Runner report returned HTTP %d", status)
	}

	view := quotaTestAdmin(t, srv, "", true)
	report := quotaTestReport(t, view, runnerID)
	quotaTestGroupedObservations(t, view, report)
	if len(view.Credentials) != 3 || len(report.QuotaObservations) != 3 {
		t.Fatalf("want observations for all three service bindings, got %d groups, %d observations", len(view.Credentials), len(report.QuotaObservations))
	}
	ids := map[string]string{}
	for _, use := range report.Usages {
		if use.Scope == p.CredentialScopeDevice && use.Project == "" && len(use.Candidates) == 1 {
			ids[use.Role] = use.Candidates[0].Credential.ID
		}
	}
	proPiID, proClaudeID, maxID := ids[p.CredentialRoleLead], ids[p.CredentialRoleWorker], ids[p.CredentialRoleReviewer]
	// Credential IDs preserve the configured endpoint, while provider calls
	// are deduplicated by the actual key across these two trusted endpoints.
	if proPiID == "" || proClaudeID == "" || maxID == "" ||
		proPiID == proClaudeID || proPiID == maxID || proClaudeID == maxID {
		t.Fatalf("want three distinct binding IDs for the two endpoints and two keys, got %v", ids)
	}
	proWindows := []p.CredentialQuotaWindow{
		{Kind: p.CredentialQuotaWindowFiveHour, UsedRatio: new(0.42), ResetAt: &reset},
		{Kind: p.CredentialQuotaWindowWeekly, UsedRatio: new(0.31)},
	}
	quotaTestFresh(t, report.QuotaObservations, proPiID, p.CredentialQuotaTierPro, start, proWindows)
	quotaTestFresh(t, report.QuotaObservations, proClaudeID, p.CredentialQuotaTierPro, start, proWindows)
	quotaTestFresh(t, report.QuotaObservations, maxID, p.CredentialQuotaTierMax, start, []p.CredentialQuotaWindow{
		{Kind: p.CredentialQuotaWindowFiveHour, ResetAt: &reset},
	})
	for range 5 {
		if refresh := quotaTestAdmin(t, srv, "", true); !reflect.DeepEqual(refresh, view) {
			t.Fatal("admin refresh changed the latest accepted view")
		}
	}
	for _, bearer := range []string{"", credentialRunnerToken, credentialIntakeTkn} {
		quotaTestAdmin(t, srv, bearer, false)
	}
	if proCalls.Load() != 1 || maxCalls.Load() != 1 {
		t.Fatalf("Runner and admin refreshes caused %d Pro and %d Max requests, want one per key", proCalls.Load(), maxCalls.Load())
	}
	stopRunner()
	t.Log("Runner verified: claim and renewal during blocked TLS read, samples, same-key dedup, admin permissions, refresh counts")

	intakeCfg := intake.Config{Server: srv.URL, Model: models.Worker}
	reportIntake := func() []p.CredentialQuotaObservation {
		stop := quotaTestRun(t, func(ctx context.Context) { intake.RunCredentialReport(ctx, intakeCfg, credentialIntakeTkn) })
		if status := quotaTestAwait(t, posted, "Intake report"); status != http.StatusOK {
			t.Fatalf("Intake report returned HTTP %d", status)
		}
		current := quotaTestAdmin(t, srv, "", true)
		stop()
		if !reflect.DeepEqual(quotaTestReport(t, current, runnerID), report) {
			t.Fatal("Intake observation changed the Runner's last snapshot")
		}
		intakeReport := quotaTestReport(t, current, "intake")
		quotaTestGroupedObservations(t, current, intakeReport)
		return intakeReport.QuotaObservations
	}
	rateLimited.Store(true)
	failed := reportIntake()
	if len(failed) != 1 || failed[0].CredentialID != proClaudeID || failed[0].LastSuccess != nil ||
		failed[0].LastAttempt.Before(start) || failed[0].State != p.CredentialQuotaStateUnavailable ||
		failed[0].Reason != p.CredentialQuotaReasonRateLimited {
		t.Fatalf("want Intake's unavailable, redacted observation with no history, got %+v", failed)
	}
	t.Log("Intake verified: first 429 is reported with unknown history and without borrowing the Runner snapshot")
	rateLimited.Store(false)
	resumedAt := time.Now()
	recovered := reportIntake()
	if len(recovered) != 1 {
		t.Fatalf("Intake recovery reported %d observations, want one", len(recovered))
	}
	quotaTestFresh(t, recovered, proClaudeID, p.CredentialQuotaTierPro, resumedAt, proWindows)
	t.Log("Intake verified: a fresh snapshot appears after restart and provider recovery")
	rateLimited.Store(true)
	retained := reportIntake()
	if len(retained) != 1 || retained[0].CredentialID != proClaudeID ||
		retained[0].State != p.CredentialQuotaStateUnavailable || retained[0].Reason != p.CredentialQuotaReasonRateLimited ||
		!retained[0].LastAttempt.After(recovered[0].LastAttempt) || !reflect.DeepEqual(retained[0].LastSuccess, recovered[0].LastSuccess) {
		t.Fatalf("want the prior successful snapshot and its original time after Intake restarts and receives 429, got %+v", retained)
	}
	if proCalls.Load() != 4 || maxCalls.Load() != 1 {
		t.Fatalf("Runner and three Intake cycles caused %d Pro and %d Max requests", proCalls.Load(), maxCalls.Load())
	}
	t.Log("Intake verified: a later 429 retains the successful snapshot and its original observation time")
}

func quotaTestClaimAndRenew(t *testing.T, s *Server, srv *httptest.Server, client *node.Client, runnerID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	job, err := client.Claim(ctx, p.ClaimWork, true)
	if err != nil || job.Claim == "" || job.Project.Name != "demo" || job.Issue.ID != "t1" {
		t.Fatalf("claim while vendor blocked: claim present=%t issue=%s/%s err=%v", job.Claim != "", job.Project.Name, job.Issue.ID, err)
	}
	before := leaseUntil(s, job.Claim)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/v1/exec/tick", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+credentialRunnerToken)
	req.Header.Set("X-ClickVibe-Claim", job.Claim)
	req.Header.Set("X-ClickVibe-Runner-ID", runnerID)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !leaseUntil(s, job.Claim).After(before) {
		t.Fatalf("Runner lease was not extended while vendor was blocked: HTTP %d", resp.StatusCode)
	}
}
