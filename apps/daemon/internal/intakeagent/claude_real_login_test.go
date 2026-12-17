//go:build claude_integration

package intakeagent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// go test -tags claude_integration ./internal/intakeagent -run TestClaudeRealDiscussionLogin
// Use an installed CLI, an isolated synthetic profile, and a loopback Messages server.
func TestClaudeRealDiscussionLogin(t *testing.T) {
	bin, err := exec.LookPath("claude")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"login", "key", "provider"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/v1/messages" {
					http.NotFound(w, r)
					return
				}
				var input struct {
					Tools    []struct{ Name string } `json:"tools"`
					Messages json.RawMessage         `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
					return
				}
				if mode == "key" && r.Header.Get("x-api-key") != "offline-key" ||
					mode != "key" && r.Header.Get("Authorization") != "Bearer offline-"+mode {
					t.Error("CLI used wrong credential")
				}
				var tools []string
				for _, item := range input.Tools {
					tools = append(tools, item.Name)
				}
				if !slices.Contains(tools, "Read") || !slices.Contains(tools, "mcp__intake__inspect_repo") || slices.Contains(tools, "Bash") {
					t.Errorf("unexpected tools: %v", tools)
				}
				n := calls.Add(1)
				if n == 2 && !bytes.Contains(input.Messages, []byte("reply-1")) {
					t.Error("second model request lost the previous assistant message")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, line := range []string{
					fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_%d","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-6","stop_reason":null,"usage":{"input_tokens":10,"output_tokens":0}}}`, n),
					`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
					fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"reply-%d"}}`, n),
					`{"type":"content_block_stop","index":0}`,
					`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`,
					`{"type":"message_stop"}`,
				} {
					var event struct{ Type string }
					if err := json.Unmarshal([]byte(line), &event); err != nil {
						t.Error(err)
						return
					}
					fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Type, line)
				}
			}))
			defer srv.Close()
			dir := t.TempDir()
			login := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"offline-login","expiresAt":%d,"scopes":["user:inference","user:profile"],"subscriptionType":"max"}}`, time.Now().Add(time.Hour).UnixMilli())
			if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(login), 0600); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"CLAUDE_CONFIG_DIR": dir, "ANTHROPIC_BASE_URL": srv.URL}
			opts := PiOptions{Model: "claude-sonnet-4-6", WorkCacheDir: t.TempDir(), Timeout: 15 * time.Second}
			opts.Proxy.URL = "http://127.0.0.1:1"
			if mode == "key" {
				env["ANTHROPIC_API_KEY"] = "offline-key"
			}
			if mode == "provider" {
				env["ANTHROPIC_API_KEY"] = "ignored"
				env["TEAM_KEY"] = "offline-provider"
				opts.Connection = &ModelConnection{Protocol: "anthropic-messages", CredentialEnv: "TEAM_KEY", BaseURL: srv.URL}
			}
			a := NewClaudeAgent(opts, "", env)
			a.bin = writeSpecScript(t, "claude", fmt.Sprintf("#!/bin/sh\nexport PATH='%s' CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1\nexec '%s' \"$@\"\n", t.TempDir(), bin))
			req := leadTestRequest()
			var id string
			for i := 1; i <= 2; i++ {
				res, err := Discuss(t.Context(), a, req)
				if err != nil || res.NativeLead == nil || res.Reply != fmt.Sprintf("reply-%d", i) {
					t.Fatalf("turn %d: response=%q native=%v err=%v posts=%d", i, res.Reply, res.NativeLead != nil, err, calls.Load())
				}
				if i == 2 && id != res.NativeLead.ID {
					t.Fatal("CLI did not resume its discussion")
				}
				id = res.NativeLead.ID
				pattern := filepath.Join(opts.WorkCacheDir, "lead", res.NativeLead.Key, "claude", "projects", "*", id+".jsonl")
				if files, err := filepath.Glob(pattern); err != nil || len(files) != 1 {
					t.Fatalf("turn %d: native transcript count=%d, err=%v", i, len(files), err)
				}
			}
			if calls.Load() != 2 {
				t.Fatalf("model requests = %d, want 2", calls.Load())
			}
		})
	}
}
