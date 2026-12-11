package intakeagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeClaudeFake installs a fake Claude CLI that, for a real invocation,
// emits the given stdout lines after consuming stdin.
func writeClaudeFake(t *testing.T, lines ...string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"cat > /dev/null\n"
	for _, line := range lines {
		script += "echo '" + strings.ReplaceAll(line, "'", "'\\''") + "'\n"
	}
	script += "exit 0\n"
	path := filepath.Join(dir, "claude")
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func newTestClaudeAgent(t *testing.T, bin string) *ClaudeAgent {
	t.Helper()
	opts := PiOptions{WorkCacheDir: t.TempDir(), Timeout: 30 * time.Second}
	a := NewClaudeAgent(opts, "", map[string]string{"ANTHROPIC_API_KEY": "test-key"})
	a.bin = bin
	return a
}

func TestClaudeAgentIntakeEmptyScope(t *testing.T) {
	in := 42
	out := 7
	bin := writeClaudeFake(t,
		`{"type":"system","subtype":"init","tools":[],"model":"claude-fake"}`,
		`{"type":"assistant","message":{"model":"claude-fake","content":[{"type":"text","text":"working"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"{\"intent\":\"unclear\",\"reply\":\"请补充目标\"}","usage":{"input_tokens":42,"output_tokens":7}}`,
	)
	var observations []Observation
	a := newTestClaudeAgent(t, bin)
	req := Request{
		Turns:   []Turn{{MessageID: "m1", SenderOpenID: "u1", Text: "修一下登录报错", Handled: true}},
		phase:   phaseDiscussion,
		Observe: func(o Observation) { observations = append(observations, o) },
	}
	res, err := a.Intake(context.Background(), req)
	if err != nil {
		t.Fatalf("Intake: %v", err)
	}
	if res.Intent != IntentUnclear || res.Reply != "请补充目标" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(observations) != 2 {
		t.Fatalf("expected stage and terminal observations, got %+v", observations)
	}
	if observations[0].Stage != "clarification" || observations[0].Model != "claude-fake" ||
		observations[0].TokensIn != nil || observations[0].TokensOut != nil {
		t.Fatalf("bad stage observation: %+v", observations[0])
	}
	last := observations[1]
	if last.TokensIn == nil || *last.TokensIn != in || last.TokensOut == nil || *last.TokensOut != out {
		t.Fatalf("bad terminal observation: %+v", last)
	}
}

func TestClaudeAgentRejectsExtraInitTools(t *testing.T) {
	bin := writeClaudeFake(t,
		`{"type":"system","subtype":"init","tools":["Read","Bash"],"model":"claude-fake"}`,
		`{"type":"result","subtype":"success","result":"{}"}`,
	)
	a := newTestClaudeAgent(t, bin)
	_, err := a.Intake(context.Background(), Request{
		Turns: []Turn{{Text: "x"}}, phase: phaseDiscussion,
	})
	if err == nil || !strings.Contains(err.Error(), "tools outside the permitted set") {
		t.Fatalf("expected tool-policy failure, got %v", err)
	}
}

func TestClaudeAgentAuthenticationFailure(t *testing.T) {
	bin := writeClaudeFake(t,
		`{"type":"system","subtype":"init","tools":[],"model":"claude-fake"}`,
		`{"type":"assistant","error":"authentication_failed","message":{"model":"claude-fake","content":[]}}`,
	)
	a := newTestClaudeAgent(t, bin)
	_, err := a.Intake(context.Background(), Request{Turns: []Turn{{Text: "x"}}, phase: phaseDiscussion})
	if err == nil || err.Error() != "claude clarification: model provider authentication failed" {
		t.Fatalf("expected static authentication failure, got %v", err)
	}
}

func TestClaudeAgentRejectsFailedResult(t *testing.T) {
	bin := writeClaudeFake(t,
		`{"type":"system","subtype":"init","tools":[],"model":"m"}`,
		`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"secret provider detail"}`,
	)
	a := newTestClaudeAgent(t, bin)
	_, err := a.Intake(context.Background(), Request{Turns: []Turn{{Text: "x"}}, phase: phaseDiscussion})
	if err == nil || !strings.Contains(err.Error(), "not a success") {
		t.Fatalf("expected static failure, got %v", err)
	}
	if strings.Contains(err.Error(), "secret provider detail") {
		t.Fatalf("provider text leaked: %v", err)
	}
}

func TestClaudeAgentDedupe(t *testing.T) {
	bin := writeClaudeFake(t,
		`{"type":"system","subtype":"init","tools":[],"model":"m"}`,
		`{"type":"result","subtype":"success","result":"{\"duplicate_issue\": 3}","usage":{"input_tokens":1,"output_tokens":1}}`,
	)
	a := newTestClaudeAgent(t, bin)
	res, err := a.Dedupe(context.Background(), DedupeRequest{
		Draft:      Draft{Title: "t", Goal: "g"},
		Candidates: []IssueRef{{Number: 3}},
	})
	if err != nil {
		t.Fatalf("Dedupe: %v", err)
	}
	if res.DuplicateIssue != 3 {
		t.Fatalf("unexpected result: %+v", res)
	}

	bin = writeClaudeFake(t,
		`{"type":"system","subtype":"init","tools":[],"model":"m"}`,
		`{"type":"result","subtype":"success","result":"{\"duplicate_issue\": 99}"}`,
	)
	a = newTestClaudeAgent(t, bin)
	_, err = a.Dedupe(context.Background(), DedupeRequest{
		Draft:      Draft{Title: "t", Goal: "g"},
		Candidates: []IssueRef{{Number: 3}},
	})
	if err == nil || !strings.Contains(err.Error(), "outside the candidate list") {
		t.Fatalf("expected candidate-bound failure, got %v", err)
	}
}

func TestClaudeAgentRequiresKey(t *testing.T) {
	opts := PiOptions{WorkCacheDir: t.TempDir(), Timeout: 5 * time.Second}
	a := NewClaudeAgent(opts, "", map[string]string{})
	a.bin = writeClaudeFake(t, `{"type":"result","subtype":"success","result":"{}"}`)
	_, err := a.Intake(context.Background(), Request{Turns: []Turn{{Text: "x"}}, phase: phaseDiscussion})
	if err == nil || !strings.Contains(err.Error(), "API key unavailable") {
		t.Fatalf("expected key failure, got %v", err)
	}
}

func TestClaudeAgentConnectionEnv(t *testing.T) {
	opts := PiOptions{
		WorkCacheDir: t.TempDir(),
		Timeout:      5 * time.Second,
		Model:        "claude-fake",
		Connection:   &ModelConnection{Protocol: "anthropic-messages", BaseURL: "http://127.0.0.1:9", CredentialEnv: "MY_KEY"},
	}
	a := NewClaudeAgent(opts, "", map[string]string{"MY_KEY": "k2"})
	baseURL, keyVar, key, ok := a.resolveCredentials()
	if !ok || key != "k2" || keyVar != "ANTHROPIC_AUTH_TOKEN" || baseURL != "http://127.0.0.1:9" {
		t.Fatalf("credential resolution failed: %q %q %q %v", baseURL, keyVar, key, ok)
	}
}

func TestClaudeAgentConnectionMissingCredentialFailsEvenWithNativeEnv(t *testing.T) {
	opts := PiOptions{
		WorkCacheDir: t.TempDir(),
		Timeout:      5 * time.Second,
		Model:        "claude-fake",
		Connection:   &ModelConnection{Protocol: "anthropic-messages", BaseURL: "http://127.0.0.1:9", CredentialEnv: "MY_KEY"},
	}
	// Native keys are present in the explicit env map, but the connection
	// credential is missing: this must fail closed before any launch.
	a := NewClaudeAgent(opts, "", map[string]string{"ANTHROPIC_API_KEY": "native-key"})
	a.bin = writeClaudeFake(t, `{"type":"result","subtype":"success","result":"{}"}`)
	if _, _, _, ok := a.resolveCredentials(); ok {
		t.Fatalf("missing connection credential must not resolve")
	}
	_, err := a.Intake(context.Background(), Request{Turns: []Turn{{Text: "x"}}, phase: phaseDiscussion})
	if err == nil || !strings.Contains(err.Error(), "API key unavailable") {
		t.Fatalf("expected key failure, got %v", err)
	}

	// An empty CredentialEnv is likewise rejected.
	opts.Connection = &ModelConnection{Protocol: "anthropic-messages", BaseURL: "http://127.0.0.1:9"}
	a = NewClaudeAgent(opts, "", map[string]string{"ANTHROPIC_API_KEY": "native-key", "ANTHROPIC_AUTH_TOKEN": "native-token"})
	if _, _, _, ok := a.resolveCredentials(); ok {
		t.Fatalf("empty CredentialEnv must not resolve")
	}
}

func TestClaudeAgentNativeKeyVariableSelection(t *testing.T) {
	// ANTHROPIC_API_KEY stays in ANTHROPIC_API_KEY.
	a := NewClaudeAgent(PiOptions{WorkCacheDir: t.TempDir(), Timeout: 5 * time.Second}, "",
		map[string]string{"ANTHROPIC_API_KEY": "k1", "ANTHROPIC_AUTH_TOKEN": "k2"})
	baseURL, keyVar, key, ok := a.resolveCredentials()
	if !ok || key != "k1" || keyVar != "ANTHROPIC_API_KEY" || baseURL != "" {
		t.Fatalf("API key selection failed: %q %q %q %v", baseURL, keyVar, key, ok)
	}
	// Without an API key, ANTHROPIC_AUTH_TOKEN stays in ANTHROPIC_AUTH_TOKEN.
	a = NewClaudeAgent(PiOptions{WorkCacheDir: t.TempDir(), Timeout: 5 * time.Second}, "",
		map[string]string{"ANTHROPIC_AUTH_TOKEN": "k2"})
	_, keyVar, key, ok = a.resolveCredentials()
	if !ok || key != "k2" || keyVar != "ANTHROPIC_AUTH_TOKEN" {
		t.Fatalf("auth token selection failed: %q %q %v", keyVar, key, ok)
	}
}
