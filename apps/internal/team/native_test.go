package team

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func nativeWriteFile(t *testing.T, root, rel string, data []byte) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return full
}

func nativeFileByName(files []nativeFile, name string) (nativeFile, bool) {
	for _, f := range files {
		if f.Name == name {
			return f, true
		}
	}
	return nativeFile{}, false
}

func nativeGapReasons(gaps []nativeGap) []string {
	var out []string
	for _, g := range gaps {
		out = append(out, g.Reason)
	}
	return out
}

func TestNativeDisabledFlags(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want string
	}{
		{"pi disabled", []string{"/usr/bin/pi", "--no-session", "-p"}, "--no-session"},
		{"pi false value", []string{"pi", "--no-session=false", "-p"}, ""},
		{"pi after terminator", []string{"pi", "-p", "--", "--no-session"}, ""},
		{"codex disabled", []string{"codex", "exec", "--ephemeral", "-"}, "--ephemeral"},
		{"codex explicit true", []string{"codex", "exec", "--ephemeral=true"}, "--ephemeral"},
		{"codex false", []string{"codex", "exec", "--ephemeral=false"}, ""},
		{"claude disabled", []string{"claude", "-p", "--no-session-persistence"}, "--no-session-persistence"},
		{"claude false", []string{"claude", "-p", "--no-session-persistence=false"}, ""},
		{"unknown", []string{"other", "--no-session"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nativeSessionlessFlag(tc.argv); got != tc.want {
				t.Fatalf("nativeSessionlessFlag = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNativePlanPreservesArgvAndReportsMigrationHint(t *testing.T) {
	argv := []string{"pi", "--no-session", "--tools", "read,bash", "-p"}
	plan := planNativeCapture(argv, "/tmp/state")
	if plan.CLI != nativeCLIPi || plan.Persistence {
		t.Fatalf("unexpected plan %+v", plan)
	}
	if len(plan.DisabledFlags) != 1 || plan.DisabledFlags[0] != "--no-session" {
		t.Fatalf("flags = %v", plan.DisabledFlags)
	}
	if len(plan.Notes) != 1 || !strings.Contains(plan.Notes[0], "remove --no-session") {
		t.Fatalf("notes = %v", plan.Notes)
	}
	if argv[1] != "--no-session" {
		t.Fatal("plan mutated argv")
	}
}

func TestNativeDiscoveryAllowlistAndNoSymlinkFollow(t *testing.T) {
	t.Run("codex", func(t *testing.T) {
		state := t.TempDir()
		host := t.TempDir()
		secret := nativeWriteFile(t, host, "secret.txt", []byte("host-secret"))
		nativeWriteFile(t, state, "config.toml", []byte("model = \"x\""))
		nativeWriteFile(t, state, "history.jsonl", []byte(`{"session_id":"s","text":"hello"}`))
		nativeWriteFile(t, state, "sessions/2026/12/22/rollout-1.jsonl", []byte("{}\n"))
		nativeWriteFile(t, state, "sessions/2026/12/22/rollout-2.jsonl.zst", []byte("compressed"))
		nativeWriteFile(t, state, "sessions/2026/12/22/notes.txt", []byte("not a session"))
		if err := os.Symlink(secret, filepath.Join(state, "sessions", "2026", "12", "22", "rollout-link.jsonl")); err != nil {
			t.Fatal(err)
		}
		files, gaps := discoverNativeFiles(nativeCLICodex, state, nil)
		if len(files) != 3 {
			t.Fatalf("files = %+v", files)
		}
		if _, ok := nativeFileByName(files, "history.jsonl"); !ok {
			t.Fatal("history missing")
		}
		if f, ok := nativeFileByName(files, "sessions/2026/12/22/rollout-2.jsonl.zst"); !ok || f.Encoding != "zstd" || f.Format != "codex-rollout-jsonl" {
			t.Fatalf("zstd rollout = %+v %v", f, ok)
		}
		if len(gaps) != 1 || gaps[0].Reason != nativeGapUnsafeEntry || gaps[0].File != "sessions/2026/12/22/rollout-link.jsonl" {
			t.Fatalf("gaps = %+v", gaps)
		}
		for _, g := range gaps {
			if strings.Contains(g.Detail, state) || strings.Contains(g.Detail, host) {
				t.Fatalf("gap leaked private path: %+v", g)
			}
		}
	})
	t.Run("claude", func(t *testing.T) {
		state := t.TempDir()
		nativeWriteFile(t, state, "projects/-slug/uuid.jsonl", []byte("{}\n"))
		nativeWriteFile(t, state, "projects/-slug/uuid/subagents/agent-a.jsonl", []byte("{}\n"))
		nativeWriteFile(t, state, "projects/-slug/uuid/subagents/agent-a.meta.json", []byte("{}"))
		nativeWriteFile(t, state, "projects/-slug/uuid/tool-results/out.txt", []byte("result"))
		nativeWriteFile(t, state, "projects/-slug/memory/MEMORY.md", []byte("memory"))
		nativeWriteFile(t, state, "projects/-slug/uuid/skills/other.jsonl", []byte("{}\n"))
		files, gaps := discoverNativeFiles(nativeCLIClaude, state, nil)
		if len(gaps) != 0 {
			t.Fatalf("gaps = %+v", gaps)
		}
		if len(files) != 3 {
			t.Fatalf("files = %+v", files)
		}
		if f, ok := nativeFileByName(files, "projects/-slug/uuid/tool-results/out.txt"); !ok || f.Kind != "claude_tool_result" {
			t.Fatalf("tool result = %+v %v", f, ok)
		}
	})
	t.Run("pi", func(t *testing.T) {
		state := t.TempDir()
		host := t.TempDir()
		secret := nativeWriteFile(t, host, "secret.jsonl", []byte("host"))
		nativeWriteFile(t, state, "sessions/slug/2026-12-22_uuid.jsonl", []byte("{}\n"))
		nativeWriteFile(t, state, "sessions/slug/notes.txt", []byte("nope"))
		if err := os.Symlink(secret, filepath.Join(state, "sessions", "slug", "link.jsonl")); err != nil {
			t.Fatal(err)
		}
		files, gaps := discoverNativeFiles(nativeCLIPi, state, nil)
		if len(files) != 1 || files[0].Name != "sessions/slug/2026-12-22_uuid.jsonl" {
			t.Fatalf("files = %+v", files)
		}
		if len(gaps) != 1 || gaps[0].Reason != nativeGapUnsafeEntry {
			t.Fatalf("gaps = %+v", gaps)
		}
	})
}

func TestOpenNativeFileRefusesSymlinkSwap(t *testing.T) {
	state := t.TempDir()
	host := t.TempDir()
	path := nativeWriteFile(t, state, "sessions/slug/a.jsonl", []byte("session\n"))
	files, _ := discoverNativeFiles(nativeCLIPi, state, nil)
	if len(files) != 1 {
		t.Fatalf("files = %+v", files)
	}
	secret := nativeWriteFile(t, host, "secret", []byte("host secret"))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, path); err != nil {
		t.Fatal(err)
	}
	if _, err := openNativeFile(files[0]); err == nil {
		t.Fatal("openNativeFile followed a swapped symlink")
	}
}

// TestSpoolNativeCaptureOutcomeClassification: the capture classifies its
// own outcome by value, never by diagnostic wording — any discovery or copy
// read failure, even with other files spooled, is retryable, while an
// expected absence (a clean source with no allowlisted files, a disabled
// flag, an unsupported CLI) is final. A hard spool error is returned bare,
// never as a source outcome.
func TestSpoolNativeCaptureOutcomeClassification(t *testing.T) {
	classify := func(t *testing.T, err error) *nativeCaptureOutcome {
		t.Helper()
		var outcome *nativeCaptureOutcome
		if !errors.As(err, &outcome) {
			t.Fatalf("err %v is not a classified nativeCaptureOutcome", err)
		}
		return outcome
	}
	t.Run("partial copy failure is retryable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads through permission bits")
		}
		state := t.TempDir()
		nativeWriteFile(t, state, "sessions/a/rollout-ok.jsonl", []byte("{\"ok\":true}\n"))
		blocked := nativeWriteFile(t, state, "sessions/b/rollout-blocked.jsonl", []byte("{\"blocked\":true}\n"))
		if err := os.Chmod(blocked, 0o000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(blocked, 0o600)
		ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
		outcome := classify(t, err)
		if !outcome.retryable() || outcome.kind != nativeOutcomeReadFailure {
			t.Fatalf("a partial capture may still yield uncaptured bytes and is retryable: %+v", outcome)
		}
		if len(ev.NativeFiles) != 1 {
			t.Fatalf("the readable file still spools: %+v", ev.NativeFiles)
		}
	})
	t.Run("discovery failure with a spooled file is retryable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads through permission bits")
		}
		state := t.TempDir()
		nativeWriteFile(t, state, "sessions/a/rollout-ok.jsonl", []byte("{\"ok\":true}\n"))
		nativeWriteFile(t, state, "sessions/b/rollout-hidden.jsonl", []byte("{\"hidden\":true}\n"))
		if err := os.Chmod(filepath.Join(state, "sessions", "b"), 0o000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(filepath.Join(state, "sessions", "b"), 0o700)
		ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
		outcome := classify(t, err)
		if !outcome.retryable() || outcome.kind != nativeOutcomeReadFailure {
			t.Fatalf("a discovery failure beside a spooled file is retryable: %+v", outcome)
		}
		if len(ev.NativeFiles) != 1 {
			t.Fatalf("the readable file still spools: %+v", ev.NativeFiles)
		}
	})
	t.Run("discovery failure with nothing found is retryable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads through permission bits")
		}
		state := t.TempDir()
		nativeWriteFile(t, state, "sessions/b/rollout-hidden.jsonl", []byte("{\"hidden\":true}\n"))
		if err := os.Chmod(filepath.Join(state, "sessions", "b"), 0o000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(filepath.Join(state, "sessions", "b"), 0o700)
		_, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
		outcome := classify(t, err)
		if !outcome.retryable() {
			t.Fatalf("a discovery failure is retryable even when nothing was found: %+v", outcome)
		}
	})
	t.Run("every file unreadable is retryable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads through permission bits")
		}
		state := t.TempDir()
		blocked := nativeWriteFile(t, state, "sessions/a/rollout-only.jsonl", []byte("{\"only\":true}\n"))
		if err := os.Chmod(blocked, 0o000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(blocked, 0o600)
		_, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
		if !classify(t, err).retryable() {
			t.Fatal("an unreadable source with the source present is retryable")
		}
	})
	t.Run("expected absence is final", func(t *testing.T) {
		state := t.TempDir()
		nativeWriteFile(t, state, "config/unrelated.json", []byte("{}\n"))
		_, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
		outcome := classify(t, err)
		if outcome.retryable() || outcome.kind != nativeOutcomeExpectedMissing {
			t.Fatalf("a clean source with no allowlisted files must not pin a later attempt: %+v", outcome)
		}
	})
	t.Run("missing state directory is expected absence", func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "never-created")
		_, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
		outcome := classify(t, err)
		if outcome.retryable() || outcome.kind != nativeOutcomeExpectedMissing {
			t.Fatalf("a cleanly absent state directory is an expected absence: %+v", outcome)
		}
	})
	t.Run("disabled flag and unsupported CLI are final", func(t *testing.T) {
		state := t.TempDir()
		_, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"pi", "--no-session", "-p"}, state), nil)
		if classify(t, err).retryable() {
			t.Fatal("a disabled flag is final")
		}
		_, err = spoolNativeCapture(t.TempDir(), nativeCapturePlan{}, nil)
		if classify(t, err).retryable() {
			t.Fatal("an unsupported CLI is final")
		}
	})
	t.Run("hard spool error stays bare", func(t *testing.T) {
		state := t.TempDir()
		nativeWriteFile(t, state, "sessions/a/rollout-ok.jsonl", []byte("{\"ok\":true}\n"))
		spool := t.TempDir()
		// A directory at evidence.json makes the evidence write fail: a
		// spool failure, never a statement about the source.
		if err := os.Mkdir(filepath.Join(spool, nativeEvidenceName), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := spoolNativeCapture(spool, planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
		var outcome *nativeCaptureOutcome
		if err == nil || errors.As(err, &outcome) {
			t.Fatalf("a hard spool error is returned bare, not as a source outcome: %v", err)
		}
	})
}

func TestSpoolNativeCaptureExactBytesAndGaps(t *testing.T) {
	t.Run("exact bytes and evidence", func(t *testing.T) {
		state := t.TempDir()
		body := `{"type":"session","version":3,"id":"sess-pi","timestamp":"2026-12-22T00:00:00.000Z"}` + "\n" +
			`{"type":"message","timestamp":"2026-12-22T00:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"hello"}],"timestamp":1}}` + "\n"
		nativeWriteFile(t, state, "sessions/slug/2026-12-22_sess.jsonl", []byte(body))
		spool := t.TempDir()
		ev, err := spoolNativeCapture(spool, planNativeCapture([]string{"pi", "-p"}, state), nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(spool, "native", "sessions/slug/2026-12-22_sess.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != body {
			t.Fatal("spooled native bytes differ from source")
		}
		raw, err := os.ReadFile(filepath.Join(spool, "evidence.json"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), state) {
			t.Fatal("evidence leaked private state path")
		}
		var decoded nativeEvidence
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.CLI != nativeCLIPi || decoded.NativeSessionID != "sess-pi" || len(decoded.Prompts) != 1 || decoded.Prompts[0].Text != "hello" {
			t.Fatalf("evidence = %+v", decoded)
		}
		if ev.NativeSessionID != "sess-pi" {
			t.Fatalf("returned evidence = %+v", ev)
		}
	})
	t.Run("disabled flag writes evidence and explicit gap", func(t *testing.T) {
		state := t.TempDir()
		spool := t.TempDir()
		_, err := spoolNativeCapture(spool, planNativeCapture([]string{"pi", "--no-session", "-p"}, state), nil)
		if err == nil || !strings.Contains(err.Error(), "disabled-by-flag") || !strings.Contains(err.Error(), "remove --no-session") {
			t.Fatalf("err = %v", err)
		}
		raw, rerr := os.ReadFile(filepath.Join(spool, "evidence.json"))
		if rerr != nil {
			t.Fatal(rerr)
		}
		var ev nativeEvidence
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if len(ev.Gaps) == 0 || ev.Gaps[0].Reason != nativeGapDisabledByFlag {
			t.Fatalf("gaps = %+v", ev.Gaps)
		}
		if len(ev.Observations) == 0 || !strings.Contains(ev.Observations[0], "remove --no-session") {
			t.Fatalf("observations = %+v", ev.Observations)
		}
	})
	t.Run("missing native files expected missing", func(t *testing.T) {
		state := t.TempDir()
		spool := t.TempDir()
		_, err := spoolNativeCapture(spool, planNativeCapture([]string{"claude", "-p"}, state), []byte("plain final text"))
		if err == nil || !strings.Contains(err.Error(), "expected-missing") {
			t.Fatalf("err = %v", err)
		}
		raw, rerr := os.ReadFile(filepath.Join(spool, "evidence.json"))
		if rerr != nil {
			t.Fatal(rerr)
		}
		var ev nativeEvidence
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if len(ev.Gaps) != 1 || ev.Gaps[0].Reason != nativeGapExpectedMissing {
			t.Fatalf("gaps = %+v", ev.Gaps)
		}
		if ev.FinalText != "" {
			t.Fatalf("plain stdout invented structured facts: %+v", ev)
		}
	})
	t.Run("malformed trailing line keeps exact raw and records gap", func(t *testing.T) {
		state := t.TempDir()
		body := `{"type":"session","version":3,"id":"s","timestamp":"2026-12-22T00:00:00Z"}` + "\n" + `{"type":"message","timestamp":"2026-12-22T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"hi"}]}}` + "\n" + `{"type":"message","trunc`
		nativeWriteFile(t, state, "sessions/slug/a.jsonl", []byte(body))
		spool := t.TempDir()
		ev, err := spoolNativeCapture(spool, planNativeCapture([]string{"pi", "-p"}, state), nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(spool, "native", "sessions/slug/a.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != body {
			t.Fatal("raw partial bytes were not preserved exactly")
		}
		found := false
		for _, g := range ev.Gaps {
			if g.Reason == nativeGapTruncatedRecord && g.File == "sessions/slug/a.jsonl" {
				found = true
			}
		}
		if !found {
			t.Fatalf("gaps = %+v", ev.Gaps)
		}
		if len(ev.Prompts) != 1 || ev.Prompts[0].Text != "hi" {
			t.Fatalf("parsed prefix lost: %+v", ev.Prompts)
		}
	})
}

func TestParsePiEvidence(t *testing.T) {
	fixture := strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-pi","timestamp":"2026-12-22T00:00:00.000Z","cwd":"/work"}`,
		`{"type":"model_change","id":"m0","parentId":null,"timestamp":"2026-12-22T00:00:00.100Z","provider":"zai","modelId":"glm-test"}`,
		`{"type":"message","id":"m1","parentId":"m0","timestamp":"2026-12-22T00:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"hello"}],"timestamp":1797811201000}}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-22T00:00:02.000Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"working"},{"type":"toolCall","id":"call_1","name":"bash","arguments":{"cmd":"ls"}}],"api":"openai-completions","provider":"zai","model":"glm-test","usage":{"input":12,"output":3,"cacheRead":0,"cost":{"total":0.001}},"stopReason":"toolUse","responseId":"resp_1","durationMs":250,"timestamp":1797811202000}}`,
		`{"type":"message","id":"m3","parentId":"m2","timestamp":"2026-12-22T00:00:02.100Z","message":{"role":"toolResult","toolCallId":"call_1","toolName":"bash","content":[{"type":"text","text":"a.txt"}],"isError":false,"durationMs":12,"timestamp":1797811202100}}`,
		`{"type":"message","id":"m4","parentId":"m3","timestamp":"2026-12-22T00:00:03.000Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"api":"openai-completions","provider":"zai","model":"glm-test","usage":{"input":10,"output":5,"cacheRead":0},"stopReason":"stop","responseId":"resp_2","durationMs":50,"timestamp":1797811203000}}`,
	}, "\n") + "\n"
	state := t.TempDir()
	nativeWriteFile(t, state, "sessions/slug/2026-12-22_sess.jsonl", []byte(fixture))
	spool := t.TempDir()
	ev, err := spoolNativeCapture(spool, planNativeCapture([]string{"pi", "-p"}, state), nil)
	if err != nil {
		t.Fatal(err)
	}
	if ev.CLI != nativeCLIPi || ev.Format != "pi-session-jsonl" || ev.NativeSessionID != "sess-pi" {
		t.Fatalf("header evidence = %+v", ev)
	}
	if len(ev.Prompts) != 1 || ev.Prompts[0].Text != "hello" {
		t.Fatalf("prompts = %+v", ev.Prompts)
	}
	if len(ev.Requests) != 2 {
		t.Fatalf("requests = %+v", ev.Requests)
	}
	r1 := ev.Requests[0]
	if r1.Model != "glm-test" || r1.Provider != "zai" || r1.API != "openai-completions" || r1.RequestID != "resp_1" || r1.StopReason != "toolUse" || r1.Text != "working" {
		t.Fatalf("request 1 = %+v", r1)
	}
	if !strings.Contains(string(r1.Usage), `"cacheRead":0`) || !strings.Contains(string(r1.Usage), `"cost"`) {
		t.Fatalf("raw usage not preserved: %s", r1.Usage)
	}
	if len(ev.ToolCalls) != 1 || ev.ToolCalls[0].ID != "call_1" || ev.ToolCalls[0].Name != "bash" || ev.ToolCalls[0].Request != 1 {
		t.Fatalf("tool calls = %+v", ev.ToolCalls)
	}
	if len(ev.ToolResults) != 1 || ev.ToolResults[0].CallID != "call_1" || ev.ToolResults[0].Name != "bash" || ev.ToolResults[0].IsError == nil || *ev.ToolResults[0].IsError {
		t.Fatalf("tool results = %+v", ev.ToolResults)
	}
	if ev.FinalText != "done" || ev.StopReason != "stop" || ev.Terminal == nil || ev.Terminal.Marker != "pi_stop_reason" || ev.Terminal.StopReason != "stop" {
		t.Fatalf("final = %+v terminal=%+v", ev, ev.Terminal)
	}
	if ev.StartedAt != "2026-12-22T00:00:00.000Z" || ev.EndedAt != "2026-12-22T00:00:03.000Z" {
		t.Fatalf("times = %q .. %q", ev.StartedAt, ev.EndedAt)
	}
}

func TestParsePiToolOnlyAndError(t *testing.T) {
	t.Run("tool only has no final text", func(t *testing.T) {
		fixture := `{"type":"session","version":3,"id":"s","timestamp":"2026-12-22T00:00:00Z"}` + "\n" +
			`{"type":"message","timestamp":"2026-12-22T00:00:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_1","name":"bash","arguments":{"cmd":"ls"}}],"provider":"p","model":"m","stopReason":"toolUse"}}` + "\n"
		state := t.TempDir()
		nativeWriteFile(t, state, "sessions/slug/a.jsonl", []byte(fixture))
		ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"pi", "-p"}, state), nil)
		if err != nil {
			t.Fatal(err)
		}
		if ev.FinalText != "" {
			t.Fatalf("tool-only turn fabricated final text: %q", ev.FinalText)
		}
		if len(ev.Requests) != 1 || ev.Requests[0].StopReason != "toolUse" || len(ev.ToolCalls) != 1 {
			t.Fatalf("evidence = %+v", ev)
		}
		if len(ev.Requests[0].Usage) != 0 {
			t.Fatalf("absent usage was filled: %s", ev.Requests[0].Usage)
		}
	})
	t.Run("error preserves explicit zero usage and cause", func(t *testing.T) {
		fixture := `{"type":"session","version":3,"id":"s","timestamp":"2026-12-22T00:00:00Z"}` + "\n" +
			`{"type":"message","timestamp":"2026-12-22T00:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":""}],"provider":"zai","model":"glm","stopReason":"error","errorMessage":"429: rate limited","usage":{"input":0,"output":0,"totalTokens":0,"cost":{"total":0}},"timestamp":1797811201000}}` + "\n"
		state := t.TempDir()
		nativeWriteFile(t, state, "sessions/slug/a.jsonl", []byte(fixture))
		ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"pi", "-p"}, state), nil)
		if err != nil {
			t.Fatal(err)
		}
		if ev.FinalText != "" || len(ev.Requests) != 1 {
			t.Fatalf("evidence = %+v", ev)
		}
		r := ev.Requests[0]
		if r.IsError == nil || !*r.IsError || r.ErrorKind != "error" || r.Error != "429: rate limited" {
			t.Fatalf("request error = %+v", r)
		}
		if !strings.Contains(string(r.Usage), `"input":0`) || !strings.Contains(string(r.Usage), `"total":0`) {
			t.Fatalf("explicit zero usage lost: %s", r.Usage)
		}
		if len(ev.Errors) != 1 || ev.Errors[0].Message != "429: rate limited" {
			t.Fatalf("errors = %+v", ev.Errors)
		}
	})
}

func TestParseClaudeTranscriptAndStreamResult(t *testing.T) {
	fixture := strings.Join([]string{
		`{"type":"user","message":{"role":"user","content":"hello"},"uuid":"u1","timestamp":"2026-12-22T00:00:00Z","sessionId":"sess-c","version":"2.1.222"}`,
		`{"type":"assistant","message":{"id":"msg_1","type":"message","role":"assistant","model":"glm-test","content":[{"type":"thinking","thinking":"x"}],"stop_reason":"tool_use","usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":0}},"uuid":"a1","timestamp":"2026-12-22T00:00:01Z","sessionId":"sess-c","version":"2.1.222"}`,
		`{"type":"assistant","message":{"id":"msg_1","type":"message","role":"assistant","model":"glm-test","content":[{"type":"text","text":"checking"}],"stop_reason":"tool_use","usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":0}},"uuid":"a2","timestamp":"2026-12-22T00:00:01.100Z","sessionId":"sess-c","version":"2.1.222"}`,
		`{"type":"assistant","message":{"id":"msg_1","type":"message","role":"assistant","model":"glm-test","content":[{"type":"tool_use","id":"call_1","name":"Bash","input":{"command":"ls"}}],"stop_reason":"tool_use","usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":0}},"uuid":"a3","timestamp":"2026-12-22T00:00:01.200Z","sessionId":"sess-c","version":"2.1.222"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"a.txt","is_error":false}]},"toolUseResult":"a.txt","uuid":"u2","timestamp":"2026-12-22T00:00:01.300Z","sessionId":"sess-c","version":"2.1.222"}`,
		`{"type":"assistant","message":{"id":"msg_2","type":"message","role":"assistant","model":"glm-test","content":[{"type":"text","text":"native answer"}],"stop_reason":"end_turn","usage":{"input_tokens":50,"output_tokens":4,"cache_read_input_tokens":2}},"uuid":"a4","timestamp":"2026-12-22T00:00:02Z","sessionId":"sess-c","version":"2.1.222"}`,
	}, "\n") + "\n"
	state := t.TempDir()
	nativeWriteFile(t, state, "projects/-slug/sess-c.jsonl", []byte(fixture))
	stdout := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"sess-c","model":"glm-test"}`,
		`{"type":"assistant","message":{"id":"msg_2","model":"glm-test","content":[{"type":"text","text":"stream duplicate"}],"stop_reason":"end_turn","usage":{"input_tokens":50,"output_tokens":4}},"requestId":"req_stream","session_id":"sess-c"}`,
		`{"type":"result","subtype":"success","is_error":false,"duration_ms":123,"num_turns":2,"result":"final stream result","session_id":"sess-c","usage":{"input_tokens":9,"output_tokens":2},"total_cost_usd":0.01}`,
	}, "\n") + "\n"
	ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"claude", "-p"}, state), []byte(stdout))
	if err != nil {
		t.Fatal(err)
	}
	if ev.CLIVersion != "2.1.222" || ev.NativeSessionID != "sess-c" || ev.Format != "claude-transcript-jsonl" {
		t.Fatalf("header = %+v", ev)
	}
	if len(ev.Prompts) != 1 || ev.Prompts[0].Text != "hello" {
		t.Fatalf("prompts = %+v", ev.Prompts)
	}
	if len(ev.Requests) != 2 {
		t.Fatalf("requests (msg_1 lines must merge) = %+v", ev.Requests)
	}
	r1 := ev.Requests[0]
	if r1.MessageID != "msg_1" || r1.Model != "glm-test" || r1.StopReason != "tool_use" || r1.Text != "checking" {
		t.Fatalf("request 1 = %+v", r1)
	}
	if !strings.Contains(string(r1.Usage), `"cache_read_input_tokens":0`) {
		t.Fatalf("usage = %s", r1.Usage)
	}
	if len(ev.ToolCalls) != 1 || ev.ToolCalls[0].ID != "call_1" || ev.ToolCalls[0].Name != "Bash" || ev.ToolCalls[0].Request != 1 {
		t.Fatalf("tool calls = %+v", ev.ToolCalls)
	}
	if len(ev.ToolResults) != 1 || ev.ToolResults[0].CallID != "call_1" || ev.ToolResults[0].Name != "Bash" || ev.ToolResults[0].IsError == nil || *ev.ToolResults[0].IsError {
		t.Fatalf("tool results = %+v", ev.ToolResults)
	}
	r2 := ev.Requests[1]
	if r2.MessageID != "msg_2" || r2.RequestID != "req_stream" || r2.Text != "native answer" {
		t.Fatalf("request 2 merged with stream id = %+v", r2)
	}
	if ev.FinalText != "final stream result" {
		t.Fatalf("final text = %q", ev.FinalText)
	}
	if ev.Terminal == nil || ev.Terminal.Marker != "claude_stream_result" || ev.Terminal.Subtype != "success" || ev.Terminal.IsError == nil || *ev.Terminal.IsError {
		t.Fatalf("terminal = %+v", ev.Terminal)
	}
	if ev.Terminal.DurationMS == nil || *ev.Terminal.DurationMS != 123 || ev.Terminal.Turns == nil || *ev.Terminal.Turns != 2 {
		t.Fatalf("terminal facts = %+v", ev.Terminal)
	}
	if !strings.Contains(string(ev.Terminal.Usage), `"input_tokens":9`) || !strings.Contains(string(ev.Terminal.TotalCostUSD), `0.01`) {
		t.Fatalf("terminal usage/cost = %s %s", ev.Terminal.Usage, ev.Terminal.TotalCostUSD)
	}
}

func TestParseClaudeErrorAndToolOnly(t *testing.T) {
	t.Run("api error", func(t *testing.T) {
		fixture := `{"type":"user","message":{"role":"user","content":"hello"},"timestamp":"2026-12-22T00:00:00Z","sessionId":"s","version":"2.1.222"}` + "\n" +
			`{"type":"assistant","message":{"id":"msg_e","type":"message","role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"API Error: rate limited"}],"stop_reason":"stop_sequence","usage":{"input_tokens":0,"output_tokens":0}},"requestId":"req_err","apiErrorIsTransient":false,"error":"rate_limit","isApiErrorMessage":true,"apiErrorStatus":429,"timestamp":"2026-12-22T00:00:01Z","sessionId":"s","version":"2.1.222"}` + "\n"
		state := t.TempDir()
		nativeWriteFile(t, state, "projects/-slug/s.jsonl", []byte(fixture))
		ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"claude", "-p"}, state), nil)
		if err != nil {
			t.Fatal(err)
		}
		if ev.FinalText != "" {
			t.Fatalf("error treated as final text: %q", ev.FinalText)
		}
		if len(ev.Requests) != 1 || ev.Requests[0].IsError == nil || !*ev.Requests[0].IsError || ev.Requests[0].ErrorKind != "rate_limit" || ev.Requests[0].ErrorStatus == nil || *ev.Requests[0].ErrorStatus != 429 {
			t.Fatalf("request = %+v", ev.Requests)
		}
		if len(ev.Errors) != 1 || ev.Errors[0].Message != "API Error: rate limited" || ev.Errors[0].Kind != "rate_limit" || ev.Errors[0].Status == nil || *ev.Errors[0].Status != 429 || ev.Errors[0].Transient == nil || *ev.Errors[0].Transient || ev.Errors[0].RequestID != "req_err" {
			t.Fatalf("errors = %+v", ev.Errors)
		}
		if ev.Terminal == nil || ev.Terminal.Marker != "claude_api_error" || ev.Terminal.IsError == nil || !*ev.Terminal.IsError {
			t.Fatalf("terminal = %+v", ev.Terminal)
		}
	})
	t.Run("tool only", func(t *testing.T) {
		fixture := `{"type":"assistant","message":{"id":"msg_1","role":"assistant","model":"m","content":[{"type":"tool_use","id":"call_1","name":"Bash","input":{"command":"ls"}}],"stop_reason":"tool_use"},"timestamp":"2026-12-22T00:00:01Z","sessionId":"s","version":"2.1.222"}` + "\n"
		state := t.TempDir()
		nativeWriteFile(t, state, "projects/-slug/s.jsonl", []byte(fixture))
		ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"claude", "-p"}, state), nil)
		if err != nil {
			t.Fatal(err)
		}
		if ev.FinalText != "" {
			t.Fatalf("tool-only turn fabricated final text: %q", ev.FinalText)
		}
		if ev.StopReason != "tool_use" || len(ev.ToolCalls) != 1 || len(ev.Requests[0].Usage) != 0 {
			t.Fatalf("evidence = %+v", ev)
		}
	})
}

func TestClaudeStdoutFallbackWithoutNativeFile(t *testing.T) {
	stdout := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"sess-s","model":"glm-test"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"hello"}]},"session_id":"sess-s"}`,
		`{"type":"assistant","message":{"id":"msg_1","model":"glm-test","content":[{"type":"text","text":"working"},{"type":"tool_use","id":"call_1","name":"Read","input":{"file_path":"x"}}],"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":2}},"requestId":"req_1","session_id":"sess-s"}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"content","is_error":false}]},"session_id":"sess-s"}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"done","session_id":"sess-s","usage":{"input_tokens":7,"output_tokens":1}}`,
	}, "\n") + "\n"
	state := t.TempDir()
	ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"claude", "-p"}, state), []byte(stdout))
	if err == nil || !strings.Contains(err.Error(), "expected-missing") {
		t.Fatalf("err = %v", err)
	}
	if ev.NativeSessionID != "sess-s" || ev.Model != "glm-test" {
		t.Fatalf("header = %+v", ev)
	}
	if len(ev.Prompts) != 1 || ev.Prompts[0].Text != "hello" {
		t.Fatalf("prompts = %+v", ev.Prompts)
	}
	if len(ev.Requests) != 1 || ev.Requests[0].RequestID != "req_1" || ev.Requests[0].Model != "glm-test" || ev.Requests[0].StopReason != "tool_use" {
		t.Fatalf("requests = %+v", ev.Requests)
	}
	if len(ev.ToolCalls) != 1 || len(ev.ToolResults) != 1 || ev.ToolCalls[0].ID != "call_1" || ev.ToolResults[0].CallID != "call_1" {
		t.Fatalf("tools = %+v / %+v", ev.ToolCalls, ev.ToolResults)
	}
	if ev.FinalText != "done" || ev.Terminal == nil || ev.Terminal.Marker != "claude_stream_result" {
		t.Fatalf("final = %+v terminal=%+v", ev, ev.Terminal)
	}
	if len(ev.Gaps) != 1 || ev.Gaps[0].Reason != nativeGapExpectedMissing {
		t.Fatalf("gaps = %+v", ev.Gaps)
	}
}

func TestParseCodexRolloutEvidence(t *testing.T) {
	fixture := strings.Join([]string{
		`{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"sess-codex","id":"sess-codex","timestamp":"2026-12-22T00:00:00Z","cli_version":"0.178.0","model_provider":"openai","cwd":"/work"}}`,
		`{"timestamp":"2026-12-22T00:00:00.100Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"timestamp":"2026-12-22T00:00:00.200Z","type":"turn_context","payload":{"model":"gpt-test","cwd":"/work"}}`,
		`{"timestamp":"2026-12-22T00:00:00.300Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}}`,
		`{"timestamp":"2026-12-22T00:00:00.400Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"hello"}]}}}`,
		`{"timestamp":"2026-12-22T00:00:01Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"checking"}]}}`,
		`{"timestamp":"2026-12-22T00:00:01.050Z","type":"response_item","payload":{"type":"custom_tool_call","id":"ctc1","status":"completed","call_id":"call_1","name":"exec","input":"ls"}}`,
		`{"timestamp":"2026-12-22T00:00:01.100Z","type":"token_usage_record","payload":{"model":"gpt-test","response_id":"resp_1","usage":{"input_tokens":10,"output_tokens":2,"cached_input_tokens":0,"total_tokens":12}}}`,
		`{"timestamp":"2026-12-22T00:00:01.300Z","type":"response_item","payload":{"type":"custom_tool_call_output","id":"cto1","call_id":"call_1","output":[{"type":"input_text","text":"a.txt"}]}}`,
		`{"timestamp":"2026-12-22T00:00:01.400Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-1","command":["bash","-lc","ls"],"cwd":"/work","status":"completed","aggregated_output":"a.txt","exit_code":0,"duration":{"secs":0,"nanos":5000000}}}}`,
		`{"timestamp":"2026-12-22T00:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"all done"}]}}`,
		`{"timestamp":"2026-12-22T00:00:02.100Z","type":"token_usage_record","payload":{"model":"gpt-test","response_id":"resp_2","usage":{"input_tokens":20,"output_tokens":3,"cached_input_tokens":0,"total_tokens":23}}}`,
		`{"timestamp":"2026-12-22T00:00:02.200Z","type":"event_msg","payload":{"type":"task_complete","last_agent_message":"all done","duration_ms":200}}`,
	}, "\n") + "\n"
	state := t.TempDir()
	nativeWriteFile(t, state, "sessions/2026/12/22/rollout-1.jsonl", []byte(fixture))
	ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
	if err != nil {
		t.Fatal(err)
	}
	if ev.CLIVersion != "0.178.0" || ev.NativeSessionID != "sess-codex" || ev.Provider != "openai" || ev.Model != "gpt-test" || ev.Format != "codex-rollout-jsonl" {
		t.Fatalf("header = %+v", ev)
	}
	if len(ev.Prompts) != 1 || ev.Prompts[0].Text != "hello" {
		t.Fatalf("prompts = %+v", ev.Prompts)
	}
	if len(ev.Requests) != 2 {
		t.Fatalf("requests = %+v", ev.Requests)
	}
	r1 := ev.Requests[0]
	if r1.Model != "gpt-test" || r1.Provider != "openai" || r1.RequestID != "resp_1" || r1.Text != "checking" {
		t.Fatalf("request 1 = %+v", r1)
	}
	if !strings.Contains(string(r1.Usage), `"cached_input_tokens":0`) {
		t.Fatalf("usage = %s", r1.Usage)
	}
	if len(ev.ToolCalls) != 2 {
		t.Fatalf("tool calls = %+v", ev.ToolCalls)
	}
	if ev.ToolCalls[0].ID != "call_1" || ev.ToolCalls[0].Name != "exec" || ev.ToolCalls[0].Request != 1 {
		t.Fatalf("tool call 0 = %+v", ev.ToolCalls[0])
	}
	if ev.ToolCalls[1].ID != "exec-1" || ev.ToolCalls[1].Name != "CommandExecution" || ev.ToolCalls[1].Source != "item_completed" {
		t.Fatalf("tool call 1 = %+v", ev.ToolCalls[1])
	}
	if len(ev.ToolResults) != 2 || ev.ToolResults[0].CallID != "call_1" || ev.ToolResults[1].CallID != "exec-1" {
		t.Fatalf("tool results = %+v", ev.ToolResults)
	}
	cr := ev.ToolResults[1]
	if cr.IsError == nil || *cr.IsError || cr.DurationMS == nil || *cr.DurationMS != 5 {
		t.Fatalf("command result = %+v", cr)
	}
	if ev.FinalText != "all done" || ev.Terminal == nil || ev.Terminal.Marker != "task_complete" || ev.Terminal.DurationMS == nil || *ev.Terminal.DurationMS != 200 {
		t.Fatalf("final = %+v terminal=%+v", ev, ev.Terminal)
	}
	if len(ev.Gaps) != 0 {
		t.Fatalf("gaps = %+v", ev.Gaps)
	}
}

func TestParseCodexIncompleteAndZstd(t *testing.T) {
	t.Run("incomplete response has gap and no fabricated usage", func(t *testing.T) {
		fixture := `{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"s","cli_version":"0.178.0","model_provider":"openai"}}` + "\n" +
			`{"timestamp":"2026-12-22T00:00:01Z","type":"turn_context","payload":{"model":"gpt-test"}}` + "\n" +
			`{"timestamp":"2026-12-22T00:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"partial"}]}}` + "\n"
		state := t.TempDir()
		nativeWriteFile(t, state, "sessions/rollout-x.jsonl", []byte(fixture))
		ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(ev.Requests) != 1 || ev.Requests[0].Text != "partial" || len(ev.Requests[0].Usage) != 0 || ev.Requests[0].RequestID != "" {
			t.Fatalf("requests = %+v", ev.Requests)
		}
		if ev.FinalText != "" || ev.Terminal != nil {
			t.Fatalf("incomplete launch claimed completion: %+v", ev)
		}
		var sawUsageGap, sawTerminalGap bool
		for _, g := range ev.Gaps {
			if g.Reason == nativeGapTruncatedRecord && strings.Contains(g.Detail, "token_usage_record") {
				sawUsageGap = true
			}
			if g.Reason == nativeGapTruncatedRecord && strings.Contains(g.Detail, "task_complete") {
				sawTerminalGap = true
			}
		}
		if !sawUsageGap || !sawTerminalGap {
			t.Fatalf("gaps = %+v", ev.Gaps)
		}
	})
	t.Run("zstd rollout spooled exact and parsed", func(t *testing.T) {
		raw := `{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"s-z","cli_version":"0.178.0","model_provider":"openai"}}` + "\n" +
			`{"timestamp":"2026-12-22T00:00:01Z","type":"token_usage_record","payload":{"model":"gpt-test","response_id":"r1","usage":{"input_tokens":1,"output_tokens":2}}}` + "\n" +
			`{"timestamp":"2026-12-22T00:00:02Z","type":"event_msg","payload":{"type":"task_complete","last_agent_message":"ok"}}` + "\n"
		var buf bytes.Buffer
		zw, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := zw.Write([]byte(raw)); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		state := t.TempDir()
		nativeWriteFile(t, state, "sessions/rollout-z.jsonl.zst", buf.Bytes())
		spool := t.TempDir()
		ev, err := spoolNativeCapture(spool, planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(spool, "native", "sessions/rollout-z.jsonl.zst"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, buf.Bytes()) {
			t.Fatal("compressed original bytes changed")
		}
		if ev.NativeSessionID != "s-z" || len(ev.Requests) != 1 || ev.FinalText != "ok" || ev.Terminal == nil || ev.Terminal.Marker != "task_complete" {
			t.Fatalf("evidence = %+v", ev)
		}
		if len(ev.NativeFiles) != 1 || ev.NativeFiles[0].Encoding != "zstd" {
			t.Fatalf("native files = %+v", ev.NativeFiles)
		}
	})
}

func TestParseCodexStdoutFallback(t *testing.T) {
	stdout := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"hi"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":1}}`,
	}, "\n") + "\n"
	state := t.TempDir()
	ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"codex", "exec", "-"}, state), []byte(stdout))
	if err == nil || !strings.Contains(err.Error(), "expected-missing") {
		t.Fatalf("err = %v", err)
	}
	if ev.NativeSessionID != "t1" || ev.FinalText != "hi" || ev.Terminal == nil || ev.Terminal.Marker != "turn_completed" {
		t.Fatalf("evidence = %+v", ev)
	}
	if len(ev.Requests) != 1 || !strings.Contains(string(ev.Requests[0].Usage), `"input_tokens":5`) {
		t.Fatalf("requests = %+v", ev.Requests)
	}
}

func TestParseCodexHistoryFallback(t *testing.T) {
	state := t.TempDir()
	nativeWriteFile(t, state, "history.jsonl", []byte(`{"session_id":"s-hist","ts":1,"text":"from history"}`+"\n"))
	ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
	if err != nil {
		t.Fatal(err)
	}
	if ev.NativeSessionID != "s-hist" || len(ev.Prompts) != 1 || ev.Prompts[0].Text != "from history" || len(ev.Prompts[0].Text) == 0 {
		t.Fatalf("evidence = %+v", ev)
	}
	if ev.Format != "codex-history-jsonl" {
		t.Fatalf("format = %q", ev.Format)
	}
}

func TestParseCodexTurnAborted(t *testing.T) {
	fixture := `{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"s","cli_version":"0.148.0","model_provider":"openai"}}` + "\n" +
		`{"timestamp":"2026-12-22T00:00:01Z","type":"turn_context","payload":{"model":"gpt-old"}}` + "\n" +
		`{"timestamp":"2026-12-22T00:00:02Z","type":"event_msg","payload":{"type":"turn_aborted","reason":"interrupted","duration_ms":50}}` + "\n"
	state := t.TempDir()
	nativeWriteFile(t, state, "sessions/rollout-old.jsonl", []byte(fixture))
	ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Terminal == nil || ev.Terminal.Marker != "turn_aborted" || ev.Terminal.Error != "interrupted" || ev.Terminal.DurationMS == nil || *ev.Terminal.DurationMS != 50 {
		t.Fatalf("terminal = %+v", ev.Terminal)
	}
	if ev.FinalText != "" {
		t.Fatalf("aborted turn fabricated final text: %q", ev.FinalText)
	}
	if len(ev.Requests) != 0 {
		t.Fatalf("requests = %+v", ev.Requests)
	}
	for _, g := range ev.Gaps {
		if g.Reason == nativeGapTruncatedRecord {
			t.Fatalf("aborted terminal should not be reported as missing task_complete: %+v", ev.Gaps)
		}
	}
}

// TestSpoolNativeCaptureDiscoveryFailureBesideCopiedFile: a discovery read
// failure in one directory beside an allowlisted file that copies cleanly
// is still a real I/O failure — the hidden file's original bytes are
// captured nowhere — so the capture outcome is retryable even though the
// copied file rode along with the returned evidence.
func TestSpoolNativeCaptureDiscoveryFailureBesideCopiedFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through permission bits")
	}
	state := t.TempDir()
	nativeWriteFile(t, state, "sessions/a/rollout-ok.jsonl", []byte("{\"ok\":true}\n"))
	nativeWriteFile(t, state, "sessions/locked/rollout-hidden.jsonl", []byte("{\"hidden\":true}\n"))
	locked := filepath.Join(state, "sessions", "locked")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o700)
	d := discoverNativeFilesOutcome(nativeCLICodex, state, nil)
	if len(d.files) != 1 || d.ioFailures == 0 {
		t.Fatalf("discovery must report the copied file and the I/O failure: %+v files=%d ioFailures=%d", d.gaps, len(d.files), d.ioFailures)
	}
	ev, err := spoolNativeCapture(t.TempDir(), planNativeCapture([]string{"codex", "exec", "-"}, state), nil)
	var outcome *nativeCaptureOutcome
	if !errors.As(err, &outcome) || !outcome.retryable() {
		t.Fatalf("a discovery failure beside a copied file is retryable: %v", err)
	}
	if len(ev.NativeFiles) != 1 {
		t.Fatalf("the readable file still spools: %+v", ev.NativeFiles)
	}
}
