package connector

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// stubEngine builds an engine whose intake discuss call is replaced by fn,
// so the engine's round handling is exercised without a model process.
func stubEngine(t *testing.T, desk *mockDesk, fn discussFunc, dataDir string) *Engine {
	t.Helper()
	cfg := Config{
		DataDir:  dataDir,
		Token:    "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
	}
	cfg.discussFn = fn
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "sup3rsecret", Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}}
	e, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	return e
}

func readyStub(ready bool, question string) discussFunc {
	return func(context.Context, dialog.Request) (dialog.Response, error) {
		return dialog.Response{Question: question, Ready: ready}, nil
	}
}

// The convergence marker surfaces as a round-bound button token; the next
// user message invalidates it, and a stale token click is refused without
// any write.
func TestStartDevelopmentTokenLifecycle(t *testing.T) {
	desk := newMockDesk()
	ctx := context.Background()
	e := stubEngine(t, desk, readyStub(true, "范围已经清楚了。"), "")
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "做一个登录超时修复"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	if !turn.ReadyToDevelop || turn.DevRound == "" {
		t.Fatalf("expected ready marker with token: %+v", turn)
	}
	v, err := e.Conversation("alice", turn.ConversationID)
	if err != nil || v.DevRound != turn.DevRound {
		t.Fatalf("view token: %+v %v", v, err)
	}
	// Foreign user can never click.
	if _, err := e.StartDevelopment(ctx, "bob", turn.ConversationID, turn.DevRound, ""); err == nil || !strings.Contains(err.Error(), "无权") {
		t.Fatalf("foreign click must be 403, got %v", err)
	}
	// A forged token is expired.
	if _, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, "forged", ""); err == nil || !strings.Contains(err.Error(), "已过期") {
		t.Fatalf("forged token must be expired, got %v", err)
	}
	if len(desk.created) != 0 {
		t.Fatalf("refused clicks must not create: %+v", desk.created)
	}
	// The next user message invalidates the old button.
	e.cfg.discussFn = readyStub(false, "还差一点，失败时返回什么？")
	turn2, err := e.Talk(ctx, TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "补充一下"})
	if err != nil {
		t.Fatalf("talk2: %v", err)
	}
	if turn2.ReadyToDevelop || turn2.DevRound != "" {
		t.Fatalf("second round must not carry a button: %+v", turn2)
	}
	if v, _ := e.Conversation("alice", turn.ConversationID); v.DevRound != "" {
		t.Fatalf("old token must be cleared: %+v", v.DevRound)
	}
	if _, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, turn.DevRound, ""); err == nil || !strings.Contains(err.Error(), "已过期") {
		t.Fatalf("stale token click must be expired, got %v", err)
	}
	if len(desk.created) != 0 {
		t.Fatalf("stale click must not create: %+v", desk.created)
	}
}

// createScript makes the model call cv_create_issue with the given draft.
func createScript(t *testing.T, title, body, duplicates string) []string {
	t.Helper()
	args := map[string]any{"title": title, "body": body}
	if duplicates != "" {
		args["duplicates"] = json.RawMessage(duplicates)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return []string{"/bin/sh", "-c", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_create_issue","arguments":'"$1"'}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 已按会话整理契约并提交。`, "start", string(raw)}
}

// readyScript makes the model reply with a question and mark convergence.
func readyScript(question string) []string {
	return []string{"/bin/sh", "-c", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ready","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo "$1"`, "ready", question}
}

// A valid click runs the authorized round through the existing create chain
// exactly once; repeated clicks (sequential or concurrent) and clicks after
// binding never create a second issue.
func TestStartDevelopmentAuthorizedCreateOnce(t *testing.T) {
	desk := newMockDesk()
	ctx := context.Background()
	e := mustEngine(t, desk, readyScript("范围已经清楚了。"), "")
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
	if err != nil || !turn.ReadyToDevelop || turn.DevRound == "" {
		t.Fatalf("ready round: %+v %v", turn, err)
	}
	e.cfg.setModel(t, createScript(t, "修复登录超时", testDraftBody, ""))
	var wg sync.WaitGroup
	replies := make([]Turn, 3)
	errs := make([]error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			replies[i], errs[i] = e.StartDevelopment(ctx, "alice", turn.ConversationID, turn.DevRound, "")
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("click %d: %v", i, err)
		}
	}
	withItem := 0
	for i := range replies {
		if replies[i].Item != nil && replies[i].Item.Issue.ID != "" {
			withItem++
			continue
		}
		if !strings.Contains(replies[i].Reply, "已创建 Issue") {
			t.Fatalf("replay click %d must point at the bound issue, got %q", i, replies[i].Reply)
		}
	}
	if withItem != 1 {
		t.Fatalf("expected exactly one click to carry the issue, got %d: %+v", withItem, replies)
	}
	v, err := e.Conversation("alice", turn.ConversationID)
	if err != nil || v.IssueID == "" || v.DevRound != "" {
		t.Fatalf("bound conversation view: %+v %v", v, err)
	}
	// Talking on a bound conversation never reaches the model again.
	if _, err := e.Talk(ctx, TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "再聊一句"}); err == nil {
		t.Fatal("bound conversation must refuse further talk")
	}
	if len(desk.created) != 1 {
		t.Fatalf("bound talk must not create: %+v", desk.created)
	}
}

// The start round keeps the duplicate guard: a create that names an open
// similar issue comes back as a confirmable draft, not an issue.
func TestStartDevelopmentKeepsDuplicateGuard(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "登录超时修复"}})
	ctx := context.Background()
	e := mustEngine(t, desk, readyScript("范围已经清楚了。"), "")
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
	if err != nil || turn.DevRound == "" {
		t.Fatalf("ready round: %+v %v", turn, err)
	}
	e.cfg.setModel(t, createScript(t, "修复登录超时", testDraftBody, `["d1"]`))
	got, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, turn.DevRound, "")
	if err != nil {
		t.Fatalf("click: %v", err)
	}
	if got.Item != nil || got.Draft == nil || len(got.Draft.Duplicates) != 1 {
		t.Fatalf("expected duplicate draft, got %+v", got)
	}
	if len(desk.created) != 0 {
		t.Fatalf("duplicate click must not create: %+v", desk.created)
	}
	if v, _ := e.Conversation("alice", turn.ConversationID); len(v.Drafts) == 0 || v.DevRound != "" {
		t.Fatalf("draft must be confirmable and token consumed: %+v", v)
	}
}

// A desk failure keeps the button token and the journalled request; a later
// click settles the uncertain write through the idempotent request ID
// instead of creating a second issue.
func TestStartDevelopmentFailureThenRecovery(t *testing.T) {
	desk := newMockDesk()
	desk.createErr = errors.New("git remote: token=s3cret password=sup3rsecret rejected\nsecond line")
	ctx := context.Background()
	e := mustEngine(t, desk, readyScript("范围已经清楚了。"), "")
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "修复登录超时"})
	if err != nil {
		t.Fatalf("ready round: %v", err)
	}
	e.cfg.setModel(t, createScript(t, "修复登录超时", testDraftBody, ""))
	_, err = e.StartDevelopment(ctx, "alice", turn.ConversationID, turn.DevRound, "")
	if err == nil {
		t.Fatal("expected desk failure")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("failure must stay redacted: %v", err)
	}
	// The token and the journalled pending create survive the failure.
	e.mu.Lock()
	c := e.st.st.Convs[turn.ConversationID]
	pending, token := c.Pending != nil, c.DevRound
	e.mu.Unlock()
	if !pending || token == "" {
		t.Fatalf("uncertain write must be journalled: pending=%v token=%q", pending, token)
	}
	// The desk recovers; the next click resumes the same request ID.
	desk.mu.Lock()
	desk.createErr = nil
	desk.mu.Unlock()
	got, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, turn.DevRound, "")
	if err != nil {
		t.Fatalf("recovery click: %v", err)
	}
	if got.Item == nil || len(desk.created) != 1 {
		t.Fatalf("recovery must settle exactly one create: %+v %+v", got.Item, desk.created)
	}
}

// State written before the feature exists loads fine and carries no button.
func TestLegacyStateWithoutDevRound(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"convs":{"c1":{"id":"c1","kind":"web","user":"alice","project":"demo","messages":[],"drafts":[],"confirms":{},"next_version":1,"updated_at":"2026-01-01T00:00:00Z"}},"feishu":{},"creates":{}}`
	if err := os.WriteFile(filepath.Join(dir, "connector-state.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	e := stubEngine(t, newMockDesk(), nil, dir)
	v, err := e.Conversation("alice", "c1")
	if err != nil || v.DevRound != "" {
		t.Fatalf("legacy conversation must load without a button: %+v %v", v, err)
	}
}

const testDraftBody = "## Problem & Evidence\n- unknown\n\n## Goal\n- 修复登录超时\n\n## Non-goals\n- 无\n\n## Acceptance Criteria\n- [ ] 登录不再超时\n\n## Dependencies\n- None\n\nArchitecture impact: none"
