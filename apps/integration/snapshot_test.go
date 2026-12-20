package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// Hold a real cv_exec call across a normal Runner renewal. The model CLI is
// scripted, but the tool endpoint, lease, stream and console reads are real.
func TestLiveTeamProgress(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	pr := repo(t)
	desk, _ := open(t, pr, t.TempDir())
	issue, err := desk.Create(ctx, pr.Name, "Progress", "Inspect command", "progress")
	if err != nil {
		t.Fatal(err)
	}
	job, err := desk.Claim(ctx)
	if err != nil || job.Claim == "" {
		t.Fatal("claim", err)
	}
	srv := httptest.NewServer(desk.Handler("exec-key", "admin", "console-key", http.NotFoundHandler()))
	defer srv.Close()
	query := "?project=" + url.QueryEscape(pr.Name) + "&issue=" + url.QueryEscape(issue.ID)
	get := func(path string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("admin", "console-key")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			t.Fatalf("%s: %s", path, resp.Status)
		}
		return resp
	}
	stream := get("/api/events/stream" + query)
	defer stream.Body.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer gate.Close()
	lead := fake(t, t.TempDir(), "lead", fmt.Sprintf(`cat >/dev/null
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "$1" "$CLICKVIBE_MCP" >/dev/null; }
call '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_exec","arguments":{"command":"curl -fsS --noproxy 127.0.0.1 %s/private-canary"}}}'
call '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_no_changes","arguments":{"summary":"done"}}}'
`, gate.URL))
	cfg := node.Config{Server: srv.URL, Runtime: t.TempDir(), Models: p.Models{
		Lead: lead, Worker: []string{"false"}, Reviewer: []string{"false"}, ShellFallback: lead,
		MaxRunSeconds: 120, NoProgressSeconds: 60,
	}}
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = node.Execute(ctx, cfg, "exec-key", job, team.Dispatch)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-entered:
	case <-done:
		t.Fatalf("team exited before tool call: %v", runErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	scanner := bufio.NewScanner(stream.Body)
	for scanner.Scan() {
		if !strings.HasPrefix(scanner.Text(), "data:") || !strings.Contains(scanner.Text(), `"update"`) {
			continue
		}
		resp := get("/api/logs/collaboration" + query)
		var report struct {
			Snapshot    *p.TeamSnapshot
			Progress    *p.ProgressSummary
			LatestEvent struct{ Kind string } `json:"latest_event"`
		}
		err := json.NewDecoder(resp.Body).Decode(&report)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		s := report.Snapshot
		if s == nil {
			continue
		}
		if s.LimitSeconds != 120 || s.WatchdogSeconds != 60 || s.UsedSeconds <= 0 || s.Paused || len(s.Members) != 1 || report.LatestEvent.Kind != "command" {
			t.Fatalf("unexpected in-flight report: %+v, event %q", s, report.LatestEvent.Kind)
		}
		m := s.Members[0]
		if m.ID != "lead" || m.State != "running" || !m.ToolActive || m.Activity != "curl" || m.ElapsedSeconds <= 0 || m.ContextBytes <= 0 {
			t.Fatalf("unexpected active member: %+v", m)
		}
		if report.Progress == nil || report.Progress.NeedsAction || report.Progress.Stage == "" ||
			!strings.Contains(report.Progress.Pulse, "最近活跃") || strings.Contains(report.Progress.Pulse, "未知") {
			t.Fatalf("missing business pulse for the active tool: %+v", report.Progress)
		}
		business := report.Progress.Stage + report.Progress.Pulse
		for _, hidden := range []string{"curl", "private-canary", job.Claim, job.Branch, job.Head, "console-key", "exec-key"} {
			if hidden != "" && strings.Contains(business, hidden) {
				t.Fatalf("engineering data in progress summary: %s", business)
			}
		}
		close(release)
		<-done
		if runErr != nil {
			t.Fatal(runErr)
		}
		return
	}
	t.Fatal("no live progress before command finished", scanner.Err())
}
