package intake

// Prompt/route-layer tests for post-delivery follow-up rounds (#958):
// version truthfulness across time and coexisting versions, multi-group
// coverage without folding to the latest, bug feedback that creates
// nothing, and an explicit fix authorization that opens exactly one linked
// issue while retries and the old issue stay untouched. Real-entry tests
// exercise the actual Intake HTTP entry with a scripted model and the real
// /api/v1/intake callback paths (Web and Feishu routes share this layer).

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestFollowupContextEmptyIDsRendersNothing(t *testing.T) {
	if got := followupContext(nil); got != "" {
		t.Fatalf("empty associations must render nothing, got %q", got)
	}
}

func TestFollowupContextContract(t *testing.T) {
	got := followupContext([]string{"42", "71"})
	for _, want := range []string{
		"# Follow-up After Delivery",
		"此刻读到的内容为准",
		"不得把现在读到的最新证据冒充为当时交付版本的证据",
		"逐个工单分别回答",
		"不新建工单",
		"一张必要的修复工单",
		"引用原工单号说明关联",
		"不重复建单",
		"旧工单保持原状",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("followup context missing %q:\n%s", want, got)
		}
	}
}

// deliveredIssueFixture is a merged+closed issue whose delivery evidence
// names a concrete candidate version, so a later evidence change is a
// visible version change.
func deliveredIssueFixture(id string) protocol.Item {
	return protocol.Item{
		Project: "demo",
		Issue: protocol.Issue{
			ID: id, Title: "分享交付", Body: "## Goal\n- 分享交付", Closed: true,
			URL: "https://example.test/demo/issues/" + id,
		},
		Status:  "closed",
		Outcome: protocol.OutcomeDelivered,
		Detail:  "交付摘要：已合入并关闭。",
		PR: protocol.PR{
			ID: "pr-" + id, URL: "https://example.test/demo/pull/" + id,
			Branch: "cv/" + id, Head: "head-v1-" + id, Base: "base", Merged: true,
		},
	}
}

// followupEvidenceFixture pins one evidence version through its head and
// the model observation timestamp.
func followupEvidenceFixture(id, head, summary, at string) intakeapi.IssueEvidence {
	return intakeapi.IssueEvidence{
		Issue:            id,
		ConfiguredChecks: 1,
		Delivery: &intakeapi.DeliveryEvidence{
			Summary:  summary,
			Evidence: "go test ./... passed; no deployment record",
			Review: &intakeapi.ReviewEvidence{
				Decision: "approve", Head: head, Base: "base",
				PendingEvidenceKnown: true,
			},
		},
		Models: []intakeapi.ModelObservation{{
			Model: "zai/glm-5.3", Provider: "zai",
			Source: protocol.ModelSourceReported, Role: "worker",
			OccurredAt: at,
		}},
	}
}

// Days after delivery the user asks about testing and models while two
// groups of issues are associated and a newer fix issue coexists with the
// original delivered one. Each issue must be answered from its own current
// read (the newer evidence names its own version), nothing is folded into
// one latest issue, and nothing is written.
func TestFollowup958MultiGroupVersionedQuestion(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", deliveredIssueFixture("42"), deliveredIssueFixture("71"))
	backend.setEvidence("demo", "42", followupEvidenceFixture("42", "head-v1-42", "v1 summary", "2026-03-01T02:03:00Z"))
	backend.setEvidence("demo", "71", followupEvidenceFixture("71", "head-v1-71", "v1 summary for 71", "2026-03-02T02:03:00Z"))

	promptDump := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", promptDump)
	calls := []issueTestTool{
		{"cv_issues", `{"id":"42"}`},
		{"cv_issues", `{"id":"71"}`},
	}
	script, toolDir := issueTestRecordedToolScript(t, calls, "#42：测试证据为 go test 通过、无部署记录；模型观测 zai/glm-5.3（2026-03-01）。#71 独立核对：同样无部署记录，证据版本为 head-v1-71。两工单分别见各自工单号，未合并结论。")
	// Prepend the prompt dump to the recorded script.
	raw, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	var dump strings.Builder
	dump.WriteString("#!/bin/sh\nprompt=$(cat)\nprintf '%s' \"$prompt\" > \"$PROMPT_DUMP\"\n")
	dump.WriteString(strings.TrimPrefix(string(raw), "#!/bin/sh\n"))
	if err := os.WriteFile(script, []byte(dump.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	h := issueTestHandler(t, srv, script)

	q := dialog.Request{
		Scope: "scope-958-followup", Project: "demo", NextVersion: 1,
		Issues:   []string{"42", "71"},
		Messages: []dialog.Message{{ID: "m1", At: time.Now(), Role: "user", Text: "几天前交付的测试和模型情况现在怎么样？"}},
		Trigger:  dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m1"},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft != nil || resp.Conflict != "" || len(resp.Content) != 0 {
		t.Fatalf("question round produced side effects: %+v", resp)
	}
	if !strings.Contains(resp.Question, "#42") || !strings.Contains(resp.Question, "#71") {
		t.Fatalf("answer must cover both issues separately: %+v", resp.Question)
	}
	for i, id := range []string{"42", "71"} {
		raw, err := os.ReadFile(filepath.Join(toolDir, fmt.Sprintf("%d.json", i+1)))
		if err != nil {
			t.Fatal(err)
		}
		var frame struct {
			Result struct {
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatalf("decode tool reply %d: %v", i+1, err)
		}
		text := frame.Result.Content[0].Text
		if !strings.Contains(text, "# Issue "+id) || !strings.Contains(text, "head-v1-"+id) {
			t.Fatalf("issue %s read missing its own version facts: %s", id, text)
		}
	}
	prompt, err := os.ReadFile(promptDump)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"# Follow-up After Delivery", "#42", "#71",
		"不得把现在读到的最新证据冒充为当时交付版本的证据",
	} {
		if !strings.Contains(string(prompt), want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("question round wrote issues: %+v", creates)
	}
}

// Later round: the evidence for #42 has moved to a new version and the
// previous assistant claim is in history. The round must see both the old
// claim and the new evidence and still write nothing; a bug report inside
// the same conversation creates nothing either (Web route above, Feishu
// route here).
func TestFollowup958FeedbackCreatesNothing(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", deliveredIssueFixture("42"))
	backend.setEvidence("demo", "42", followupEvidenceFixture("42", "head-v2-42", "v2 summary", "2026-03-09T10:00:00Z"))

	const reply = "已记录：分享卡片未发出的现象，受影响的是 #42 的当前版本 head-v2-42。这本身不建工单；如需修复，请明确授权我建一张关联 #42 的修复工单。"
	script := issueTestToolScript(t, []issueTestTool{{"cv_issues", `{"id":"42"}`}}, reply)
	h := issueTestHandler(t, srv, script)

	q := dialog.Request{
		Scope: "scope-958-feedback", Project: "demo", NextVersion: 1,
		Issues: []string{"42"}, Feishu: true,
		Messages: []dialog.Message{
			{ID: "m-old", At: time.Now(), Role: "assistant", Text: "当时 #42 的证据版本是 head-v1-42。"},
			{ID: "m1", At: time.Now(), Role: "user", Text: "分享卡片没发出来，这是个异常"},
		},
		Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m1"},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft != nil || resp.Conflict != "" || len(resp.Content) != 0 {
		t.Fatalf("feedback round produced side effects: %+v", resp)
	}
	if !strings.Contains(resp.Question, "不建工单") {
		t.Fatalf("feedback reply must not pretend to file: %+v", resp.Question)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("feedback round wrote issues: %+v", creates)
	}
}

// With explicit authorization the round creates exactly one fix issue whose
// body cites the original issue; a later retry of the same authorization
// finds the existing fix issue and creates nothing more, and the old issue
// keeps its original record.
func TestFollowup958AuthorizedFixOnceAndRetryDoesNotDuplicate(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", deliveredIssueFixture("42"))
	backend.setEvidence("demo", "42", followupEvidenceFixture("42", "head-v2-42", "v2 summary", "2026-03-09T10:00:00Z"))

	fixBody := "## Problem & Evidence\n- #42 分享卡片未发出（当前版本 head-v2-42）\n\n## Goal\n- 修复并关联 #42"
	fixJSONBody := strings.ReplaceAll(fixBody, "\n", "\\n")
	authMsg := func(id string) dialog.Message {
		return dialog.Message{ID: id, At: time.Now(), Role: "user", Text: "请建一张修复工单修复它，关联 #42"}
	}
	round := func(scope string, script string, msgs ...dialog.Message) dialog.Response {
		h := issueTestHandler(t, srv, script)
		q := dialog.Request{
			Scope: scope, Project: "demo", NextVersion: 1,
			Issues:   []string{"42"},
			Messages: append(msgs, authMsg(scope+"-auth")),
			Trigger:  dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: scope + "-auth"},
		}
		return issueTestPostOK(t, h, issueTestToken, q)
	}

	// Authorization round: prepare, then create the single linked fix issue.
	// Authorization round: prepare, then create the single linked fix issue;
	// the isolated intent verifier grants because the message explicitly asks.
	main := []issueTestTool{
		{"cv_prepare_issue", `{}`},
		{"cv_create_issue", `{"title":"修复 #42 分享卡片未发出","body":"` + fixJSONBody + `"}`},
	}
	var b strings.Builder
	b.WriteString("prompt=$(cat)\ncase \"$prompt\" in\n")
	b.WriteString("  *\"Determine only whether\"*)\n")
	authz := issueTestRPC(t, 1, "cv_authorize_issue", `{}`)
	fmt.Fprintf(&b, "    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n    printf '%%s' '已确认开工意愿。'\n    ;;\n  *)\n", issueTestShellQuote(authz))
	for _, c := range main {
		payload := issueTestRPC(t, 1, c.name, c.args)
		fmt.Fprintf(&b, "    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n", issueTestShellQuote(payload))
	}
	fmt.Fprintf(&b, "    printf '%%s' %s\n    ;;\nesac\n", issueTestShellQuote("已创建修复工单并关联 #42。"))
	script := issueTestWriteScript(t, "model.sh", b.String())
	resp := round("scope-958-fix", script,
		dialog.Message{ID: "m-prev", At: time.Now(), Role: "assistant", Text: "是否授权建修复工单？"})
	if resp.Draft == nil {
		t.Fatalf("authorized round must carry the created issue: %+v", resp)
	}
	creates := backend.createLog()
	if len(creates) != 1 {
		t.Fatalf("authorization must create exactly one issue, got %+v", creates)
	}
	if !strings.Contains(creates[0].Body, "#42") {
		t.Fatalf("fix issue must cite the original issue: %+v", creates[0])
	}

	// Retry round: the fix issue now exists; the model checks and reuses it
	// instead of creating a duplicate.
	backend.setItems("demo", deliveredIssueFixture("42"), issueTestItem("created-1", "修复 #42 分享卡片未发出", fixBody))
	retryScript := issueTestToolScript(t, []issueTestTool{{"cv_issues", `{"id":"created-1"}`}},
		"修复工单 #created-1 已存在且开放，关联 #42；不重复建单。")
	resp2 := round("scope-958-retry", retryScript)
	if resp2.Draft != nil || resp2.Conflict != "" {
		t.Fatalf("retry must not create or conflict: %+v", resp2)
	}
	if !strings.Contains(resp2.Question, "不重复建单") {
		t.Fatalf("retry reply must point at the existing fix issue: %+v", resp2.Question)
	}
	if creates := backend.createLog(); len(creates) != 1 {
		t.Fatalf("retry must not create again: %+v", creates)
	}
	// The original issue keeps its delivered record untouched.
	raw := backend.items["demo"][0]
	if raw.Issue.ID != "42" || !raw.Issue.Closed || raw.PR.Head != "head-v1-42" {
		t.Fatalf("old issue changed: %+v", raw)
	}
}
