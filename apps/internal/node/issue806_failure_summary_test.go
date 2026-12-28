package node

// #806: a long Team failure keeps the failure phase at the head and the
// actual exit cause at the tail of the bounded, redacted summary.
// #870: the Runner archives and posts wait facts supplied by the Team.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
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
	var archived p.Result
	postedOK := false
	archivedOK := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/exec/event":
			var event p.Event
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
				t.Errorf("decode event: %v", err)
			}
			if event.ID == "node.finish" {
				var res p.Result
				if err := json.Unmarshal([]byte(event.Text), &res); err != nil {
					t.Errorf("decode archived result: %v", err)
				}
				mu.Lock()
				archived, archivedOK = res, true
				mu.Unlock()
			}
		case "/api/v1/exec/result":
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
	if !archivedOK || !reflect.DeepEqual(archived, posted) {
		t.Fatalf("Execute archive must match the posted result: archived=%+v posted=%+v", archived, posted)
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

func TestRunnerArchivesAndPostsWaitResult(t *testing.T) {
	retryAt := time.Now().Add(10 * time.Minute).UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name string
		want p.Result
	}{
		{
			name: "legacy",
			want: p.Result{Status: "wait", Summary: "模型服务暂时不可用，本次执行已自动暂停，无需人工介入。", RetryAt: retryAt},
		},
		{
			name: "structured",
			want: p.Result{
				Status:  "wait",
				Summary: "模型服务暂时不可用。\n已写入执行记录的过程与结论会保留。",
				RetryAt: retryAt,
				Wait:    &p.WaitFailure{Stage: p.WaitStageModelService, Reason: "phase model-call: codex: workspace routing discovery timed out"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posted, err := executeIssue806(t, "tok-issue806-wait", func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error) {
				return tc.want, nil
			})
			if err != nil {
				t.Fatalf("a wait result must finish the claim cleanly: %v", err)
			}
			if !reflect.DeepEqual(posted, tc.want) {
				t.Fatalf("Runner must post the Team result unchanged: posted=%+v want=%+v", posted, tc.want)
			}
		})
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

func TestIssue806ExecutionFailureSummarySanitizesExecutionSecrets(t *testing.T) {
	runtime := "/home/agent/.local/clickvibe/runtime/" + strings.Repeat("ab", 24)
	server := "https://runner.internal.example:8443"
	claim := strings.Repeat("cd", 24)
	token := "tok-issue806-merge-secret"
	secret := "sk-issue806-merge-tail-secret"
	longErr := fmt.Errorf("phase model-call: %s %s %s %s %s Authorization: Bearer %s workspace routing discovery timed out",
		runtime, server, claim, token, strings.Repeat("padding ", 60), secret)
	got := executionFailureSummary(longErr, runtime, server, claim, token)
	if n := len([]rune(got)); n > 400 {
		t.Fatalf("execution summary must stay within 400 runes, got %d: %q", n, got)
	}
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("execution summary must stay single-line: %q", got)
	}
	for _, want := range []string{"execution: ", "phase model-call:", "workspace routing discovery timed out"} {
		if !strings.Contains(got, want) {
			t.Fatalf("execution summary lost %q: %q", want, got)
		}
	}
	for _, forbidden := range []string{runtime, server, claim, token, secret} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("execution summary leaked %q: %q", forbidden, got)
		}
	}
}

func TestIssue806ExecuteFailureSummarySanitizesRuntimeServerClaimToken(t *testing.T) {
	const token = "tok-issue806-execute-secret"
	claim := strings.Repeat("cd", 24)
	runtime := t.TempDir()
	var posted p.Result
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/result" {
			if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
				t.Errorf("decode posted result: %v", err)
			}
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	longErr := fmt.Errorf("phase model-call: %s %s %s %s %s Authorization: Bearer sk-issue806-execute-tail workspace routing discovery timed out",
		runtime, srv.URL, claim, token, strings.Repeat("padding ", 60))
	err := Execute(context.Background(), Config{Server: srv.URL, Runtime: runtime}, token,
		p.Job{Claim: claim, Project: p.Project{Name: "demo", Path: t.TempDir()}, Issue: p.Issue{ID: "806"}},
		func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error) {
			return p.Result{}, longErr
		})
	if err == nil {
		t.Fatalf("failed run must surface its error")
	}
	if posted.Status != "failed" || posted.Summary == "" {
		t.Fatalf("failed result was not archived/posted: %+v", posted)
	}
	for _, want := range []string{"execution: ", "phase model-call:", "workspace routing discovery timed out"} {
		if !strings.Contains(posted.Summary, want) {
			t.Fatalf("posted summary lost %q: %q", want, posted.Summary)
		}
	}
	for _, forbidden := range []string{runtime, srv.URL, claim, token, "sk-issue806-execute-tail"} {
		if strings.Contains(posted.Summary, forbidden) {
			t.Fatalf("posted summary leaked %q: %q", forbidden, posted.Summary)
		}
	}
}

func TestRunnerTransientExecutionWait(t *testing.T) {
	posted, err := executeIssue806(t, "tok-transient", func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error) {
		return p.Result{}, &serverFailure{msg: "project temporarily unavailable", transient: true}
	})
	if err != nil || posted.Status != "wait" || posted.Wait == nil || posted.Wait.Stage != p.WaitStageProjectStateRead {
		t.Fatalf("%+v %v", posted, err)
	}
}
