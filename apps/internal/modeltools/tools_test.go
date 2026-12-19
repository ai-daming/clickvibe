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
	args, env, cleanup, err := h.advertise([]string{"codex", "exec", "--sandbox", "read-only", "-"}, t.TempDir(), url)
	defer cleanup()
	cmd := strings.Join(args, " ")
	if err != nil || len(env) != 0 || !strings.Contains(cmd, url) || !strings.Contains(cmd, `mcp_servers.clickvibe.tools.cv_draft.approval_mode="approve"`) || !strings.HasSuffix(cmd, "exec --sandbox read-only -") || strings.Contains(cmd, "cv_approve") || strings.Contains(cmd, "default_tools_approval_mode") {
		t.Fatal(cmd, err)
	}
	dir := t.TempDir()
	args, env, remove, err := h.advertise([]string{"pi", "--tools", "read", "-p"}, dir, url)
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
	args, env, cleanup, err := h.advertise([]string{"/usr/local/bin/claude", "-p", "hello"}, dir, "http://127.0.0.1:1/mcp/turn")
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
		_, _, cleanup, err := h.advertise([]string{"claude", "-p"}, dir, "http://127.0.0.1:1/mcp/turn")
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
	_, _, cleanup, err := h.advertise([]string{"claude", "-p"}, t.TempDir()+"/missing", "http://127.0.0.1:1/mcp/turn")
	if err == nil {
		t.Error("advertise with missing dir: expected error")
	}
	cleanup()
}
