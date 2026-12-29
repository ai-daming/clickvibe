package modeltools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestOnlyCurrentToolsAreEnabled(t *testing.T) {
	h := Handler{Definitions: []Definition{{Name: "cv_draft", Schema: json.RawMessage(`{"type":"object"}`)}}}
	url := "http://127.0.0.1:1/mcp/turn"
	args, env, _, cleanup, err := h.advertise([]string{"codex", "exec", "--sandbox", "read-only", "-"}, t.TempDir(), url)
	defer cleanup()
	cmd := strings.Join(args, " ")
	if err != nil || len(env) != 0 || !strings.Contains(cmd, url) || !strings.Contains(cmd, `mcp_servers.clickvibe.tools.cv_draft.approval_mode="approve"`) || !strings.HasSuffix(cmd, "exec --sandbox read-only -") || strings.Contains(cmd, "cv_approve") || strings.Contains(cmd, "default_tools_approval_mode") {
		t.Fatal(cmd, err)
	}
	dir := t.TempDir()
	args, env, _, remove, err := h.advertise([]string{"pi", "--tools", "read", "-p"}, dir, url)
	defer remove()
	if err != nil || len(env) != 2 || !strings.HasSuffix(strings.Join(args, " "), "--tools read,cv_draft -p") {
		t.Fatal(args, err)
	}
	if _, err := os.Stat(args[2]); err != nil {
		t.Fatal(err)
	}
	remove()
	if _, err := os.Stat(args[2]); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestOnlyToolRequestsInvoke(t *testing.T) {
	count := 0
	h := Handler{Call: func(id, name string, args json.RawMessage) Result { count++; return Reply("ok", nil) }}
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_talk"}}`
	for _, tc := range []struct {
		body, origin string
		status       int
	}{
		{call, "https://example.org", 403}, {call + call, "", 400}, {`{"jsonrpc":"2.0","method":"tools/call"}`, "", 202},
		{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, "", 200},
		{call, "", 200},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if count != 1 {
		t.Fatal(count)
	}
}

func TestClaudeAdvertise(t *testing.T) {
	defs := []Definition{{Name: "cv_talk"}, {Name: "cv_approve"}, {Name: "cv_changes"}, {Name: "cv_wait"}}
	h := Handler{Definitions: defs}
	dir := t.TempDir()
	args, env, _, cleanup, err := h.advertise([]string{"/usr/local/bin/claude", "-p", "hello"}, dir, "http://127.0.0.1:1/mcp/turn")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if len(env) != 0 {
		t.Fatal("env set", env)
	}
	i := 0
	for j, a := range args {
		if a == "--strict-mcp-config" {
			i = j
		}
	}
	if i == 0 {
		t.Fatal("missing --strict-mcp-config")
	}
	if !strings.HasPrefix(strings.Join(args[i+1:], " "), "-p hello") {
		t.Fatal("prefix not terminated", args)
	}
	want := []string{"--mcp-config", "", "--allowedTools", "mcp__clickvibe__cv_talk", "mcp__clickvibe__cv_approve", "mcp__clickvibe__cv_changes", "mcp__clickvibe__cv_wait", "--strict-mcp-config"}
	if len(args) != 1+len(want)+2 {
		t.Fatal("unexpected args", args)
	}
	for j, w := range want {
		if w != "" && args[1+j] != w {
			t.Fatal(args)
		}
	}
	path := args[2]
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	srv := cfg.MCPServers["clickvibe"]
	if srv.Type != "http" || srv.URL != "http://127.0.0.1:1/mcp/turn" {
		t.Fatalf("%+v", cfg)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Fatal(fi.Mode())
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("config not removed")
	}
}

func TestClaudeAdvertiseErrors(t *testing.T) {
	h := Handler{Definitions: []Definition{{Name: "cv_ok"}}}

	tests := []struct {
		tools string
	}{
		{"cv_*"},
		{"cv_ok,Bash"},
		{"Other"},
	}
	for _, tt := range tests {
		h.Definitions[0].Name = tt.tools
		dir := t.TempDir()
		_, _, _, cleanup, err := h.advertise([]string{"claude", "-p"}, dir, "http://127.0.0.1:1/mcp/turn")
		if err == nil {
			t.Errorf("advertise(%q): expected error", tt.tools)
		}
		cleanup()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Errorf("advertise(%q): ReadDir error: %v", tt.tools, err)
		}
		if len(entries) != 0 {
			t.Errorf("advertise(%q): expected empty dir, got %d entries", tt.tools, len(entries))
		}
	}

	h.Definitions[0].Name = "cv_ok"
	_, _, _, cleanup, err := h.advertise([]string{"claude", "-p"}, t.TempDir()+"/missing", "http://127.0.0.1:1/mcp/turn")
	if err == nil {
		t.Error("advertise with missing dir: expected error")
	}
	cleanup()
}

// Native tool notifications decode the CLI-visible report into the Tool
// callback without losing raw args/result bytes, timing or named gaps; the
// legacy command notification keeps its callback and the pending inbox
// header still rides the response.
func TestToolNotificationDecodingAndCallbacks(t *testing.T) {
	var got ToolReport
	toolCalls, commandCalls := 0, 0
	h := Handler{
		Tool: func(r ToolReport) bool {
			toolCalls++
			got = r
			return true
		},
		Command: func(command, stage, output string) bool {
			commandCalls++
			if command != "go test ./..." || stage != "failed" || output != "timeout" {
				t.Fatalf("legacy command callback wrong: %q %q %q", command, stage, output)
			}
			return true
		},
	}
	body := `{"jsonrpc":"2.0","method":"notifications/clickvibe/tool","params":{"stage":"failed","tool":"bash","call_id":"c1","parent_call_id":"p0","source":"pi-extension","args":{"command":"go test ./...","timeout":30},"result":{"content":[{"type":"text","text":"boom"}],"isError":true},"is_error":true,"duration_ms":42,"duration_source":"cli","full_output":"complete output","full_output_error":"partial","gaps":["full output read failed"]}}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	if rec.Code != http.StatusAccepted || rec.Header().Get("ClickVibe-Inbox") != "pending" {
		t.Fatalf("tool notification status/header: %d %v", rec.Code, rec.Header())
	}
	if toolCalls != 1 || commandCalls != 0 {
		t.Fatalf("tool callback count: tool=%d command=%d", toolCalls, commandCalls)
	}
	if got.Stage != "failed" || got.Tool != "bash" || got.CallID != "c1" || got.ParentCallID != "p0" || got.Source != "pi-extension" {
		t.Fatalf("tool report fields: %+v", got)
	}
	if string(got.Args) != `{"command":"go test ./...","timeout":30}` || string(got.Result) != `{"content":[{"type":"text","text":"boom"}],"isError":true}` {
		t.Fatalf("raw args/result not preserved: args=%s result=%s", got.Args, got.Result)
	}
	if got.IsError == nil || !*got.IsError || got.DurationMS == nil || *got.DurationMS != 42 || got.DurationSource != "cli" {
		t.Fatalf("timing/error meta: %+v", got)
	}
	if got.FullOutput == nil || *got.FullOutput != "complete output" || got.FullOutputError != "partial" || len(got.Gaps) != 1 {
		t.Fatalf("full output/gaps: %+v", got)
	}

	legacy := `{"jsonrpc":"2.0","method":"notifications/clickvibe/command","params":{"command":"go test ./...","stage":"failed","output":"timeout"}}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(legacy)))
	if rec.Code != http.StatusAccepted || rec.Header().Get("ClickVibe-Inbox") != "pending" || commandCalls != 1 || toolCalls != 1 {
		t.Fatalf("legacy notification: code=%d header=%v command=%d tool=%d", rec.Code, rec.Header(), commandCalls, toolCalls)
	}

	unknown := `{"jsonrpc":"2.0","method":"notifications/clickvibe/other","params":{}}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(unknown)))
	if rec.Code != http.StatusAccepted || commandCalls != 1 || toolCalls != 1 {
		t.Fatalf("unknown notification handled: %d %d %d", rec.Code, commandCalls, toolCalls)
	}
}

// A multi-megabyte raw result is a normal tool report, not a rejected body:
// the loopback endpoint's bound covers the CLI-visible output it carries.
func TestToolNotificationAcceptsLargeRawResult(t *testing.T) {
	long := strings.Repeat("x", 3<<20)
	var got ToolReport
	h := Handler{Tool: func(r ToolReport) bool { got = r; return false }}
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": "notifications/clickvibe/tool",
		"params": map[string]any{
			"stage": "completed", "tool": "bash", "call_id": "big", "source": "pi-extension",
			"args": map[string]any{"command": "cat big"}, "result": map[string]any{"content": []map[string]any{{"type": "text", "text": long}}},
		},
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body))))
	if rec.Code != http.StatusAccepted || !strings.Contains(string(got.Result), long) {
		t.Fatalf("large result rejected or truncated: code=%d result len=%d", rec.Code, len(got.Result))
	}
	if rec.Header().Get("ClickVibe-Inbox") != "" {
		t.Fatal("returning false must not set the inbox hint")
	}
}
