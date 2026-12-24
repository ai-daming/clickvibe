package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// compactClock matches the compact activity rendering: the bare clock time
// within the observed day, or month-day plus clock time across midnight.
var compactClock = regexp.MustCompile(`^(?:\d{2}:\d{2}|\d{2}-\d{2} \d{2}:\d{2})$`)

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
	ui, err := connector.New(desk, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(desk.Handler("exec-key", "admin", "console-key", ui))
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
		prog := report.Progress
		if prog == nil || prog.NeedsAction || prog.Stage == "" ||
			strings.Contains(prog.Pulse, "最近活跃") || strings.Contains(prog.Pulse, "未知") {
			t.Fatalf("missing business pulse for the active tool: %+v", prog)
		}
		// The activity time renders exactly once, in the compact ActiveAt
		// field; the Pulse sentence stays time-free and the verbose
		// timezone format never appears anywhere in the summary.
		if !compactClock.MatchString(prog.ActiveAt) {
			t.Fatalf("missing compact ActiveAt for the active tool: %+v", prog)
		}
		if !strings.Contains(prog.Pulse, "1 人进行中") {
			t.Fatalf("pulse must count the running member: %+v", prog)
		}
		// The running lead projects into the sanitized member list: role,
		// state and the whitelisted activity label, nothing else.
		if len(prog.Members) != 1 {
			t.Fatalf("expected the running member in the progress summary: %+v", prog)
		}
		mp := prog.Members[0]
		if mp.Role != "lead" || mp.ID != "lead" || mp.State != "running" || mp.Activity != "curl" {
			t.Fatalf("unexpected progress member: %+v", mp)
		}
		business := prog.Stage + prog.Pulse + prog.ActiveAt + mp.Role + mp.ID + mp.State + mp.Activity
		for _, hidden := range []string{"curl -fsS", "private-canary", job.Claim, job.Branch, job.Head, "console-key", "exec-key", "(UTC"} {
			if hidden != "" && strings.Contains(business, hidden) {
				t.Fatalf("engineering data in progress summary: %s", business)
			}
		}
		close(release)
		<-done
		if runErr != nil {
			t.Fatal(runErr)
		}
		verifyArchivedRun(t, get, query, p.RunSession(job.Claim))
		return
	}
	t.Fatal("no live progress before command finished", scanner.Err())
}

// Re-read the very same run after the final result has released its lease.
// No synthetic events or decision fixtures stand in for the runner here.
func verifyArchivedRun(t *testing.T, get func(string) *http.Response, query, session string) {
	t.Helper()
	filters := query + "&kind=model_in&agent=lead&session=" + session + "&since=2000-01-01T00:00:00Z&limit=1"
	resp := get("/api/logs" + filters)
	defer resp.Body.Close()
	var list struct{ Events []p.Event }
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil || len(list.Events) != 1 {
		t.Fatalf("filtered logs: %d events, err %v", len(list.Events), err)
	}
	event := list.Events[0]
	if event.Kind != "model_in" || event.Agent != "lead" || event.Session != session {
		t.Fatalf("incorrect archived event: %s %s %s", event.Kind, event.Agent, event.Session)
	}
	export := get("/api/logs/export" + filters)
	defer export.Body.Close()
	dec := json.NewDecoder(export.Body)
	var row p.Event
	if !strings.HasPrefix(export.Header.Get("Content-Type"), "application/x-ndjson") || dec.Decode(&row) != nil || !reflect.DeepEqual(event, row) || dec.Decode(&row) != io.EOF {
		t.Fatal("NDJSON must contain exactly the visible event")
	}
	report := get("/api/logs/collaboration" + query)
	defer report.Body.Close()
	var view struct {
		ActiveSession string `json:"active_session"`
		Recap         struct {
			Phase     map[string]int64 `json:"phase_ms"`
			Rounds    int              `json:"model_rounds"`
			Watchdog  *int             `json:"watchdog_terminations"`
			Rotations *int             `json:"context_rotations"`
			Breaks    *int             `json:"circuit_breaks"`
		}
	}
	if err := json.NewDecoder(report.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	recap := view.Recap
	if view.ActiveSession != "" || recap.Phase["lead"] <= 0 || recap.Rounds != 1 {
		t.Fatalf("wrong recap after release: %+v", view)
	}
	for _, count := range []*int{recap.Watchdog, recap.Rotations, recap.Breaks} {
		if count == nil || *count != 0 {
			t.Fatalf("expected explicit zero guardrail counts: %+v", recap)
		}
	}
}
