package intakeagent

import (
	"context"
	"fmt"
	"net/http/httptest"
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
		`{"type":"result","subtype":"success","is_error":false,"result":"请补充目标","usage":{"input_tokens":42,"output_tokens":7}}`,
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
	if res.Intent != "" || res.Reply != "请补充目标" {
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

// A Claude turn that ends with an empty result string is a normal adapter
// ending, not a CLI failure: invoke returns empty output without error. The
// shared intake validation still rejects a truly empty turn
// (TestDiscussEmptyNativeTurnCannotAuthorize).
func TestClaudeAgentIntakeEmptyResult(t *testing.T) {
	bin := writeClaudeFake(t,
		`{"type":"system","subtype":"init","tools":[],"model":"claude-fake"}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"","usage":{"input_tokens":1,"output_tokens":1}}`,
	)
	a := newTestClaudeAgent(t, bin)
	snap, cleanup, err := emptyIntakeScope()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	out, err := a.invoke(context.Background(), "clarification", snap, false, nil, nil, func(*codexScope) []codexInput {
		return []codexInput{{Type: "text", Text: "答复"}}
	})
	if err != nil {
		t.Fatalf("empty result must end normally: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("output = %q, want empty", out)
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

func writeClaudeMCPFake(t *testing.T, number int) string {
	t.Helper()
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
cat > /dev/null
python3 - "$@" <<'PY'
import json, pathlib, sys, urllib.request
number = %d
args = sys.argv[1:]
def value(flag):
    for i, a in enumerate(args):
        if a == flag and i + 1 < len(args):
            return args[i + 1]
    raise SystemExit("missing " + flag)
if "--bare" not in args or "--safe-mode" in args:
    raise SystemExit("expected --bare without --safe-mode")
if "--strict-mcp-config" not in args or "--restricted" not in args:
    raise SystemExit("missing restricted/strict mcp flags")
if value("--tools") != "":
    raise SystemExit("unexpected --tools value")
if value("--allowed-tools") != "mcp__intake__report_duplicate":
    raise SystemExit("unexpected --allowed-tools value")
config = json.loads(pathlib.Path(value("--mcp-config")).read_text())
server = config["mcpServers"]["intake"]
url = server["url"]
if server.get("type") != "http" or not url.startswith("http://127.0.0.1:"):
    raise SystemExit("unexpected MCP server configuration")
tail = url.split("127.0.0.1:", 1)[1]
if "/" not in tail or len(tail.split("/", 1)[1]) < 16:
    raise SystemExit("MCP path is not randomized")
def post(payload):
    request = urllib.request.Request(
        url,
        data=json.dumps(payload).encode(),
        headers={"Content-Type": "application/json", "Accept": "application/json, text/event-stream"},
    )
    with urllib.request.urlopen(request, timeout=10) as response:
        body = response.read()
        if response.status == 202 or not body:
            return response.status, None
        return response.status, json.loads(body)
status, init = post({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "fake", "version": "1"}}})
if status != 200 or not init or "result" not in init:
    raise SystemExit("initialize failed")
status, _ = post({"jsonrpc": "2.0", "method": "notifications/initialized"})
if status != 202:
    raise SystemExit("notifications/initialized failed")
status, listed = post({"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}})
names = [tool["name"] for tool in listed["result"]["tools"]]
if status != 200 or "report_duplicate" not in names:
    raise SystemExit("tools/list failed")
status, called = post({"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "report_duplicate", "arguments": {"number": number}}})
if status != 200 or not called or called.get("result", {}).get("isError"):
    raise SystemExit("tools/call failed")
print(json.dumps({"type": "system", "subtype": "init", "tools": ["mcp__intake__report_duplicate"], "model": "claude-fake"}))
print(json.dumps({"type": "result", "subtype": "success", "is_error": False, "result": "已提交查重结果", "usage": {"input_tokens": 1, "output_tokens": 1}}))
PY
`, number)
	path := filepath.Join(dir, "claude")
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClaudeNativeCandidateTool(t *testing.T) {
	exercise := func(a *ClaudeAgent) (DedupeResult, error) {
		return runDedupeResult(t.Context(), DedupeRequest{Candidates: []IssueRef{{Number: 3}}}, func(ctx context.Context) ([]byte, error) {
			return a.invoke(ctx, "test", t.TempDir(), false, nil, nil, func(*codexScope) []codexInput {
				return []codexInput{{Type: "text", Text: "测试工具调用"}}
			})
		})
	}
	bin := writeClaudeMCPFake(t, 3)
	a := newTestClaudeAgent(t, bin)
	res, err := exercise(a)
	if err != nil {
		t.Fatalf("Dedupe: %v", err)
	}
	if res.DuplicateIssue != 3 {
		t.Fatalf("unexpected result: %+v", res)
	}

	bin = writeClaudeMCPFake(t, 99)
	a = newTestClaudeAgent(t, bin)
	_, err = exercise(a)
	if err == nil || !strings.Contains(err.Error(), "duplicate check requires one valid candidate decision") {
		t.Fatalf("expected candidate-bound failure, got %v", err)
	}
}

func TestClaudeAgentArgsRetainReadToolsWithMCP(t *testing.T) {
	args := claudeArgs(true, "m", "/tmp/mcp.json", []toolDefinition{{Name: "report_duplicate"}}, false)
	value := func(flag string) string {
		for i, a := range args {
			if a == flag && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	has := func(flag string) bool {
		for _, a := range args {
			if a == flag {
				return true
			}
		}
		return false
	}
	if !has("--restricted") || !has("--strict-mcp-config") || !has("--bare") || has("--safe-mode") {
		t.Fatalf("unexpected flags: %v", args)
	}
	if value("--tools") != "Read,Grep,Glob" ||
		value("--allowed-tools") != "Read,Grep,Glob,mcp__intake__report_duplicate" ||
		value("--mcp-config") != "/tmp/mcp.json" {
		t.Fatalf("unexpected tool restrictions: %v", args)
	}
}

func TestClaudeAgentRejectsToolUseOutsideTurnWhitelist(t *testing.T) {
	bin := writeClaudeFake(t,
		`{"type":"system","subtype":"init","tools":[],"model":"m"}`,
		`{"type":"assistant","message":{"model":"m","content":[{"type":"tool_use","name":"mcp__intake__report_duplicate","id":"t1"}]}}`,
		`{"type":"result","subtype":"success","result":"x"}`,
	)
	a := newTestClaudeAgent(t, bin)
	_, err := a.Intake(context.Background(), Request{Turns: []Turn{{Text: "x"}}, phase: phaseDiscussion})
	if err == nil || !strings.Contains(err.Error(), "outside the permitted set") {
		t.Fatalf("expected whitelist failure, got %v", err)
	}
}

func TestClaudeAgentNativeLoginResumesPrivateDiscussion(t *testing.T) {
	profile := t.TempDir()
	projects := filepath.Join(profile, "projects")
	if err := os.Mkdir(projects, 0700); err != nil {
		t.Fatal(err)
	}
	a := NewClaudeAgent(PiOptions{WorkCacheDir: t.TempDir(), Timeout: 5 * time.Second}, "",
		map[string]string{"CLAUDE_CONFIG_DIR": profile})
	a.bin = writeSpecScript(t, "claude", fmt.Sprintf(`#!/bin/sh
set -eu
cat >/dev/null
test "$CLAUDE_SECURESTORAGE_CONFIG_DIR" = '%s'
test "$CLAUDE_CONFIG_DIR" != "$CLAUDE_SECURESTORAGE_CONFIG_DIR"
test -L "$CLAUDE_CONFIG_DIR/projects"
test ! -e "$CLAUDE_CONFIG_DIR/.credentials.json"
case " $* " in *" --bare "*|*" --safe-mode "*) exit 11;; esac
case " $* " in *" --restricted --tools Read,Grep,Glob "*" --strict-mcp-config --mcp-config "*) ;; *) exit 12;; esac
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id) break;;
    --resume) test "$(cat "$CLAUDE_CONFIG_DIR/projects/session")" = "$2"; break;;
  esac
  shift
done
test "$#" -gt 0
echo '{"type":"system","subtype":"init","tools":["Read","Grep","Glob"]}'
echo '{"type":"result","subtype":"success","result":"hello"}'
# A CLI may flush the transcript after it has emitted the terminal event.
sleep 0.1
echo "$2" >"$CLAUDE_CONFIG_DIR/projects/session"
`, profile))
	var id string
	for i := 0; i < 2; i++ {
		got, err := Discuss(t.Context(), a, leadTestRequest())
		if err != nil || got.Reply != "hello" || got.NativeLead == nil || got.NativeLead.ID == "" {
			t.Fatalf("discussion %d = %+v, err = %v", i, got, err)
		}
		if i > 0 && got.NativeLead.ID != id {
			t.Fatalf("resumed %q, want %q", got.NativeLead.ID, id)
		}
		id = got.NativeLead.ID
	}
	if items, err := os.ReadDir(projects); err != nil || len(items) != 0 {
		t.Fatalf("user projects affected: %v, %v", items, err)
	}
}

func TestClaudeAgentSessionFlushFailure(t *testing.T) {
	a := newTestClaudeAgent(t, writeSpecScript(t, "claude", `#!/bin/sh
cat >/dev/null
echo '{"type":"system","subtype":"init","tools":[]}'
echo '{"type":"result","subtype":"success","result":"hello"}'
echo 'private error details' >&2
exit 23
`))
	res, err := Discuss(t.Context(), a, leadTestRequest())
	if err == nil || !strings.Contains(err.Error(), "exit status 23") || strings.Contains(err.Error(), "private error") || res.NativeLead != nil {
		t.Fatalf("failed flush returned %v, err=%v", res.NativeLead, err)
	}
}

func TestClaudeAgentCredentialLaunch(t *testing.T) {
	conn := &ModelConnection{Protocol: "anthropic-messages", BaseURL: "http://127.0.0.1:9", CredentialEnv: "PROVIDER_KEY"}
	home := t.TempDir()
	dir := filepath.Join(home, ".claude")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	settings := `{"model":"native-model","env":{"ANTHROPIC_AUTH_TOKEN":"configured","ANTHROPIC_BASE_URL":"http://localhost:9000","GH_TOKEN":"unrelated"},"hooks":{"SessionStart":[{}]}}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		env   map[string]string
		conn  *ModelConnection
		check string
	}{
		{"settings", map[string]string{"HOME": home}, nil,
			`test "$ANTHROPIC_AUTH_TOKEN" = configured
test "$ANTHROPIC_BASE_URL" = http://localhost:9000
test "$ANTHROPIC_MODEL" = native-model
test -z "${GH_TOKEN+x}"
test ! -e "$CLAUDE_CONFIG_DIR/settings.json"`},
		{"carried-key-configured-endpoint", map[string]string{"HOME": home, "ANTHROPIC_API_KEY": "carried"}, nil,
			`test "$ANTHROPIC_API_KEY" = carried
test -z "${ANTHROPIC_AUTH_TOKEN+x}"
test "$ANTHROPIC_BASE_URL" = http://localhost:9000
test "$ANTHROPIC_MODEL" = native-model`},
		{"reserved", map[string]string{"HOME": home, "CLAUDE_CODE_OAUTH_TOKEN": "other-profile"}, nil,
			`test "$ANTHROPIC_AUTH_TOKEN" = configured
test -z "${CLAUDE_CODE_OAUTH_TOKEN+x}"`},
		{"custom-settings", map[string]string{"CLAUDE_CONFIG_DIR": dir}, nil,
			`test "$ANTHROPIC_AUTH_TOKEN" = configured
test "$ANTHROPIC_BASE_URL" = http://localhost:9000`},
		{"oauth", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "native"}, nil,
			`test "$CLAUDE_CODE_OAUTH_TOKEN" = native
case " $* " in *" --bare "*) exit 13;; esac`},
		{"api-key", map[string]string{"ANTHROPIC_API_KEY": "api", "ANTHROPIC_BASE_URL": "http://localhost:9090"}, nil,
			`test "$ANTHROPIC_API_KEY" = api
test "$ANTHROPIC_BASE_URL" = http://localhost:9090`},
		{"connection", map[string]string{"HOME": home, "PROVIDER_KEY": "chosen", "ANTHROPIC_API_KEY": "ambient", "CLAUDE_CODE_OAUTH_TOKEN": "ambient", "ANTHROPIC_BASE_URL": "http://localhost:9090"}, conn,
			`test "$ANTHROPIC_AUTH_TOKEN" = chosen
test "$ANTHROPIC_BASE_URL" = http://127.0.0.1:9
test -z "${CLAUDE_CODE_OAUTH_TOKEN+x}${CLAUDE_SECURESTORAGE_CONFIG_DIR+x}${ANTHROPIC_API_KEY+x}${ANTHROPIC_MODEL+x}${PROVIDER_KEY+x}"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := PiOptions{WorkCacheDir: t.TempDir(), Timeout: 5 * time.Second, Model: "configured", Connection: tc.conn, ReservedEnv: map[string]bool{"PROVIDER_KEY": true}}
			if tc.name == "reserved" {
				opts.ReservedEnv["CLAUDE_CODE_OAUTH_TOKEN"] = true
			}
			a := NewClaudeAgent(opts, "", tc.env)
			a.bin = writeSpecScript(t, "claude", "#!/bin/sh\nset -eu\ncat >/dev/null\n"+tc.check+`
echo '{"type":"system","subtype":"init","tools":[]}'
echo '{"type":"result","subtype":"success","result":"hello"}'
`)
			got, err := Discuss(t.Context(), a, Request{Turns: []Turn{{Text: "x"}}})
			if err != nil || got.Reply != "hello" {
				t.Fatalf("got %+v err %v", got, err)
			}
		})
	}
}

func TestClaudeAgentBadSettings(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"env":{"ANTHROPIC_API_KEY":"private"`), 0600); err != nil {
		t.Fatal(err)
	}
	a := newTestClaudeAgent(t, writeClaudeFake(t))
	a.snapshots.env = map[string]string{"CLAUDE_CONFIG_DIR": dir}
	_, err := Discuss(t.Context(), a, Request{Turns: []Turn{{Text: "x"}}})
	if err == nil || !strings.Contains(err.Error(), "settings.json") || strings.Contains(err.Error(), "private") {
		t.Fatalf("settings error = %v", err)
	}
}

func TestClaudeAgentWithoutNativeLogin(t *testing.T) {
	a := NewClaudeAgent(PiOptions{WorkCacheDir: t.TempDir(), Timeout: 5 * time.Second}, "", map[string]string{"HOME": t.TempDir()})
	a.bin = writeClaudeFake(t,
		`{"type":"system","subtype":"init","tools":[]}`,
		`{"type":"assistant","error":"authentication_failed","message":{"content":[{"type":"text","text":"sensitive detail"}]}}`)
	_, err := Discuss(t.Context(), a, Request{Turns: []Turn{{Text: "x"}}})
	if err == nil || !strings.Contains(err.Error(), "claude auth login") || strings.Contains(err.Error(), "sensitive detail") {
		t.Fatalf("native login error = %v", err)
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

func TestClaudeMCPNull(t *testing.T) {
	ctx, turn := withTools(context.Background(), []toolDefinition{{Name: "cancel"}})
	m := &claudeMCPServer{ctx: ctx, path: "/turn"}
	r := httptest.NewRequest("POST", "/turn", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cancel","arguments":null}}`))
	w := httptest.NewRecorder()
	m.handle(w, r)
	if calls, err := turn.result(); len(calls) != 0 || err == nil || !strings.Contains(w.Body.String(), `"error"`) {
		t.Fatalf("invalid args accepted: %+v %v %s", calls, err, w.Body.String())
	}
}
