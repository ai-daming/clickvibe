package intake

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/modeltools"
)

// writeScript drops an executable fake model CLI into the test directory.
func writeScript(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestModelDraftAndQuestion(t *testing.T) {
	m := &modelRunner{argv: draftScript(testDraftJSON), timeout: 10 * time.Second}
	out, err := m.run(context.Background(), "prompt")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Title != "修复登录超时" || out.Body == "" {
		t.Fatalf("unexpected output %+v", out)
	}

	question := writeScript(t, "q.sh", `cat >/dev/null
printf '%s' '目标仓库是哪一个？'
`)
	m = &modelRunner{argv: []string{question}, timeout: 10 * time.Second}
	out, err = m.run(context.Background(), "prompt")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Question != "目标仓库是哪一个？" || out.Title != "" {
		t.Fatalf("unexpected output %+v", out)
	}
}

func TestModelFailureRedacted(t *testing.T) {
	boom := writeScript(t, "boom.sh", `cat >/dev/null
echo 'token=supersecret line1
line2 with
more failure text' >&2
exit 1
`)
	m := &modelRunner{argv: []string{boom}, timeout: 10 * time.Second, secrets: []string{"supersecret"}}
	_, err := m.run(context.Background(), "prompt")
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("cause must be single-line: %q", msg)
	}
	if strings.Contains(msg, "supersecret") {
		t.Fatalf("secret leaked: %q", msg)
	}
	if !strings.Contains(msg, "model") {
		t.Fatalf("cause must name the phase: %q", msg)
	}
	if len([]rune(msg)) > 400 {
		t.Fatalf("cause must be bounded: %d runes", len([]rune(msg)))
	}
}

func TestModelTimeout(t *testing.T) {
	slow := writeScript(t, "slow.sh", "sleep 5\n")
	m := &modelRunner{argv: []string{slow}, timeout: 300 * time.Millisecond}
	start := time.Now()
	_, err := m.run(context.Background(), "prompt")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "超时") && !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("unexpected error: %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("timeout not enforced: %v", time.Since(start))
	}
}

func TestModelPromptCarriesInstructions(t *testing.T) {
	if strings.TrimSpace(modelInstructions) == "" {
		t.Fatal("modelInstructions must not be empty")
	}
	for _, want := range []string{"关键", "提案", "创建", "cv_draft"} {
		if !strings.Contains(modelInstructions, want) {
			t.Fatalf("modelInstructions missing %q", want)
		}
	}
	prompt := buildPrompt(&conversation{Project: "demo"}, nil, nil, "怎么做？", nil, "Issue contract")
	if json.Valid([]byte(prompt)) || !strings.Contains(prompt, modelInstructions) {
		t.Fatalf("expected plain instructions, got %s", prompt)
	}
}

func TestModelEnvFilteredAndTempWorkdir(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "server-secret")
	t.Setenv("CV_ADMIN_PASSWORD", "password")
	t.Setenv("GH_TOKEN", "gh-tok")
	t.Setenv("GITHUB_TOKEN", "github-tok")
	t.Setenv("GH_ENTERPRISE_TOKEN", "ghe-tok")
	t.Setenv("CLICKVIBE_FEED", "cv-feed")
	t.Setenv("FEISHU_APP_SECRET", "fs-secret")
	t.Setenv("HOME_MUST_STAY", "keep")
	script := writeScript(t, "env.sh", `cat >/dev/null
printf '%s|%s|%s' "$PWD" "$GH_TOKEN$CV_ADMIN_PASSWORD" "$FEISHU_APP_SECRET$CV_SERVER_TOKEN"
`)
	m := &modelRunner{argv: []string{script}, timeout: 10 * time.Second}
	out, err := m.run(context.Background(), "prompt")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	parts := strings.SplitN(out.Question, "|", 3)
	if len(parts) != 3 {
		t.Fatalf("unexpected output %q", out.Question)
	}
	wd, _ := os.Getwd()
	if parts[0] == wd || parts[0] == "" {
		t.Fatalf("expected a separate temp workdir, got %q", parts[0])
	}
	if parts[1] != "" || parts[2] != "" {
		t.Fatalf("model env leaked credentials: %q", out.Question)
	}
}

func TestModelFailureCarriesRedactedStderr(t *testing.T) {
	boom := writeScript(t, "boom2.sh", `cat >/dev/null
echo 'remote: Authorization: Bearer sk_live_abc refused' >&2
exit 1
`)
	m := &modelRunner{argv: []string{boom}, timeout: 10 * time.Second, secrets: []string{"sk_live_abc"}}
	_, err := m.run(context.Background(), "p")
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if strings.Contains(msg, "sk_live_abc") {
		t.Fatalf("secret leaked: %q", msg)
	}
	if !strings.Contains(msg, "refused") {
		t.Fatalf("stderr diagnostic missing, got only exit code: %q", msg)
	}
	if strings.Contains(msg, "\n") {
		t.Fatalf("cause must be single-line: %q", msg)
	}
}

func TestModelFencedJSONRemainsUnchanged(t *testing.T) {
	fenced := writeScript(t, "fenced.sh", "cat >/dev/null\nprintf '\x60\x60\x60json\\n{\"question\":\"分支？\"}\x60\x60\x60\\n'\n")
	m := &modelRunner{argv: []string{fenced}, timeout: 10 * time.Second}
	out, err := m.run(context.Background(), "p")
	if err != nil {
		t.Fatalf("fenced json rejected: %v", err)
	}
	if !strings.Contains(out.Question, "\x60\x60\x60json") || !strings.Contains(out.Question, "分支？") || out.Title != "" {
		t.Fatalf("unexpected output %+v", out)
	}
}

func TestRedactURLAndBearer(t *testing.T) {
	secrets := []string{"s3cret"}
	got := redact("git push failed token=abc password=sup3rsecret https://user:sup3r@host/x and Authorization: Bearer abc.def-ghi", secrets)
	for _, leak := range []string{"s3cret", "sup3rsecret", "token=abc", "password=sup3rsecret", "sup3r", "user:sup3r@host", "abc.def-ghi"} {
		if strings.Contains(got, leak) {
			t.Fatalf("leak %q in %q", leak, got)
		}
	}
	if !strings.Contains(got, "[已脱敏]") || strings.Contains(got, "\n") {
		t.Fatalf("bad redaction %q", got)
	}
}

func TestModelStdoutOverLimitRejected(t *testing.T) {
	flooder := writeScript(t, "flood.sh", `cat >/dev/null
head -c 1048577 /dev/zero | tr '\0' 'a'
`)
	m := &modelRunner{argv: []string{flooder}, timeout: 10 * time.Second}
	_, err := m.run(context.Background(), "p")
	if err == nil {
		t.Fatal("stdout over the limit must be rejected")
	}
	if !strings.Contains(err.Error(), "model") || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestChatCannotSubmitDraft(t *testing.T) {
	for _, reply := range []string{"可以，建单吧", testDraftJSON, "{not json"} {
		m := &modelRunner{argv: []string{"/bin/sh", "-c", `cat >/dev/null; printf '%s' "$1"`, "chat", reply}, timeout: 10 * time.Second}
		out, err := m.run(t.Context(), "prompt")
		if err != nil || out.Question != reply || out.Title != "" || out.Body != "" {
			t.Fatal(out, err)
		}
	}
}

// The chat can confirm or reuse its own pending draft; it is never offered
// an issue-action tool, because no chat message may operate an issue.
func TestChatToolsOfferOnlyTheDraft(t *testing.T) {
	c := &conversation{ID: "c1", Project: "demo", Drafts: []draft{{Version: 3, Title: "t", Body: "b"}}}
	nop := func(string, string, json.RawMessage) modeltools.Result { return modeltools.Reply("", nil) }
	a := newChatActions(c, 3)
	h := a.tools(modeltools.Handler{Call: nop})
	names := map[string]bool{}
	for _, d := range h.Definitions {
		names[d.Name] = true
	}
	if !names["cv_use_draft"] || names["cv_issue_action"] || names["cv_authorize_action"] || names["cv_authorize_draft"] {
		t.Fatalf("chat tools must offer cv_use_draft only, got %v", names)
	}
	// Without a pending draft the chat offers no action tool at all, and a
	// cv_use_draft call is refused instead of acting.
	bare := newChatActions(c, 0)
	hb := bare.tools(modeltools.Handler{Call: nop})
	if len(hb.Definitions) != 0 {
		t.Fatalf("no pending draft must mean no extra tools, got %v", hb.Definitions)
	}
	res := hb.Call("1", "cv_use_draft", json.RawMessage(`{}`))
	if !res.IsError {
		t.Fatal("cv_use_draft without a draft must be refused")
	}
}

// Reproduction: a CLI that echoes the whole prompt (>4096 bytes) to stderr
// while still asking a question on stdout must succeed; stderr keeps only
// its bounded head and never becomes a false failure.
func TestModelLongStderrDoesNotFailValidOutput(t *testing.T) {
	m := &modelRunner{argv: []string{"/bin/sh", "-c", "cat >&2; printf '%s' '目标仓库？'"}, timeout: 10 * time.Second}
	big := strings.Repeat("提示词内容", 2000) // 8000 runes, well beyond the 4096-byte stderr cap
	out, err := m.run(context.Background(), big)
	if err != nil {
		t.Fatalf("long stderr must not fail a valid run: %v", err)
	}
	if out.Question != "目标仓库？" {
		t.Fatalf("unexpected output %+v", out)
	}
}
