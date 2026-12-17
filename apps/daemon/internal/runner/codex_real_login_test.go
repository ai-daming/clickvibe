package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

// Use the installed CLI against a loopback Responses endpoint. No user
// configuration, real API keys or external model calls are needed.
func TestCodexRealDiscussionHandoff(t *testing.T) {
	bin := os.Getenv("CLICKVIBE_TEST_CODEX_BIN")
	if bin == "" {
		t.Skip("set CLICKVIBE_TEST_CODEX_BIN to exercise the installed CLI")
	}
	for _, mode := range []string{"login", "carried", "provider", "configured"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CODEX_HOME", dir)
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CODEX_ACCESS_TOKEN", "")
			binDir := t.TempDir()
			abs, err := filepath.Abs(bin)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(abs, filepath.Join(binDir, "codex")); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+":/usr/bin:/bin")
			for _, name := range []string{"NO_PROXY", "no_proxy"} {
				t.Setenv(name, "127.0.0.1,localhost")
			}
			for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
				t.Setenv(name, "http://127.0.0.1:1")
			}
			t.Setenv("OPENAI_API_KEY", "")
			t.Setenv("OPENAI_BASE_URL", "")
			t.Setenv("CODEX_API_KEY", "")
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/responses" {
					http.NotFound(w, r)
					return
				}
				if r.Header.Get("Authorization") != "Bearer offline-"+mode {
					t.Errorf("%s did not use its own credential", mode)
				}
				n := calls.Add(1)
				if n == 3 {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
					}
					if !bytes.Contains(body, []byte("reply-2")) {
						t.Error("missing previous reply in resumed context")
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				item := map[string]any{
					"type": "message", "id": fmt.Sprintf("msg_%d", n), "role": "assistant",
					"status": "completed", "phase": "final_answer",
					"content": []any{map[string]any{"type": "output_text", "text": fmt.Sprintf("reply-%d", n), "annotations": []string{}}},
				}
				reply := map[string]any{"id": fmt.Sprintf("resp_%d", n), "object": "response", "status": "completed", "output": []any{item}}
				for _, ev := range []string{"response.created", "response.output_item.added", "response.output_item.done", "response.completed"} {
					body, err := json.Marshal(map[string]any{"type": ev, "response": reply, "item": item, "output_index": 0})
					if err != nil {
						t.Error(err)
						return
					}
					fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, body)
				}
			}))
			defer srv.Close()
			write := func(file, data string) {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			opts := intakeagent.PiOptions{Model: "gpt-5.4", WorkCacheDir: t.TempDir(), Timeout: 25 * time.Second}
			write("auth.json", `{"auth_mode":"apikey","OPENAI_API_KEY":"offline-login"}`)
			write("config.toml", fmt.Sprintf("openai_base_url=%q\n", srv.URL))
			switch mode {
			case "carried":
				t.Setenv("CODEX_API_KEY", "offline-carried")
				t.Setenv("OPENAI_BASE_URL", srv.URL)
			case "provider":
				t.Setenv("TEAM_KEY", "offline-provider")
				t.Setenv("OPENAI_API_KEY", "wrong")
				opts.Connection = &intakeagent.ModelConnection{Protocol: "openai-responses", CredentialEnv: "TEAM_KEY", BaseURL: srv.URL}
			case "configured":
				write("config.toml", fmt.Sprintf("model_provider = 'team'\n[model_providers.team]\nname='team'\nwire_api='responses'\nbase_url=%q\nenv_key='TEAM_KEY'\n", srv.URL))
				t.Setenv("TEAM_KEY", "offline-configured")
				t.Setenv("OPENAI_API_KEY", "competing")
				t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1")
			}
			a := intakeagent.NewCodexAgent(opts, "")

			req := intakeagent.Request{ConversationID: "topic", Repo: "owner/repo", BaseBranch: "main"}
			first, key := "", ""
			for i := 1; i <= 2; i++ {
				res, err := intakeagent.Discuss(t.Context(), a, req)
				if err != nil || res.NativeLead == nil || res.Reply != fmt.Sprintf("reply-%d", i) {
					t.Fatalf("turn %d: reply=%q native=%v err=%v posts=%d", i, res.Reply, res.NativeLead != nil, err, calls.Load())
				}
				if i == 2 && first != res.NativeLead.ID {
					t.Fatal("CLI did not resume its discussion")
				}
				first, key = res.NativeLead.ID, res.NativeLead.Key
			}
			cli := CLI{}
			lead := AgentRequest{
				Role: config.Role{Backend: "codex", Model: opts.Model}, WorkDir: t.TempDir(), SessionDir: t.TempDir(),
				SessionID: first, Resume: true, Prompt: "Proceed to implementation.",
			}
			if mode == "provider" {
				cli.ModelConnections = map[string]config.ModelConnection{"svc": {Protocol: config.ProtocolOpenAIResponses, CredentialEnv: "TEAM_KEY", BaseURL: srv.URL}}
				lead.Role.Provider = "svc"
			}
			if err := adoptDiscussionNative("codex", filepath.Join(opts.WorkCacheDir, "lead", key), lead.SessionDir, lead.WorkDir, first); err != nil {
				t.Fatal("import", err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			last := 3
			if mode == "configured" {
				last = 4
			}
			for n := 3; n <= last; n++ {
				got, err := cli.RunSession(ctx, lead, Hooks{})
				if err != nil || got.SessionID != first || got.Text != fmt.Sprintf("reply-%d", n) || int(calls.Load()) != n {
					t.Fatalf("execution %d: same ID=%t text=%q err=%v calls=%d", n, got.SessionID == first, got.Text, err, calls.Load())
				}
			}
		})
	}
}
