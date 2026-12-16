package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const dnTestID = "12345678-1234-1234-1234-123456789abc"

func dnWrite(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
}

func dnJSONLine(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func dnWriteCodexSource(t *testing.T, topicDir, date, filename, id string, extra ...map[string]any) string {
	t.Helper()
	src := filepath.Join(topicDir, "codex", "sessions", date, filename)
	lines := []string{
		dnJSONLine(t, map[string]any{
			"timestamp": "t1",
			"type":      "session_meta",
			"payload": map[string]any{
				"id":             id,
				"dynamic_tools":  []any{map[string]any{"name": "legacy-tool"}},
				"preserve_field": "yes",
			},
		}),
		dnJSONLine(t, map[string]any{
			"type":    "response_item",
			"payload": map[string]any{"role": "developer", "content": "old read-only instruction"},
		}),
		dnJSONLine(t, map[string]any{
			"type":    "response_item",
			"payload": map[string]any{"role": "user", "content": "hello"},
		}),
		dnJSONLine(t, map[string]any{
			"type":    "response_item",
			"payload": map[string]any{"role": "assistant", "content": "hi"},
		}),
	}
	for _, e := range extra {
		lines = append(lines, dnJSONLine(t, e))
	}
	dnWrite(t, src, []byte(strings.Join(lines, "")), 0o644)
	return src
}

func dnReadLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.TrimSuffix(string(data), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func TestAdoptDiscussionNativeInvalidParent(t *testing.T) {
	topicDir := t.TempDir()
	sessionDir := t.TempDir()
	external := t.TempDir()
	workDir := "/work/project"
	src := filepath.Join(topicDir, "claude", "projects", "p", dnTestID+".jsonl")
	dnWrite(t, src, []byte("{\"type\":\"user\"}\n"), 0o644)
	if err := os.Symlink(external, filepath.Join(sessionDir, "claude")); err != nil {
		t.Fatal(err)
	}
	if err := adoptDiscussionNative("claude", topicDir, sessionDir, workDir, dnTestID); err == nil {
		t.Fatal("expected error when target backend parent is a symlink")
	}
	if _, err := os.Lstat(filepath.Join(external, "projects")); !os.IsNotExist(err) {
		t.Fatalf("external projects dir created, stat err = %v", err)
	}
}

func TestAdoptDiscussionNativeCodex(t *testing.T) {
	topicDir := t.TempDir()
	sessionDir := t.TempDir()
	workDir := t.TempDir()
	filename := "rollout-2025-02-03T04-05-06-" + dnTestID + ".jsonl"
	src := dnWriteCodexSource(t, topicDir, filepath.Join("2025", "02", "03"), filename, dnTestID)
	original, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	if err := adoptDiscussionNative("codex", topicDir, sessionDir, workDir, dnTestID); err != nil {
		t.Fatalf("adopt codex: %v", err)
	}

	afterSrc, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterSrc) != string(original) {
		t.Fatalf("source changed: got %q want %q", afterSrc, original)
	}

	dst := filepath.Join(sessionDir, "codex", "sessions", "2025", "02", "03", filename)
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("target missing: %v", err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("target mode = %v, want regular", info.Mode())
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("target perm = %o, want 600", got)
	}
	parentInfo, err := os.Stat(filepath.Dir(dst))
	if err != nil {
		t.Fatal(err)
	}
	if got := parentInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("target dir perm = %o, want 700", got)
	}

	lines := dnReadLines(t, dst)
	if len(lines) != 3 {
		t.Fatalf("imported line count = %d, want 3: %q", len(lines), lines)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &meta); err != nil {
		t.Fatalf("session_meta json: %v", err)
	}
	payload, ok := meta["payload"].(map[string]any)
	if !ok {
		t.Fatalf("session_meta payload = %#v", meta["payload"])
	}
	if _, ok := payload["dynamic_tools"]; ok {
		t.Fatalf("dynamic_tools not removed: %#v", payload)
	}
	if payload["id"] != dnTestID {
		t.Fatalf("payload.id = %#v, want %q", payload["id"], dnTestID)
	}
	if payload["preserve_field"] != "yes" {
		t.Fatalf("payload field lost: %#v", payload)
	}
	for _, i := range []int{1, 2} {
		var rec map[string]any
		if err := json.Unmarshal([]byte(lines[i]), &rec); err != nil {
			t.Fatalf("line %d json: %v", i, err)
		}
		p, _ := rec["payload"].(map[string]any)
		if p["role"] != "user" && p["role"] != "assistant" {
			t.Fatalf("line %d unexpected role: %#v", i, p)
		}
	}
}

func TestAdoptDiscussionNativeClaude(t *testing.T) {
	topicDir := t.TempDir()
	sessionDir := t.TempDir()
	workDir := "/work/my project.v1"
	content := "{\"type\":\"user\",\"text\":\"hello\"}\n{\"type\":\"assistant\",\"text\":\"hi\"}\n"
	src := filepath.Join(topicDir, "claude", "projects", "any-project", dnTestID+".jsonl")
	dnWrite(t, src, []byte(content), 0o644)

	if err := adoptDiscussionNative("claude", topicDir, sessionDir, workDir, dnTestID); err != nil {
		t.Fatalf("adopt claude: %v", err)
	}
	srcData, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if string(srcData) != content {
		t.Fatalf("source changed: got %q want %q", srcData, content)
	}

	dst := filepath.Join(sessionDir, "claude", "projects", "-work-my-project-v1", dnTestID+".jsonl")
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("target missing: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("target mode = %v, want regular 0600", info.Mode())
	}
	parentInfo, err := os.Stat(filepath.Dir(dst))
	if err != nil {
		t.Fatal(err)
	}
	if got := parentInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("target dir perm = %o, want 700", got)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != content {
		t.Fatalf("target content = %q, want %q", got, content)
	}
}

func TestAdoptDiscussionNativeIdempotent(t *testing.T) {
	t.Run("codex", func(t *testing.T) {
		topicDir := t.TempDir()
		sessionDir := t.TempDir()
		filename := "rollout-2025-02-03T04-05-06-" + dnTestID + ".jsonl"
		dnWriteCodexSource(t, topicDir, filepath.Join("2025", "02", "03"), filename, dnTestID)
		if err := adoptDiscussionNative("codex", topicDir, sessionDir, t.TempDir(), dnTestID); err != nil {
			t.Fatalf("first adopt: %v", err)
		}
		dst := filepath.Join(sessionDir, "codex", "sessions", "2025", "02", "03", filename)
		record := []byte("existing execution record\n")
		if err := os.WriteFile(dst, record, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := adoptDiscussionNative("codex", topicDir, sessionDir, t.TempDir(), dnTestID); err != nil {
			t.Fatalf("second adopt: %v", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(record) {
			t.Fatalf("existing record overwritten: got %q want %q", got, record)
		}
	})

	t.Run("claude", func(t *testing.T) {
		topicDir := t.TempDir()
		sessionDir := t.TempDir()
		workDir := "/work/project"
		src := filepath.Join(topicDir, "claude", "projects", "p", dnTestID+".jsonl")
		dnWrite(t, src, []byte("{\"type\":\"user\"}\n"), 0o644)
		if err := adoptDiscussionNative("claude", topicDir, sessionDir, workDir, dnTestID); err != nil {
			t.Fatalf("first adopt: %v", err)
		}
		dst := filepath.Join(sessionDir, "claude", "projects", "-work-project", dnTestID+".jsonl")
		record := []byte("existing claude record\n")
		if err := os.WriteFile(dst, record, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := adoptDiscussionNative("claude", topicDir, sessionDir, workDir, dnTestID); err != nil {
			t.Fatalf("second adopt: %v", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(record) {
			t.Fatalf("existing record overwritten: got %q want %q", got, record)
		}
	})
}

func TestAdoptDiscussionNativeErrors(t *testing.T) {
	t.Run("invalid id", func(t *testing.T) {
		err := adoptDiscussionNative("codex", t.TempDir(), t.TempDir(), t.TempDir(), "not-a-uuid")
		if err == nil {
			t.Fatal("expected error for invalid id")
		}
	})

	t.Run("invalid backend", func(t *testing.T) {
		err := adoptDiscussionNative("other", t.TempDir(), t.TempDir(), t.TempDir(), dnTestID)
		if err == nil {
			t.Fatal("expected error for invalid backend")
		}
	})

	t.Run("missing source", func(t *testing.T) {
		topicDir := t.TempDir()
		err := adoptDiscussionNative("codex", topicDir, t.TempDir(), t.TempDir(), dnTestID)
		if err == nil {
			t.Fatal("expected error for missing source")
		}
		if strings.Contains(err.Error(), topicDir) {
			t.Fatalf("error leaked path: %v", err)
		}
	})

	t.Run("multiple sources", func(t *testing.T) {
		topicDir := t.TempDir()
		filename := "rollout-2025-02-03T04-05-06-" + dnTestID + ".jsonl"
		dnWriteCodexSource(t, topicDir, filepath.Join("2025", "02", "03"), filename, dnTestID)
		dnWriteCodexSource(t, topicDir, filepath.Join("2025", "02", "04"), filename, dnTestID)
		err := adoptDiscussionNative("codex", topicDir, t.TempDir(), t.TempDir(), dnTestID)
		if err == nil {
			t.Fatal("expected error for multiple sources")
		}
	})

	t.Run("symlink source ignored", func(t *testing.T) {
		topicDir := t.TempDir()
		realPath := filepath.Join(t.TempDir(), "real.jsonl")
		dnWrite(t, realPath, []byte("{\"type\":\"user\"}\n"), 0o600)
		linkPath := filepath.Join(topicDir, "claude", "projects", "p", dnTestID+".jsonl")
		if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realPath, linkPath); err != nil {
			t.Fatal(err)
		}
		err := adoptDiscussionNative("claude", topicDir, t.TempDir(), "/work/project", dnTestID)
		if err == nil {
			t.Fatal("expected error when only source is symlink")
		}
	})

	t.Run("codex id mismatch", func(t *testing.T) {
		topicDir := t.TempDir()
		sessionDir := t.TempDir()
		filename := "rollout-2025-02-03T04-05-06-" + dnTestID + ".jsonl"
		otherID := "87654321-4321-4321-4321-cba987654321"
		dnWriteCodexSource(t, topicDir, filepath.Join("2025", "02", "03"), filename, otherID)
		err := adoptDiscussionNative("codex", topicDir, sessionDir, t.TempDir(), dnTestID)
		if err == nil {
			t.Fatal("expected error for session_meta id mismatch")
		}
		dst := filepath.Join(sessionDir, "codex", "sessions", "2025", "02", "03", filename)
		if _, statErr := os.Lstat(dst); !os.IsNotExist(statErr) {
			t.Fatalf("target should not exist on validation failure, stat err = %v", statErr)
		}
	})
}

func TestAdoptDiscussionNativeHome(t *testing.T) {
	t.Run("codex", func(t *testing.T) {
		topicDir := t.TempDir()
		sessionDir := t.TempDir()
		filename := "rollout-2025-02-03T04-05-06-" + dnTestID + ".jsonl"
		dnWriteCodexSource(t, topicDir, filepath.Join("2025", "02", "03"), filename, dnTestID)
		if err := adoptDiscussionNative("codex", topicDir, sessionDir, t.TempDir(), dnTestID); err != nil {
			t.Fatal(err)
		}
		var req AgentRequest
		req.Role.Backend = "codex"
		req.SessionID = dnTestID
		req.SessionDir = sessionDir
		key, value, err := discussionNativeHome(req)
		if err != nil {
			t.Fatalf("home: %v", err)
		}
		absSession, err := filepath.Abs(sessionDir)
		if err != nil {
			t.Fatal(err)
		}
		wantValue := filepath.Join(absSession, "codex")
		if key != "CODEX_HOME" || value != wantValue {
			t.Fatalf("home = (%q, %q), want (%q, %q)", key, value, "CODEX_HOME", wantValue)
		}
	})

	t.Run("claude", func(t *testing.T) {
		topicDir := t.TempDir()
		sessionDir := t.TempDir()
		workDir := "/work/project"
		src := filepath.Join(topicDir, "claude", "projects", "p", dnTestID+".jsonl")
		dnWrite(t, src, []byte("{\"type\":\"user\"}\n"), 0o644)
		if err := adoptDiscussionNative("claude", topicDir, sessionDir, workDir, dnTestID); err != nil {
			t.Fatal(err)
		}
		var req AgentRequest
		req.Role.Backend = "claude"
		req.SessionID = dnTestID
		req.SessionDir = sessionDir
		key, value, err := discussionNativeHome(req)
		if err != nil {
			t.Fatalf("home: %v", err)
		}
		absSession, err := filepath.Abs(sessionDir)
		if err != nil {
			t.Fatal(err)
		}
		wantValue := filepath.Join(absSession, "claude")
		if key != "CLAUDE_CONFIG_DIR" || value != wantValue {
			t.Fatalf("home = (%q, %q), want (%q, %q)", key, value, "CLAUDE_CONFIG_DIR", wantValue)
		}
	})

	t.Run("not imported", func(t *testing.T) {
		var req AgentRequest
		req.Role.Backend = "codex"
		req.SessionID = dnTestID
		req.SessionDir = t.TempDir()
		key, value, err := discussionNativeHome(req)
		if err != nil || key != "" || value != "" {
			t.Fatalf("home = (%q, %q, %v), want empty", key, value, err)
		}
	})

	t.Run("unsupported backend", func(t *testing.T) {
		var req AgentRequest
		req.Role.Backend = "other"
		req.SessionID = dnTestID
		req.SessionDir = t.TempDir()
		key, value, err := discussionNativeHome(req)
		if err != nil || key != "" || value != "" {
			t.Fatalf("home = (%q, %q, %v), want empty", key, value, err)
		}
	})

	t.Run("wrong backend for imported", func(t *testing.T) {
		topicDir := t.TempDir()
		sessionDir := t.TempDir()
		filename := "rollout-2025-02-03T04-05-06-" + dnTestID + ".jsonl"
		dnWriteCodexSource(t, topicDir, filepath.Join("2025", "02", "03"), filename, dnTestID)
		if err := adoptDiscussionNative("codex", topicDir, sessionDir, t.TempDir(), dnTestID); err != nil {
			t.Fatal(err)
		}
		var req AgentRequest
		req.Role.Backend = "claude"
		req.SessionID = dnTestID
		req.SessionDir = sessionDir
		key, value, err := discussionNativeHome(req)
		if err != nil || key != "" || value != "" {
			t.Fatalf("home = (%q, %q, %v), want empty", key, value, err)
		}
	})
}

func TestAdoptDiscussionNativeProvider(t *testing.T) {
	topicDir := t.TempDir()
	sessionDir := t.TempDir()
	filename := "rollout-2026-12-16T01-01-01-" + dnTestID + ".jsonl"
	src := filepath.Join(topicDir, "codex", "sessions", "2026", "12", "16", filename)
	lines := []string{
		dnJSONLine(t, map[string]any{
			"type": "session_meta",
			"payload": map[string]any{
				"id":             dnTestID,
				"model_provider": "clickvibe-intake",
			},
		}),
		dnJSONLine(t, map[string]any{
			"type": "event_msg",
			"payload": map[string]any{
				"type": "thread_settings_applied",
				"thread_settings": map[string]any{
					"model_provider_id": "clickvibe-intake",
				},
			},
		}),
		dnJSONLine(t, map[string]any{
			"type":    "response_item",
			"payload": map[string]any{"role": "user", "content": "user original sentence"},
		}),
		dnJSONLine(t, map[string]any{
			"type":    "response_item",
			"payload": map[string]any{"role": "assistant", "content": "assistant original sentence"},
		}),
	}
	dnWrite(t, src, []byte(strings.Join(lines, "")), 0o644)

	if err := adoptDiscussionNative("codex", topicDir, sessionDir, t.TempDir(), dnTestID); err != nil {
		t.Fatalf("adopt codex: %v", err)
	}
	dst := filepath.Join(sessionDir, "codex", "sessions", "2026", "12", "16", filename)
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "clickvibe-intake") {
		t.Fatalf("target still contains old provider: %s", got)
	}
	if !strings.Contains(string(got), "user original sentence") {
		t.Fatalf("target lost user sentence: %s", got)
	}
	if !strings.Contains(string(got), "assistant original sentence") {
		t.Fatalf("target lost assistant sentence: %s", got)
	}
}
