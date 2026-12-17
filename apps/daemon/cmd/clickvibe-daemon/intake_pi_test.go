package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func TestPiDiscussionCredentialsAndSession(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())
	native := filepath.Join(bin, "native")
	if err := os.Mkdir(native, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(native, "models.json"), []byte(`{"providers":{"test":{"apiKey":"$CUSTOM_MODEL_KEY"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", native)
	t.Setenv("CUSTOM_MODEL_KEY", "fixture-custom")
	t.Setenv("OPENAI_API_KEY", "fixture-openai")
	t.Setenv("DEEPSEEK_API_KEY", "fixture-deepseek")
	t.Setenv("ZAI_CODING_CN_API_KEY", "fixture-zai")
	t.Setenv("OTHER_MODEL_API_KEY", "fixture-other")
	t.Setenv("FEISHU_APP_SECRET", "fixture-feishu")
	t.Setenv("GH_TOKEN", "fixture-github")
	t.Setenv("CLICKVIBE_DAEMON_TOKEN", "fixture-daemon")
	// Simulate Pi reading its own settings and writing the session header.
	// The selected connection deliberately shares a native provider key name.
	const script = `#!/bin/sh
set -eu
cat >/dev/null
[ "$1" = --session ]
session=$2
[ -z "${OTHER_MODEL_API_KEY-}${FEISHU_APP_SECRET-}${GH_TOKEN-}${CLICKVIBE_DAEMON_TOKEN-}" ]
if [ "$PI_CODING_AGENT_DIR" = "${0%/*}/native" ]; then
  [ "$CUSTOM_MODEL_KEY" = fixture-custom ]
  [ -z "${OPENAI_API_KEY-}" ]
  [ "$DEEPSEEK_API_KEY" = fixture-deepseek ]
  [ "$ZAI_CODING_CN_API_KEY" = fixture-zai ]
  [ -z "${CLICKVIBE_INTAKE_PROVIDER_KEY-}" ]
  case " $* " in *" --model "*) exit 1 ;; esac
else
  [ "$CLICKVIBE_INTAKE_PROVIDER_KEY" = fixture-openai ]
  [ -z "${OPENAI_API_KEY-}${DEEPSEEK_API_KEY-}${ZAI_CODING_CN_API_KEY-}${CUSTOM_MODEL_KEY-}" ]
  grep -Fq '"apiKey":"$CLICKVIBE_INTAKE_PROVIDER_KEY"' "$PI_CODING_AGENT_DIR/models.json"
  case " $* " in *" --model clickvibe-intake/fixture-model "*) ;; *) exit 1 ;; esac
fi
if [ -s "$session" ]; then
  grep -Fq '"id":"fixture-session"' "$session"
  reply=continued
else
  echo '{"type":"session","id":"fixture-session"}' > "$session"
  reply=first
fi
printf '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"%s"}]}}\n' "$reply"
`
	if err := os.WriteFile(filepath.Join(bin, "pi"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		StateDir: t.TempDir(),
		ModelConnections: map[string]config.ModelConnection{
			"selected": {Protocol: config.ProtocolOpenAIResponses, BaseURL: "https://test.invalid/v1", CredentialEnv: "OPENAI_API_KEY"},
			"other":    {Protocol: config.ProtocolOpenAICompletions, BaseURL: "https://other.invalid/v1", CredentialEnv: "OTHER_MODEL_API_KEY"},
		},
	}
	req := intakeagent.Request{ConversationID: "topic", Repo: "owner/repo", BaseBranch: "main"}
	for _, role := range []config.Role{
		{Backend: config.BackendPi, Model: "default"},
		{Backend: config.BackendPi, Provider: "selected", Model: "fixture-model"},
	} {
		t.Run(role.Model, func(t *testing.T) {
			lead := newDiscussionLead(cfg, role)
			for _, want := range []string{"first", "continued"} {
				got, err := intakeagent.Discuss(t.Context(), lead, req)
				if err != nil || got.Reply != want || got.NativeLead == nil || got.NativeLead.ID != "fixture-session" {
					t.Fatalf("Pi discussion %s: reply %q, native session %+v, err %v", want, got.Reply, got.NativeLead, err)
				}
			}
			if role.Provider != "" {
				t.Setenv("OPENAI_API_KEY", "   ")
				if _, err := intakeagent.Discuss(t.Context(), lead, req); err == nil || !strings.Contains(err.Error(), "credential OPENAI_API_KEY unavailable") {
					t.Fatalf("blank explicit key should fail before invoking Pi: %v", err)
				}
			}
		})
	}
}
