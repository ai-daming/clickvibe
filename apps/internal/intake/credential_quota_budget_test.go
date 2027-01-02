package intake

// Regression for the reporting loop's operation budgets: the bootstrap and
// the submit each run under their own bounded operations context opened
// from the loop's lifetime ctx, while quota collection inherits the loop's
// lifetime ctx capped by the collector's own cycle budget. A slow bootstrap
// plus a slow provider whose total exceeds the old single shared budget
// must still reach the Server, and cancelling the loop must stop an
// in-flight collection instead of leaving it running detached.

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/credrecog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// quotaSlowTransport is the injected provider transport whose response
// arrives after a delay, or — when the request context ends first — as the
// context's error: the stand-in for a provider slower than the budget.
type quotaSlowTransport struct {
	delay    time.Duration
	started  chan struct{}
	start    sync.Once
	calls    atomic.Int32
	canceled atomic.Bool
}

func (t *quotaSlowTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.calls.Add(1)
	t.start.Do(func() { close(t.started) })
	select {
	case <-time.After(t.delay):
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":401,"msg":"invalid"}`)),
		}, nil
	case <-req.Context().Done():
		t.canceled.Store(true)
		return nil, req.Context().Err()
	}
}

// runQuotaBudgetLoop drives the real loop entry with the given collector;
// stop stops it and waits for the loop to return.
func runQuotaBudgetLoop(t *testing.T, cfg Config, token string, qc *credrecog.QuotaCollector) (stop func()) {
	t.Helper()
	client := intakeapi.NewClient(cfg.Server, token, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runCredentialReportLoop(ctx, cfg, token, client, qc)
		close(done)
	}()
	var stopped bool
	return func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("runCredentialReportLoop did not stop after context cancel")
		}
	}
}

// TestIntakeCredentialReportLoopBudgetSeparation: a slow bootstrap plus a
// slow provider whose combined time exceeds the old shared attempt budget
// must not starve the submit — the provider cycle is truncated by the
// collector's own budget and the report still reaches the Server with an
// honest unavailable observation, on a submit budget opened fresh.
func TestIntakeCredentialReportLoopBudgetSeparation(t *testing.T) {
	old := credentialReportOpsBudget
	credentialReportOpsBudget = 200 * time.Millisecond
	t.Cleanup(func() { credentialReportOpsBudget = old })

	const key = "sk-intake-budget-secret"
	const token = "intake-budget-token"
	clearCredentialEnv(t)
	intakeQuotaFixture(t, key)

	s, srv := newCredentialOpsServer(t, token)
	s.mu.Lock()
	s.quotaVersion = protocol.CredentialQuotaReportVersion
	s.bootstrapDelay = 120 * time.Millisecond
	s.mu.Unlock()

	tr := &quotaSlowTransport{delay: 400 * time.Millisecond, started: make(chan struct{})}
	qc := credrecog.NewQuotaCollectorWithTransport(tr).WithCycleBudget(150 * time.Millisecond)

	cfg := intakeQuotaConfig(srv.URL, t.TempDir())
	stop := runQuotaBudgetLoop(t, cfg, token, qc)
	deadline := time.Now().Add(5 * time.Second)
	for s.gotReports.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	stop()

	if s.gotReports.Load() == 0 {
		t.Fatal("the report never reached the Server despite fresh submit budget")
	}
	if tr.calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want one truncated attempt", tr.calls.Load())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lastReport.QuotaObservations) != 1 {
		t.Fatalf("observations = %+v, want one", s.lastReport.QuotaObservations)
	}
	o := s.lastReport.QuotaObservations[0]
	if o.State != protocol.CredentialQuotaStateUnavailable || o.LastSuccess != nil {
		t.Fatalf("observation = %+v, want unavailable with no snapshot", o)
	}
}

// TestIntakeCredentialReportLoopCancelStopsCollection: cancelling the loop
// stops an in-flight provider attempt — collection inherits the loop's
// lifetime ctx, nothing runs detached from the discussion path's shutdown.
func TestIntakeCredentialReportLoopCancelStopsCollection(t *testing.T) {
	const key = "sk-intake-cancel-secret"
	const token = "intake-cancel-token"
	clearCredentialEnv(t)
	intakeQuotaFixture(t, key)

	s, srv := newCredentialOpsServer(t, token)
	s.mu.Lock()
	s.quotaVersion = protocol.CredentialQuotaReportVersion
	s.mu.Unlock()

	// The provider blocks until its request context ends: the loop cancel
	// must reach it, not leave it waiting out the cycle budget.
	tr := &quotaSlowTransport{delay: 30 * time.Second, started: make(chan struct{})}
	qc := credrecog.NewQuotaCollectorWithTransport(tr).WithCycleBudget(20 * time.Second)

	cfg := intakeQuotaConfig(srv.URL, t.TempDir())
	stop := runQuotaBudgetLoop(t, cfg, token, qc)
	select {
	case <-tr.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the provider attempt never started")
	}
	stop()

	if !tr.canceled.Load() {
		t.Fatal("the in-flight provider attempt was not cancelled with the loop")
	}
	if s.gotReports.Load() != 0 {
		t.Fatal("a cancelled attempt must not submit a report")
	}
}
