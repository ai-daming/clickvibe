package node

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
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// slowQuotaTransport is the injected provider transport whose response
// arrives after a delay, or — when the request context ends first — as the
// context's error: the stand-in for a provider slower than the budget.
type slowQuotaTransport struct {
	delay    time.Duration
	started  chan struct{}
	start    sync.Once
	calls    atomic.Int32
	canceled atomic.Bool
}

func (t *slowQuotaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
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

// quotaBudgetFixture prepares the recognition fixture and the bootstrap so
// the loop's own report cycle carries one sendable BigModel credential.
func quotaBudgetFixture(t *testing.T, serverURL string, s *runnerCredentialServer) Config {
	t.Helper()
	const key = "sk-runner-budget-secret"
	clearRunnerCredentialEnv(t)
	runnerCredentialFixture(t, map[string]string{
		"models.json": `{"providers":{"zai-coding-cn":{"apiKey":"` + key + `"}}}`,
	})
	s.setBootstrap(protocol.CredentialBootstrap{
		Key:                []byte(strings.Repeat("K", 32)),
		QuotaReportVersion: protocol.CredentialQuotaReportVersion,
	})
	return Config{Server: serverURL, Models: protocol.Models{
		Lead: []string{"pi", "--provider", "zai-coding-cn", "-m", "zai-coding-cn/glm"},
	}}
}

// runQuotaBudgetLoop drives the real loop entry with the given collector
// and returns the stop function: the loop runs until stop is called.
func runQuotaBudgetLoop(t *testing.T, cfg Config, s *runnerCredentialServer, qc *credrecog.QuotaCollector) (stop func()) {
	t.Helper()
	client := NewClient(cfg.Server, runnerCredentialToken, "", cfg.Runtime)
	client.setRunner(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runCredentialReportLoop(ctx, cfg, client, qc)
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

// TestRunnerCredentialReportLoopBudgetSeparation: a slow bootstrap plus a
// slow provider whose combined time exceeds the old shared attempt budget
// must not starve the submit — the provider cycle is truncated by the
// collector's own budget and the report still reaches the Server with an
// honest unavailable observation, on a submit budget opened fresh.
func TestRunnerCredentialReportLoopBudgetSeparation(t *testing.T) {
	old := credentialReportOpsBudget
	credentialReportOpsBudget = 200 * time.Millisecond
	t.Cleanup(func() { credentialReportOpsBudget = old })

	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	// The bootstrap answers within its own budget but slowly: under the old
	// shared budget the elapsed bootstrap plus provider time would have
	// consumed the whole attempt context before the submit.
	s.serveEvents = append(s.serveEvents, func(w http.ResponseWriter, r *http.Request) bool {
		time.Sleep(120 * time.Millisecond)
		return false
	})
	cfg := quotaBudgetFixture(t, srv.URL, s)

	// The provider is slower than the shortened cycle budget: the attempt
	// is truncated, never inflating the submit budget.
	tr := &slowQuotaTransport{delay: 400 * time.Millisecond, started: make(chan struct{})}
	qc := credrecog.NewQuotaCollectorWithTransport(tr).WithCycleBudget(150 * time.Millisecond)

	stop := runQuotaBudgetLoop(t, cfg, s, qc)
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
	report := s.report()
	if len(report.QuotaObservations) != 1 {
		t.Fatalf("observations = %+v, want one", report.QuotaObservations)
	}
	o := report.QuotaObservations[0]
	if o.State != protocol.CredentialQuotaStateUnavailable || o.LastSuccess != nil {
		t.Fatalf("observation = %+v, want unavailable with no snapshot", o)
	}
}

// TestRunnerCredentialReportLoopCancelStopsCollection: cancelling the loop
// stops an in-flight provider attempt — collection inherits the loop's
// lifetime ctx, nothing runs on detached from the Runner's stop signal.
func TestRunnerCredentialReportLoopCancelStopsCollection(t *testing.T) {
	s, srv := newRunnerCredentialServer(t, runnerCredentialToken)
	cfg := quotaBudgetFixture(t, srv.URL, s)

	// The provider blocks until its request context ends: the loop cancel
	// must reach it, not leave it waiting out the cycle budget.
	tr := &slowQuotaTransport{delay: 30 * time.Second, started: make(chan struct{})}
	qc := credrecog.NewQuotaCollectorWithTransport(tr).WithCycleBudget(20 * time.Second)

	stop := runQuotaBudgetLoop(t, cfg, s, qc)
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
