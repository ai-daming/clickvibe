package intake

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/klauspost/compress/zstd"
)

func writeNativeFixture(t *testing.T, root, rel, data string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestNativeCaptureFactsForSupportedCLIs(t *testing.T) {
	t.Run("claude transcript", func(t *testing.T) {
		state := t.TempDir()
		fixture := strings.Join([]string{
			`{"type":"user","message":{"role":"user","content":"hello"},"timestamp":"2026-12-22T00:00:00Z","sessionId":"sess-c","version":"2.1.222"}`,
			`{"type":"assistant","message":{"id":"msg_1","model":"glm-test","content":[{"type":"text","text":"working"}],"usage":{"input_tokens":100,"output_tokens":20}},"timestamp":"2026-12-22T00:00:01Z","sessionId":"sess-c"}`,
			`{"type":"assistant","message":{"id":"msg_1","model":"glm-test","content":[{"type":"tool_use","id":"c1","name":"Read","input":{}}],"usage":{"input_tokens":100,"output_tokens":20}},"timestamp":"2026-12-22T00:00:01.100Z","sessionId":"sess-c"}`,
			`{"type":"assistant","message":{"id":"msg_2","model":"glm-test","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":50,"output_tokens":4}},"timestamp":"2026-12-22T00:00:02Z","sessionId":"sess-c"}`,
			`{"type":"result","subtype":"success","session_id":"sess-c","usage":{"input_tokens":9,"output_tokens":2}}`,
		}, "\n") + "\n"
		writeNativeFixture(t, state, "projects/-slug/sess-c.jsonl", fixture)
		files, gaps := discoverNativeFiles(intakeNativeClaude, state)
		if len(gaps) != 0 || len(files) != 1 {
			t.Fatalf("discover = %+v gaps=%v", files, gaps)
		}
		spool := t.TempDir()
		archived, copyGaps := copyNativeFiles(spool, intakeNativeClaude, files)
		if len(copyGaps) != 0 || len(archived) != 1 || archived[0].Entry.Rel != "native/projects/-slug/sess-c.jsonl" {
			t.Fatalf("copy = %+v gaps=%v", archived, copyGaps)
		}
		session, model, usage := extractNativeFacts(intakeNativeClaude, archived)
		if session != "sess-c" || model != "glm-test" || usage.Requests != 2 || usage.InputTokens != 150 || usage.OutputTokens != 24 {
			t.Fatalf("facts = session=%q model=%q usage=%+v", session, model, usage)
		}
	})

	t.Run("codex zstd rollout", func(t *testing.T) {
		state := t.TempDir()
		plain := strings.Join([]string{
			`{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"sess-codex","id":"sess-codex"}}`,
			`{"timestamp":"2026-12-22T00:00:01Z","type":"turn_context","payload":{"model":"gpt-test"}}`,
			`{"timestamp":"2026-12-22T00:00:01.100Z","type":"token_usage_record","payload":{"model":"gpt-test","response_id":"r1","usage":{"input_tokens":10,"output_tokens":2}}}`,
			`{"timestamp":"2026-12-22T00:00:02.100Z","type":"token_usage_record","payload":{"model":"gpt-test","response_id":"r2","usage":{"input_tokens":20,"output_tokens":3}}}`,
		}, "\n") + "\n"
		var buf bytes.Buffer
		zw, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := zw.Write([]byte(plain)); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		full := filepath.Join(state, "sessions", "2026", "12", "22", "rollout-1.jsonl.zst")
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		files, gaps := discoverNativeFiles(intakeNativeCodex, state)
		if len(gaps) != 0 || len(files) != 1 || files[0].Encoding != "zstd" {
			t.Fatalf("discover = %+v gaps=%v", files, gaps)
		}
		spool := t.TempDir()
		archived, copyGaps := copyNativeFiles(spool, intakeNativeCodex, files)
		if len(copyGaps) != 0 || len(archived) != 1 {
			t.Fatalf("copy = %+v gaps=%v", archived, copyGaps)
		}
		session, model, usage := extractNativeFacts(intakeNativeCodex, archived)
		if session != "sess-codex" || model != "gpt-test" || usage.Requests != 2 || usage.InputTokens != 30 || usage.OutputTokens != 5 {
			t.Fatalf("facts = session=%q model=%q usage=%+v", session, model, usage)
		}
		// Exact archived bytes match the compressed original.
		got, err := os.ReadFile(archived[0].LocalPath)
		if err != nil || !bytes.Equal(got, buf.Bytes()) {
			t.Fatalf("archived zstd bytes differ: %v", err)
		}
	})

	t.Run("pi session", func(t *testing.T) {
		state := t.TempDir()
		fixture := strings.Join([]string{
			`{"type":"session","version":3,"id":"sess-pi"}`,
			`{"type":"model_change","provider":"zai","modelId":"glm-test"}`,
			`{"type":"message","id":"m1","message":{"role":"assistant","content":[],"usage":{"input":12,"output":3},"stopReason":"stop"}}`,
		}, "\n") + "\n"
		writeNativeFixture(t, state, "sessions/slug/s.jsonl", fixture)
		files, _ := discoverNativeFiles(intakeNativePi, state)
		archived, copyGaps := copyNativeFiles(t.TempDir(), intakeNativePi, files)
		if len(copyGaps) != 0 || len(archived) != 1 {
			t.Fatalf("copy = %+v gaps=%v", archived, copyGaps)
		}
		session, model, usage := extractNativeFacts(intakeNativePi, archived)
		if session != "sess-pi" || model != "glm-test" || usage.Requests != 1 || usage.InputTokens != 12 || usage.OutputTokens != 3 {
			t.Fatalf("facts = session=%q model=%q usage=%+v", session, model, usage)
		}
		if archived[0].Entry.Digest == "" || !protocol.ValidIntakeDigest(archived[0].Entry.Digest) {
			t.Fatalf("invalid digest: %+v", archived[0].Entry)
		}
	})
}

func TestPrivateCLIWhitelistAndNoHostSecretCopied(t *testing.T) {
	home := t.TempDir()
	// Isolate the platform home resolution completely: ignore any ambient
	// PI_CODING_AGENT_DIR and pin both HOME and USERPROFILE to the temp home.
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	agent := filepath.Join(home, ".pi", "agent")
	if err := os.MkdirAll(agent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agent, "auth.json"), []byte(`{"token":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A file outside the allowlist must never be linked/copied.
	if err := os.WriteFile(filepath.Join(agent, "credentials.json"), []byte("host-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, state, err := intakePrivateCLI(t.TempDir(), []string{filepath.Join(home, "pi"), "-p"})
	if err != nil || key != "PI_CODING_AGENT_DIR" || state == "" {
		t.Fatalf("privateCLI key=%q state=%q err=%v", key, state, err)
	}
	defer os.RemoveAll(state)
	if b, err := os.ReadFile(filepath.Join(state, "auth.json")); err != nil || string(b) != `{"token":"secret"}` {
		t.Fatalf("auth.json copy = %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(state, "credentials.json")); !os.IsNotExist(err) {
		t.Fatalf("non-allowlisted config was copied: %v", err)
	}
}
