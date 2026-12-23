package node

// #806: the Runner result summary is what the Server persists for a failed
// pause or an automatic wait, and later shows to the user after retries are
// exhausted. A long Team failure must keep the failure phase at the head and
// the actual exit cause at the tail inside the bounded, redacted summary;
// an automatic wait result keeps its phase-and-cause summary unchanged.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func executeIssue806(t *testing.T, token string, run RunTeam) (p.Result, error) {
	t.Helper()
	var mu sync.Mutex
	var posted p.Result
	postedOK := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/result" {
			var res p.Result
			if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
				t.Errorf("decode posted result: %v", err)
			}
			mu.Lock()
			posted, postedOK = res, true
			mu.Unlock()
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	runtime := t.TempDir()
	cfg := Config{Server: srv.URL, Runtime: runtime}
	j := p.Job{Claim: strings.Repeat("ab", 24), Project: p.Project{Name: "demo", Path: t.TempDir()}, Issue: p.Issue{ID: "806"}}
	err := Execute(context.Background(), cfg, token, j, run)
	mu.Lock()
	defer mu.Unlock()
	if !postedOK {
		t.Fatalf("Execute posted no result")
	}
	return posted, err
}

func TestIssue806RunnerFailureSummaryKeepsPhaseAndTailCause(t *testing.T) {
	const token = "tok-issue806-service-secret"
	const secret = "sk-issue806nodesecret"
	const bodyMarker = "ISSUE806-BODY-MARKER"
	longErr := fmt.Errorf("team lead phase: lead turn: phase model-call: codex: %s%s %s%s%s",
		strings.Repeat("prompt-body-reconnect ", 40), bodyMarker, token, strings.Repeat("q", 500),
		" Authorization: Bearer "+secret+" workspace routing discovery timed out")
	posted, err := executeIssue806(t, token, func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error) {
		return p.Result{}, longErr
	})
	if err == nil {
		t.Fatalf("a failed team run must surface its error")
	}
	if posted.Status != "failed" {
		t.Fatalf("Runner must report failed: %+v", posted)
	}
	summary := posted.Summary
	if !strings.HasPrefix(summary, "execution: ") {
		t.Fatalf("failed summary must keep the execution label: %q", summary)
	}
	for _, want := range []string{"phase model-call:", "workspace routing discovery timed out"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("failed summary lost %q: %q", want, summary)
		}
	}
	for _, forbidden := range []string{bodyMarker, secret, token} {
		if strings.Contains(summary, forbidden) {
			t.Fatalf("failed summary leaked %q: %q", forbidden, summary)
		}
	}
	if strings.ContainsAny(summary, "\r\n") {
		t.Fatalf("failed summary must stay single-line: %q", summary)
	}
	if n := len([]rune(summary)); n > 400 {
		t.Fatalf("failed summary must stay within the diagnostic bound, got %d runes: %q", n, summary)
	}
}

func TestIssue806RunnerReportsWaitSummaryWithPhaseAndCause(t *testing.T) {
	retryAt := time.Now().Add(10 * time.Minute).UTC().Truncate(time.Second)
	waitSummary := "模型服务暂时不可用，本次执行已自动暂停，无需人工介入。\n原因：phase model-call: codex: workspace routing discovery timed out\n已写入执行记录的过程与结论会保留。"
	posted, err := executeIssue806(t, "tok-issue806-wait", func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error) {
		return p.Result{Status: "wait", Summary: waitSummary, RetryAt: retryAt}, nil
	})
	if err != nil {
		t.Fatalf("a wait result must finish the claim cleanly: %v", err)
	}
	if posted.Status != "wait" || posted.Summary != waitSummary || !posted.RetryAt.Equal(retryAt) {
		t.Fatalf("Runner must report the Team wait result unchanged: %+v", posted)
	}
	if !strings.Contains(posted.Summary, "phase model-call:") || !strings.Contains(posted.Summary, "workspace routing discovery timed out") {
		t.Fatalf("wait summary lost phase or actual cause: %q", posted.Summary)
	}
}

func TestIssue806ExecutionFailureSummaryShortAndRedacted(t *testing.T) {
	short := errors.New("team lead phase: lead turn: phase model-call: codex: workspace routing discovery timed out")
	if got, want := executionFailureSummary(short, "tok"), "execution: "+short.Error(); got != want {
		t.Fatalf("short failure summary = %q, want %q", got, want)
	}
	const token = "tok-issue806-secret"
	got := executionFailureSummary(errors.New("phase model-call: codex: token "+token+" Authorization: Bearer sk-issue806secret workspace routing discovery timed out"), token)
	for _, forbidden := range []string{token, "sk-issue806secret"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("failure summary leaked %q: %q", forbidden, got)
		}
	}
	if !strings.Contains(got, "phase model-call:") || !strings.Contains(got, "workspace routing discovery timed out") {
		t.Fatalf("failure summary lost phase or cause: %q", got)
	}
}
