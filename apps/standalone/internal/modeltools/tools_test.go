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
