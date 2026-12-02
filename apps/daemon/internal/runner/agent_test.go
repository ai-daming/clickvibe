package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
)

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCLIRunPi(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "pi", `#!/bin/sh
printf '%s\n' "$@" > args.txt
sleep 0.15
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"text","text":"partial"}],"usage":{"input":4,"output":2}}}'
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"hello world"}],"usage":{"input":8,"output":3}}}'
`)
	var pid int
	var marker string
	hooks := Hooks{Started: func(p int, m string) error { pid, marker = p, m; return nil }}

	res, err := CLI{}.Run(context.Background(), AgentRequest{
		Role:    config.Role{Backend: "pi", Model: "opus"},
		WorkDir: dir, SessionDir: filepath.Join(dir, "sessions"),
		Prompt: "do it",
	}, hooks)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "hello world" {
		t.Fatalf("text = %q, want %q", res.Text, "hello world")
	}
	if res.Usage.In != 12 || res.Usage.Out != 5 {
		t.Fatalf("usage = %+v, want {12 5}", res.Usage)
	}
	if pid == 0 || marker == "" {
		t.Fatal("expected Started hook with pid and marker")
	}
	args, err := os.ReadFile(filepath.Join(dir, "args.txt"))
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Fields(string(args))
	for _, want := range []string{"-p", "--mode", "json", "--session-id", "--model", "opus"} {
		found := false
		for _, a := range argv {
			if a == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("argv missing %q: %v", want, argv)
		}
	}
}

func TestCLIRunPiResume(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "pi", `#!/bin/sh
printf '%s\n' "$@" > args.txt
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"resumed"}],"usage":{"input":1,"output":1}}}'
`)
	id := "11111111-1111-4111-8111-111111111111"
	path := filepath.Join(dir, "test_"+id+".jsonl")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"type":"session","id":%q,"cwd":%q}`, id, dir)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := CLI{}.Run(context.Background(), AgentRequest{
		Role:      config.Role{Backend: "pi"},
		WorkDir:   dir,
		Prompt:    "fix",
		SessionID: id, SessionDir: dir,
		Resume: true,
	}, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "resumed" {
		t.Fatalf("text = %q", res.Text)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	argv := strings.Fields(string(args))
	if !contains(argv, "--session") || !contains(argv, path) {
		t.Fatalf("resume argv wrong: %v", argv)
	}
}

func TestCLIPreservesUsageWhenAgentFails(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "pi", `#!/bin/sh
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","usage":{"input":4,"output":2}}}'
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"error","usage":{"input":8,"output":3}}}'
`)
	res, err := CLI{}.Run(context.Background(), AgentRequest{
		Role: config.Role{Backend: "pi"}, WorkDir: dir, ReadOnly: true,
	}, Hooks{})
	if err == nil || res.Usage != (Usage{In: 12, Out: 5}) {
		t.Fatalf("failed run = %+v, %v; want an error with the reported usage", res, err)
	}
}

func TestCLIRunACPRawFallback(t *testing.T) {
	dir := t.TempDir()
	bin := writeScript(t, dir, "fakeacp", `#!/bin/sh
echo "plain line one"
echo "plain line two"
`)
	t.Setenv("CLICKVIBE_ACP_BRIDGE", bin)
	res, err := CLI{}.Run(context.Background(), AgentRequest{
		Role:    config.Role{Backend: "acp"},
		WorkDir: dir,
		Prompt:  "hi",
	}, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "plain line one") || !strings.Contains(res.Text, "plain line two") {
		t.Fatalf("raw fallback text = %q", res.Text)
	}
}

func TestCLIRunCodex(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "codex", `#!/bin/sh
echo '{"type":"error","message":"Reconnecting... 2/5 (workspace routing discovery timed out)"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"codex says hi"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":7,"output_tokens":3}}'
`)
	res, err := CLI{}.Run(context.Background(), AgentRequest{
		Role:    config.Role{Backend: "codex"},
		WorkDir: dir,
		Prompt:  "hi",
	}, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "codex says hi" || res.Usage.In != 7 || res.Usage.Out != 3 {
		t.Fatalf("result = %+v", res)
	}
}

func TestCLIRunCodexSurfacesTerminalErrorAfterReconnect(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "codex", `#!/bin/sh
echo '{"type":"error","message":"Reconnecting... 2/5 (workspace routing discovery timed out)"}'
echo '{"type":"turn.failed","error":{"message":"workspace routing discovery timed out at https://chatgpt.com/backend-api/mcp?secret=sample-secret; token=sample-private-value"}}'
exit 1
`)
	_, err := CLI{}.Run(t.Context(), AgentRequest{Role: config.Role{Backend: "codex"}, WorkDir: dir}, Hooks{})
	if err == nil || !strings.Contains(err.Error(), "codex agent: workspace routing discovery timed out") {
		t.Fatalf("terminal detail missing: %v", err)
	}
	for _, raw := range []string{"Reconnecting", "sample-secret", "sample-private-value"} {
		if strings.Contains(err.Error(), raw) {
			t.Fatalf("unexpected detail in group-facing error: %v", err)
		}
	}
}

func TestCLIRunCodexSurfacesStderrFailureWithoutJSON(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "codex", "#!/bin/sh\necho 'ERROR: no matching model configured' >&2\nexit 1\n")
	_, err := CLI{}.Run(t.Context(), AgentRequest{Role: config.Role{Backend: "codex"}, WorkDir: dir}, Hooks{})
	if err == nil || !strings.Contains(err.Error(), "no matching model configured") || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("exit details missing: %v", err)
	}
}

func TestUnknownBackend(t *testing.T) {
	dir := t.TempDir()
	_, err := CLI{}.Run(context.Background(), AgentRequest{
		Role:    config.Role{Backend: "nope"},
		WorkDir: dir,
	}, Hooks{})
	if err == nil || !strings.Contains(err.Error(), "unsupported agent backend") {
		t.Fatalf("err = %v", err)
	}
}

func TestAvailableAndMarker(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if Available()["pi"] {
		t.Fatal("pi should be unavailable on an empty PATH")
	}
	writeScript(t, dir, "pi", "#!/bin/sh\nexit 0\n")
	if !Available()["pi"] {
		t.Fatal("pi should be available")
	}
	if ProcessAlive(context.Background(), -1, "linux/x/1") {
		t.Fatal("pid <= 0 must not be alive")
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestCLILargeStderrAndBoundedProgress(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "pi", `#!/bin/sh
dd if=/dev/zero bs=65536 count=32 >&2
echo '{"type":"tool_execution_start","toolName":"read","args":{"token":"do-not-stream"}}'
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"done"}]}}'
`)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var streamed []string
	result, err := CLI{}.Run(ctx, AgentRequest{
		Role: config.Role{Backend: "pi"}, WorkDir: dir, ReadOnly: true,
	}, Hooks{Progress: func(raw json.RawMessage) error {
		streamed = append(streamed, string(raw))
		return nil
	}})
	if err != nil || result.Text != "done" || len(streamed) != 2 || strings.Contains(strings.Join(streamed, ","), "do-not-stream") {
		t.Fatalf("run with large stderr and metadata-only streaming: result=%+v %v progress=%v", result, err, streamed)
	}
}

// TestTraceNormalization covers classification of raw stdout events into
// normalized NDJSON types with the entire native event preserved as detail,
// and all stderr delivered as raw lines.
func TestTraceNormalization(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "pi", `#!/bin/sh
echo '{"type":"message_update","assistantMessageEvent":{"type":"thinking_start"}}'
echo '{"type":"tool_execution_start","toolName":"read","args":{"path":"/tmp/a.go"}}'
echo '{"type":"tool_execution_start","toolName":"bash","args":{"command":"ls"}}'
echo '{"type":"tool_execution_start","toolName":"edit","args":{"path":"/tmp/a.go"}}'
echo 'not json noise'
echo 'boom stderr' >&2
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"final answer"}],"usage":{"input":5,"output":2}}}'
`)
	var entries []runlog.Entry
	res, err := CLI{}.Run(context.Background(), AgentRequest{
		Role: config.Role{Backend: "pi"}, WorkDir: dir, ReadOnly: true,
	}, Hooks{Trace: func(e runlog.Entry) error {
		entries = append(entries, e)
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "final answer" {
		t.Fatalf("text = %q", res.Text)
	}
	byType := map[string][]runlog.Entry{}
	for _, e := range entries {
		byType[e.Type] = append(byType[e.Type], e)
	}
	for _, typ := range []string{"thinking", "file_read", "bash", "file_edit", "message", "stderr", "result"} {
		if len(byType[typ]) == 0 {
			t.Fatalf("missing trace type %q in %d entries", typ, len(entries))
		}
	}
	// Native event preserved verbatim as detail.
	var msgDetail map[string]any
	d, ok := byType["message"][0].Detail.(json.RawMessage)
	if !ok {
		t.Fatalf("message detail type %T", byType["message"][0].Detail)
	}
	if err := json.Unmarshal(d, &msgDetail); err != nil {
		t.Fatalf("message detail not valid json: %v", err)
	}
	if msgDetail["type"] != "message_end" {
		t.Fatalf("native detail lost: %s", d)
	}
	if byType["message"][0].TokensIn != 5 || byType["message"][0].TokensOut != 2 {
		t.Fatalf("message tokens = %+v", byType["message"][0])
	}
	// All stderr as raw lines.
	var stderrRaw []string
	for _, e := range byType["stderr"] {
		s, ok := e.Detail.(string)
		if !ok {
			t.Fatalf("stderr detail type %T", e.Detail)
		}
		stderrRaw = append(stderrRaw, s)
	}
	if !contains(stderrRaw, "boom stderr") {
		t.Fatalf("stderr raw lines missing: %v", stderrRaw)
	}
	// Non-JSON stdout line normalized as turn with raw detail.
	noise := false
	for _, e := range byType["turn"] {
		if s, ok := e.Detail.(string); ok && s == "not json noise" {
			noise = true
		}
	}
	if !noise {
		t.Fatalf("non-json stdout line not traced as turn: %+v", byType["turn"])
	}
	// Trace errors abort promptly.
	if _, err := (CLI{}).Run(context.Background(), AgentRequest{
		Role: config.Role{Backend: "pi"}, WorkDir: dir, ReadOnly: true,
	}, Hooks{Trace: func(runlog.Entry) error { return fmt.Errorf("trace sink down") }}); err == nil || !strings.Contains(err.Error(), "trace sink down") {
		t.Fatalf("trace error not propagated: %v", err)
	}
}

func TestPiReadsFinalResultAfterMoreThanTwentyThousandEvents(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "pi", `#!/bin/sh
i=0
while [ "$i" -lt 20001 ]; do
  printf '%s\n' '{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"fragment"}}'
  i=$((i + 1))
done
printf '%s\n' '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"done"}]}}'
`)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var events int
	result, err := CLI{}.Run(ctx, AgentRequest{
		Role: config.Role{Backend: "pi"}, WorkDir: dir, ReadOnly: true,
	}, Hooks{Trace: func(runlog.Entry) error {
		events++
		return nil
	}})
	if err != nil || result.Text != "done" || events < 20002 {
		t.Fatalf("Pi result=%+v, events=%d, error=%v", result, events, err)
	}
}

func TestActivityUsesWorktreeRelativePaths(t *testing.T) {
	state := parseState{backend: "pi", workDir: t.TempDir()}
	path := filepath.Join(state.workDir, "web", "src", "routes.tsx")
	var entry runlog.Entry
	hooks := Hooks{Trace: func(value runlog.Entry) error {
		entry = value
		return nil
	}}
	if err := state.ingest(fmt.Appendf(nil, `{"type":"tool_execution_start","toolName":"read","args":{"path":%q}}`, path), hooks); err != nil {
		t.Fatal(err)
	}
	if entry.Action != "file_read web/src/routes.tsx" {
		t.Fatalf("Pi activity = %q", entry.Action)
	}
	state.backend = "codex"
	if err := state.ingest(fmt.Appendf(nil, `{"type":"item.completed","item":{"type":"file_change","changes":[{"path":%q}]}}`, path), hooks); err != nil {
		t.Fatal(err)
	}
	if entry.Action != "file_edit web/src/routes.tsx" {
		t.Fatalf("Codex activity = %q", entry.Action)
	}
	if state.activityPath(filepath.Join(state.workDir, "..", "outside")) != "" {
		t.Fatal("external path was exposed")
	}
}

// TestAgentRequestEnvNoTokenLeak verifies exact explicit overrides land in the
// child, stale inherited CLICKVIBE_* worker context and bearer tokens are
// stripped, only the daemon-private socket CLICKVIBE_* variable is allowed,
// and protected overrides are rejected.
func TestAgentRequestEnvNoTokenLeak(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CLICKVIBE_TASK_ID", "stale-task")
	t.Setenv("CLICKVIBE_PARENT_RUN_ID", "stale-run")
	t.Setenv("CLICKVIBE_DAEMON_TOKEN", "secret-token")
	t.Setenv("GH_TOKEN", "gh-secret")
	t.Setenv("MY_OVERRIDE", "parent-value")
	writeScript(t, dir, "pi", `#!/bin/sh
printf '%s\n' "worker=${CLICKVIBE_WORKER_ENDPOINT-}" "task=${CLICKVIBE_TASK_ID-}" "parent=${CLICKVIBE_PARENT_RUN_ID-}" "bearer=${CLICKVIBE_DAEMON_TOKEN-}" "gh=${GH_TOKEN-}" "override=${MY_OVERRIDE-}" > env.txt
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok"}],"usage":{"input":1,"output":1}}}'
`)
	res, err := CLI{}.Run(context.Background(), AgentRequest{
		Role:    config.Role{Backend: "pi"},
		WorkDir: dir, ReadOnly: true,
		Env: map[string]string{
			"CLICKVIBE_WORKER_ENDPOINT": "/tmp/clickvibe-testing",
			"MY_OVERRIDE":               "child-value",
		},
	}, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "ok" {
		t.Fatalf("text = %q", res.Text)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	childEnv := string(raw)
	if !strings.Contains(childEnv, "worker=/tmp/clickvibe-testing") {
		t.Fatalf("worker endpoint env override missing:\n%s", childEnv)
	}
	if !strings.Contains(childEnv, "override=child-value") {
		t.Fatalf("exact override missing:\n%s", childEnv)
	}
	if strings.Contains(childEnv, "override=parent-value") {
		t.Fatalf("override did not replace inherited value:\n%s", childEnv)
	}
	for _, leaked := range []string{"secret-token", "gh-secret", "stale-task", "stale-run"} {
		if strings.Contains(childEnv, leaked) {
			t.Fatalf("leaked %q in child env:\n%s", leaked, childEnv)
		}
	}
	if _, err := (CLI{}).Run(context.Background(), AgentRequest{
		Role: config.Role{Backend: "pi"}, WorkDir: dir, ReadOnly: true,
		Env: map[string]string{"CLICKVIBE_DAEMON_TOKEN": "sneaky"},
	}, Hooks{}); err == nil || !strings.Contains(err.Error(), "refusing protected child env override") {
		t.Fatalf("token override not rejected: %v", err)
	}
	if _, err := (CLI{}).Run(context.Background(), AgentRequest{
		Role: config.Role{Backend: "pi"}, WorkDir: dir, ReadOnly: true,
		Env: map[string]string{"CLICKVIBE_UNRECOGNIZED_CONTEXT": "sneaky"},
	}, Hooks{}); err == nil || !strings.Contains(err.Error(), "refusing protected child env override") {
		t.Fatalf("worker context override not rejected: %v", err)
	}
}

func TestCodexLeadGrantsStableTaskWorkerRoot(t *testing.T) {
	root := t.TempDir()
	for _, resume := range []bool{false, true} {
		endpoint := filepath.Join(root, fmt.Sprintf("lead-%t", resume))
		args, err := buildArgv("codex", AgentRequest{
			Role: config.Role{Backend: "codex"}, Resume: resume, SessionID: "session-started",
			Env: map[string]string{"CLICKVIBE_WORKER_ENDPOINT": endpoint, "CLICKVIBE_WORKER_ROOT": root},
		})
		if err != nil {
			t.Fatal(err)
		}
		for i, arg := range args {
			if arg == "exec" && (i < 2 || args[i-2] != "--add-dir" || args[i-1] != root) {
				t.Fatalf("task root is not an exec-global writable directory: %v", args)
			}
		}
		if !contains(args, root) || contains(args, endpoint) || contains(args, "sandbox_workspace_write.network_access=true") {
			t.Fatalf("unsafe or missing Lead configuration: %v", args)
		}
	}
	args, err := buildArgv("codex", AgentRequest{ReadOnly: true})
	if err != nil || contains(args, "--add-dir") {
		t.Fatalf("readonly reviewer has an unexpected endpoint grant: %v, %v", args, err)
	}
}

func TestCLINotifiesConfirmedSessionBeforeResult(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeScript(t, dir, "codex", `#!/bin/sh
echo '{"type":"thread.started","thread_id":"real-thread"}'
echo '{"type":"thread.started","thread_id":"real-thread"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"ready"}}'
`)
	var observed []string
	result, err := CLI{}.Run(context.Background(), AgentRequest{
		Role: config.Role{Backend: "codex"}, WorkDir: dir, SessionID: "provisional",
	}, Hooks{
		Session: func(id string) error {
			observed = append(observed, id)
			return nil
		},
		Trace: func(event runlog.Entry) error {
			if event.Type == "message" {
				observed = append(observed, "message")
			}
			return nil
		},
	})
	if err != nil || result.SessionID != "real-thread" || strings.Join(observed, ",") != "real-thread,message" {
		t.Fatalf("session ordering: result=%+v err=%v events=%v", result, err, observed)
	}
}
