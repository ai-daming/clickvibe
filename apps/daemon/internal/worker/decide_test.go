package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecideRequestAssemblesJSONFromFilesAndFlags(t *testing.T) {
	dir := t.TempDir()
	file := func(name, text string) string {
		path := filepath.Join(dir, name)
		writeTestFile(t, path, text)
		return path
	}
	message := file("message.txt", "已完成本轮交付")
	pr := file("pr.md", "验收命令和结果")
	remaining := file("remaining.md", "需补一项线下验收")
	edits := file("edits.json", `{"authorization_turn_id":5,"issue_body":{"expected":"旧内容","desired":"新内容","baseline":"version-id"},"pr_title":{"expected":"原标题","desired":"现标题"}}`)
	makePayload := func(status string, args ...string) map[string]any {
		t.Helper()
		req, err := decideRequest(append([]string{status, "--turn", "7", "--message-file", message}, args...))
		if err != nil || req.Op != "decide" || req.TurnID != 7 {
			t.Fatalf("decision request %+v err=%v", req, err)
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(req.Prompt), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	done := makePayload("done", "--pr-body-file", pr, "--github-edits-file", edits, "--remaining-file", remaining)
	assertJSONValue(t, done, map[string]any{"status": "done", "summary": "已完成本轮交付", "pr_body": "验收命令和结果", "partial_delivery": map[string]any{"remaining": "需补一项线下验收"}, "github_edits": map[string]any{"authorization_turn_id": float64(5), "issue_body": map[string]any{"expected": "旧内容", "desired": "新内容", "baseline": "version-id"}, "pr_title": map[string]any{"expected": "原标题", "desired": "现标题"}}})
	answer := makePayload("answer", "--continue-work", "--github-authorization", "issue_body", "--github-authorization", "pr_title", "--delivery-decision", "partial", "--deferred-evidence", "manual", "--deferred-evidence", "ci")
	assertJSONValue(t, answer, map[string]any{"status": "answer", "summary": "已完成本轮交付", "continue_work": true, "github_authorization": []any{"issue_body", "pr_title"}, "delivery_decision": "partial", "deferred_evidence": []any{"manual", "ci"}})
	assertJSONValue(t, makePayload("answer", "--take-over")["take_over"], true)
	assertJSONValue(t, makePayload("answer", "--clear-github-authorization")["github_authorization"], []any{})
	if _, ok := makePayload("answer")["github_authorization"]; ok {
		t.Fatal("ordinary answer changed authorization")
	}
	if _, err := decideRequest([]string{"answer", "--turn", "8", "--message-file", message, "--clear-github-authorization", "--github-authorization", "pr_title"}); err == nil {
		t.Fatal("accepted conflicting authorization flags")
	}
}

func TestDecideRequestOmitsUnsetOptionalFields(t *testing.T) {
	dir := t.TempDir()
	messagePath := filepath.Join(dir, "message.txt")
	writeTestFile(t, messagePath, "No changes were needed.")

	req, err := decideRequest([]string{"no_changes", "--turn", "1", "--message-file", messagePath})
	if err != nil {
		t.Fatalf("decideRequest() error = %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(req.Prompt), &payload); err != nil {
		t.Fatalf("Prompt is not valid JSON: %v", err)
	}
	assertJSONValue(t, payload["status"], "no_changes")
	assertJSONValue(t, payload["summary"], "No changes were needed.")
	if len(payload) != 2 {
		t.Fatalf("payload = %#v, want only status and summary", payload)
	}
}

func TestDecideRequestNeedsInputUsesQuestion(t *testing.T) {
	dir := t.TempDir()
	messagePath := filepath.Join(dir, "question.txt")
	writeTestFile(t, messagePath, "Which option should be used?")

	req, err := decideRequest([]string{
		"needs_input",
		"--turn", "3",
		"--message-file", messagePath,
		"--option", "A",
		"--option", "B",
	})
	if err != nil {
		t.Fatalf("decideRequest() error = %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(req.Prompt), &payload); err != nil {
		t.Fatalf("Prompt is not valid JSON: %v", err)
	}
	assertJSONValue(t, payload["status"], "needs_input")
	assertJSONValue(t, payload["question"], "Which option should be used?")
	if _, ok := payload["summary"]; ok {
		t.Fatalf("payload unexpectedly contains summary: %#v", payload)
	}
	assertJSONValue(t, payload["options"], []any{"A", "B"})
}

func TestDecideRequestRejectsInvalidParameters(t *testing.T) {
	dir := t.TempDir()
	messagePath := filepath.Join(dir, "message.txt")
	writeTestFile(t, messagePath, "Valid message.")

	tests := []struct {
		name string
		args func() []string
	}{
		{name: "no args", args: func() []string { return nil }},
		{name: "invalid status", args: func() []string { return []string{"invalid", "--turn", "1", "--message-file", messagePath} }},
		{name: "missing turn", args: func() []string { return []string{"done", "--message-file", messagePath} }},
		{name: "zero turn", args: func() []string { return []string{"done", "--turn", "0", "--message-file", messagePath} }},
		{name: "negative turn", args: func() []string { return []string{"done", "--turn", "-1", "--message-file", messagePath} }},
		{name: "non-numeric turn", args: func() []string { return []string{"done", "--turn", "abc", "--message-file", messagePath} }},
		{name: "missing message file", args: func() []string { return []string{"done", "--turn", "1"} }},
		{name: "unknown flag", args: func() []string { return []string{"done", "--turn", "1", "--message-file", messagePath, "--unknown"} }},
		{name: "extra positional argument", args: func() []string { return []string{"done", "--turn", "1", "--message-file", messagePath, "extra"} }},
		{name: "invalid delivery decision", args: func() []string {
			return []string{"done", "--turn", "1", "--message-file", messagePath, "--delivery-decision", "maybe"}
		}},
		{name: "missing file", args: func() []string {
			return []string{"done", "--turn", "1", "--message-file", filepath.Join(dir, "missing.txt")}
		}},
		{name: "directory as message file", args: func() []string {
			return []string{"done", "--turn", "1", "--message-file", dir}
		}},
		{name: "message file over limit", args: func() []string {
			path := filepath.Join(dir, "too-large.txt")
			writeTestFile(t, path, strings.Repeat("x", maxDecideFileSize+1))
			return []string{"done", "--turn", "1", "--message-file", path}
		}},
		{name: "github edits arrays", args: func() []string {
			path := filepath.Join(dir, "edits-array.json")
			writeTestFile(t, path, `[{"path":"a.go"}]`)
			return []string{"done", "--turn", "1", "--message-file", messagePath, "--github-edits-file", path}
		}},
		{name: "github edits null", args: func() []string {
			path := filepath.Join(dir, "edits-null.json")
			writeTestFile(t, path, `null`)
			return []string{"done", "--turn", "1", "--message-file", messagePath, "--github-edits-file", path}
		}},
		{name: "github edits malformed", args: func() []string {
			path := filepath.Join(dir, "edits-bad.json")
			writeTestFile(t, path, `{"files":`)
			return []string{"done", "--turn", "1", "--message-file", messagePath, "--github-edits-file", path}
		}},
		{name: "github edits over limit", args: func() []string {
			path := filepath.Join(dir, "edits-large.json")
			writeTestFile(t, path, strings.Repeat(" ", maxDecideFileSize+1))
			return []string{"done", "--turn", "1", "--message-file", messagePath, "--github-edits-file", path}
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decideRequest(tt.args())
			if err == nil {
				t.Fatalf("decideRequest() succeeded, want error")
			}
			if strings.Contains(err.Error(), dir) {
				t.Fatalf("error leaks path: %v", err)
			}
		})
	}
}

func TestDecideRequestErrorsDoNotLeakFileContents(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.txt")
	secret := "sensitive-file-content"
	writeTestFile(t, path, secret)

	_, err := decideRequest([]string{
		"done",
		"--turn", "1",
		"--message-file", path,
		"--github-edits-file", path,
	})
	if err == nil {
		t.Fatalf("decideRequest() succeeded, want error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks file content: %v", err)
	}
}

func TestDecideRequestAllowsExactly128KiBFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "max.txt")
	content := strings.Repeat("x", maxDecideFileSize)
	writeTestFile(t, path, content)

	_, err := decideRequest([]string{"done", "--turn", "1", "--message-file", path})
	if err != nil {
		t.Fatalf("decideRequest() error = %v", err)
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func assertJSONValue(t *testing.T, got any, want any) {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal got: %v", err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal want: %v", err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("got %s, want %s", gotJSON, wantJSON)
	}
}
