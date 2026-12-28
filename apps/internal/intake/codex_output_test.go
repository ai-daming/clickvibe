package intake

import (
	"strings"
	"testing"
)

func TestCodexNormalizeArgv(t *testing.T) {
	documented := []string{"codex", "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}
	original := strings.Join(documented, " ")
	got := codexNormalizeArgv(documented)
	want := []string{"codex", "exec", "--json", "--skip-git-repo-check", "--sandbox", "read-only", "-"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("documented argv normalized to %v, want %v", got, want)
	}
	if strings.Join(documented, " ") != original {
		t.Fatalf("configured argv was mutated: %v", documented)
	}

	explicit := []string{"codex", "exec", "--skip-git-repo-check", "--json", "--sandbox", "read-only", "-"}
	got = codexNormalizeArgv(explicit)
	if strings.Join(got, " ") != strings.Join(explicit, " ") {
		t.Fatalf("explicit --json argv changed: %v", got)
	}
	if strings.Count(strings.Join(got, " "), "--json") != 1 {
		t.Fatalf("explicit --json duplicated: %v", got)
	}

	positional := []string{"codex", "exec", "--", "--json"}
	got = codexNormalizeArgv(positional)
	want = []string{"codex", "exec", "--json", "--", "--json"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("positional --json must not count as an option: %v", got)
	}

	for _, untouched := range [][]string{
		{"claude", "-p"},
		{"codex", "--json", "exec"},
		{"wrapper", "exec", "-"},
	} {
		if got := codexNormalizeArgv(untouched); strings.Join(got, " ") != strings.Join(untouched, " ") {
			t.Fatalf("unrelated argv changed: %v -> %v", untouched, got)
		}
	}
}

func TestParseCodexOutputAssistantTextOnly(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"thread.started","thread_id":"T-codex-1"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.started","item":{"id":"item_1","type":"mcp_tool_call","server":"clickvibe","tool":"cv_read","arguments":"{\"path\":\"secret.go\"}"}}`,
		`{"type":"item.completed","item":{"id":"item_1","type":"mcp_tool_call","server":"clickvibe","tool":"cv_read","status":"completed","result":{"content":"SHOULD_NOT_BE_REPLY"}}}`,
		`{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"第一段回复"}}`,
		`{"type":"item.completed","item":{"id":"item_3","type":"agent_message","text":"第二段回复"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":3,"output_tokens":2}}`,
	}, "\n") + "\n"
	out := parseCodexOutput(raw)
	if out.Malformed != nil || out.Failure != "" {
		t.Fatalf("clean stream rejected: %+v", out)
	}
	if out.SessionID != "T-codex-1" {
		t.Fatalf("session id = %q, want T-codex-1", out.SessionID)
	}
	if out.Reply != "第一段回复\n第二段回复" {
		t.Fatalf("reply = %q, want only assistant messages", out.Reply)
	}
	if strings.Contains(out.Reply, "mcp_tool_call") || strings.Contains(out.Reply, "SHOULD_NOT_BE_REPLY") || strings.Contains(out.Reply, "thread.started") {
		t.Fatalf("raw event stream leaked into reply: %q", out.Reply)
	}
}

func TestParseCodexOutputValidStreamWithoutAgentMessage(t *testing.T) {
	// An isolated intent or tool-only operation ends cleanly with no
	// assistant text: the stream is valid, it must not be misclassified as
	// malformed.
	out := parseCodexOutput(`{"type":"thread.started","thread_id":"T-op"}` + "\n" +
		`{"type":"item.completed","item":{"id":"c1","type":"mcp_tool_call","status":"completed"}}` + "\n" +
		`{"type":"turn.completed"}` + "\n")
	if out.Malformed != nil || out.Failure != "" {
		t.Fatalf("valid tool-only stream rejected: %+v", out)
	}
	if out.Reply != "" || out.SessionID != "T-op" {
		t.Fatalf("unexpected parsed output: %+v", out)
	}
}

// Real Codex 0.178.0 can emit a nonterminal warning/error item (for example
// model metadata missing) and then continue the same turn to a successful
// turn.completed. Success keys on the terminal event and identity; the raw
// event stream stays in call evidence.
func TestParseCodexOutputRecoveredErrorBeforeTurnCompleted(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"thread.started","thread_id":"01a2ba4a-41c8-78b0-a37e-6af330b1426a"}`,
		`{"type":"item.completed","item":{"id":"item_0","type":"error","message":"Model metadata for probe not found. Defaulting to fallback metadata.","severity":"warning"}}`,
		`{"type":"turn.started"}`,
		`{"type":"item.started","item":{"id":"item_1","type":"mcp_tool_call","server":"clickvibe","tool":"cv_read","arguments":{"path":"app/first.go"},"status":"in_progress"}}`,
		`{"type":"item.completed","item":{"id":"item_1","type":"mcp_tool_call","server":"clickvibe","tool":"cv_read","status":"completed"}}`,
		`{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"DISCUSSED_ORCHID_6042"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":20,"output_tokens":4}}`,
	}, "\n") + "\n"
	out := parseCodexOutput(raw)
	if out.Malformed != nil || out.Failure != "" {
		t.Fatalf("recovered warning item must not fail the turn: %+v", out)
	}
	if out.SessionID != "01a2ba4a-41c8-78b0-a37e-6af330b1426a" || out.Reply != "DISCUSSED_ORCHID_6042" {
		t.Fatalf("recovered stream parsed wrong: %+v", out)
	}
}

func TestParseCodexOutputRecoveredTopLevelErrorBeforeTurnCompleted(t *testing.T) {
	raw := `{"type":"thread.started","thread_id":"T-rec"}` + "\n" +
		`{"type":"error","message":"transient warning"}` + "\n" +
		`{"type":"item.completed","item":{"type":"agent_message","text":"ok"}}` + "\n" +
		`{"type":"turn.completed"}` + "\n"
	out := parseCodexOutput(raw)
	if out.Malformed != nil || out.Failure != "" || out.Reply != "ok" {
		t.Fatalf("recovered error event must not fail the turn: %+v", out)
	}
}

func TestParseCodexOutputFailedTerminalStillFails(t *testing.T) {
	raw := `{"type":"thread.started","thread_id":"T-f"}` + "\n" +
		`{"type":"turn.failed","error":{"message":"fatal failure"}}` + "\n" +
		`{"type":"turn.completed"}` + "\n"
	out := parseCodexOutput(raw)
	if out.Malformed != nil || out.Failure != "fatal failure" || out.Reply != "" {
		t.Fatalf("failed terminal must still fail even before a later completed event: %+v", out)
	}
}

func TestParseCodexOutputRepeatedSameThreadIDAllowed(t *testing.T) {
	out := parseCodexOutput(`{"type":"thread.started","thread_id":"T-same"}` + "\n" +
		`{"type":"thread.started","thread_id":"T-same"}` + "\n" +
		`{"type":"turn.completed"}` + "\n")
	if out.Malformed != nil || out.Failure != "" || out.SessionID != "T-same" {
		t.Fatalf("same repeated thread id must stay valid: %+v", out)
	}
}

func TestParseCodexOutputMalformed(t *testing.T) {
	cases := map[string]string{
		"empty":                  "",
		"plain text":             "普通纯文本回复",
		"invalid json line":      `{"type":"thread.started","thread_id":"T1"}` + "\nnot-json\n",
		"non object json":        "[]\n",
		"null json":              "null\n",
		"missing type":           `{"thread_id":"T1"}` + "\n",
		"non string type":        `{"type":123}` + "\n",
		"thread id wrong type":   `{"type":"thread.started","thread_id":42}` + "\n" + `{"type":"turn.completed"}`,
		"missing item":           `{"type":"item.completed"}` + "\n" + `{"type":"turn.completed"}`,
		"item not object":        `{"type":"item.completed","item":"x"}` + "\n" + `{"type":"turn.completed"}`,
		"item missing type":      `{"type":"item.completed","item":{"text":"hi"}}` + "\n" + `{"type":"turn.completed"}`,
		"agent text wrong type":  `{"type":"item.completed","item":{"type":"agent_message","text":5}}` + "\n" + `{"type":"turn.completed"}`,
		"missing terminal event": `{"type":"thread.started","thread_id":"T1"}` + "\n" + `{"type":"item.completed","item":{"type":"agent_message","text":"hi"}}`,
		"object without events":  `{"type":"unknown.event"}` + "\n",
		"contradictory thread ids": `{"type":"thread.started","thread_id":"T1"}` + "\n" +
			`{"type":"thread.started","thread_id":"T2"}` + "\n" + `{"type":"turn.completed"}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			out := parseCodexOutput(raw)
			if out.Malformed == nil {
				t.Fatalf("expected malformed, got %+v", out)
			}
			if out.Failure != "" || out.Reply != "" {
				t.Fatalf("malformed output must not carry reply/failure: %+v", out)
			}
			if out.failureDetail() == "" {
				t.Fatal("malformed output must expose a diagnostic detail")
			}
		})
	}
}

func TestParseCodexOutputErrorEvents(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantMsg string
		wantSID string
	}{
		{
			name:    "turn failed nested error",
			raw:     `{"type":"thread.started","thread_id":"T-full"}` + "\n" + `{"type":"turn.failed","error":{"message":"upstream 500 token=secret"}}`,
			wantMsg: "upstream 500 token=secret",
			wantSID: "T-full",
		},
		{
			name:    "top level error event",
			raw:     `{"type":"thread.started","thread_id":"T-err"}` + "\n" + `{"type":"error","message":"model rejected"}`,
			wantMsg: "model rejected",
			wantSID: "T-err",
		},
		{
			name:    "error string field",
			raw:     `{"type":"error","error":"auth failed"}`,
			wantMsg: "auth failed",
		},
		{
			name:    "item error",
			raw:     `{"type":"item.completed","item":{"type":"error","message":"tool failed"}}`,
			wantMsg: "tool failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := parseCodexOutput(tc.raw)
			if out.Malformed != nil {
				t.Fatalf("error stream misclassified as malformed: %+v", out)
			}
			if out.Failure != tc.wantMsg {
				t.Fatalf("failure = %q, want %q", out.Failure, tc.wantMsg)
			}
			if tc.wantSID != "" && out.SessionID != tc.wantSID {
				t.Fatalf("session id = %q, want %q", out.SessionID, tc.wantSID)
			}
			if out.Reply != "" {
				t.Fatalf("failed stream must not expose assistant reply: %q", out.Reply)
			}
			if !strings.Contains(out.failureDetail(), tc.wantMsg) {
				t.Fatalf("failure detail missing message: %q", out.failureDetail())
			}
		})
	}
}
