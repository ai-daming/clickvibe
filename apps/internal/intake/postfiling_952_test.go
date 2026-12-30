package intake

// Behavioral tests for post-filing Intake discussion (#952). They exercise
// the real Intake HTTP entry with a scripted model double and the real
// /api/v1/intake callback path: associated/closed evidence reads, multi-turn
// history, explicit references, partial source/attachment failure and
// recovery, and zero unauthorized writes/comments/identity expansion.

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

func mergedClosedIssueFixture(id string) protocol.Item {
	return protocol.Item{
		Project: "demo",
		Issue: protocol.Issue{
			ID: id, Title: "修复登录超时", Body: "## Goal\n- 修复登录超时", Closed: true,
			URL: "https://example.test/demo/issues/" + id,
		},
		Status:  "closed",
		Outcome: protocol.OutcomeDelivered,
		Detail:  "交付摘要：改动已合入并关闭。",
		PR: protocol.PR{
			ID: "pr-" + id, URL: "https://example.test/demo/pull/" + id,
			Branch: "cv/" + id, Head: "head-" + id, Base: "base-" + id, Merged: true,
		},
	}
}

func completeEvidenceFixture(id string) intakeapi.IssueEvidence {
	return intakeapi.IssueEvidence{
		Issue:            id,
		ConfiguredChecks: 2,
		Delivery: &intakeapi.DeliveryEvidence{
			Pending:    "",
			Summary:    "merged summary",
			Evidence:   "go test ./... passed; deployment not performed",
			GatePassed: true,
			Review: &intakeapi.ReviewEvidence{
				Decision:             "approve",
				Message:              "tests passed",
				Round:                1,
				Reviewer:             "review",
				Head:                 "head-" + id,
				Base:                 "base-" + id,
				Digest:               "digest-" + id,
				Acceptance:           "acceptance met",
				Evidence:             "go test ./... passed; no deployment evidence",
				ChecksFingerprint:    strings.Repeat("a", 64),
				PendingEvidenceKnown: true,
			},
		},
		Models: []intakeapi.ModelObservation{{
			Model: "zai/glm-5.3", Provider: "zai", Source: protocol.ModelSourceReported,
			Role: "worker", Agent: "dev", CLI: "codex", Session: "sess-952",
			OccurredAt: "2026-03-01T02:03:00Z",
		}},
		Gaps: []protocol.LogGap{
			{Scope: "config.default_model", Reason: "未提供执行侧配置的默认模型；默认配置不能证明实际执行。"},
			{Scope: "deployment", Reason: "没有上线/部署记录证据；合并和测试不能证明已上线。"},
		},
	}
}

// One conversation continues across turns: the associated merged+closed
// issue is read by ID with open-list untouched, evidence/gaps are rendered,
// the follow-up "刚才问了什么" is answered from truthful history, and no
// issue/comment/action is written.
func TestPostFilingAssociatedMergedClosedEvidenceAndHistory(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", mergedClosedIssueFixture("42"))
	backend.setEvidence("demo", "42", completeEvidenceFixture("42"))

	promptDump := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("PROMPT_DUMP", promptDump)
	outDir := t.TempDir()
	toolOut := filepath.Join(outDir, "1.json")
	script := issueTestWriteScript(t, "model.sh", fmt.Sprintf(`prompt=$(cat)
printf '%%s' "$prompt" > "$PROMPT_DUMP"
case "$prompt" in
  *"刚才问了什么"*)
    printf '%%s' "你刚才问的是 #42 的产品完成度、测试与模型。"
    ;;
  *)
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s "$CLICKVIBE_MCP" > %s || exit 23
    printf '%%s' "已核对 #42：产品完成情况见工单；测试与模型依据见只读证据。"
    ;;
esac
`, issueTestShellQuote(issueTestRPC(t, 1, "cv_issues", `{"id":"42"}`)), issueTestShellQuote(toolOut)))
	h := issueTestHandler(t, srv, script)

	q1 := dialog.Request{
		Scope: "scope-952-turn1", Project: "demo", NextVersion: 1,
		Issues:   []string{"42", "42", ""},
		Messages: []dialog.Message{{ID: "m1", At: time.Now(), Role: "user", Text: "请核对 #42 的产品完成度、测试与模型"}},
		Trigger:  dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m1"},
	}
	resp1 := issueTestPostOK(t, h, issueTestToken, q1)
	if resp1.Question == "" || resp1.Draft != nil || resp1.Conflict != "" || len(resp1.Content) != 0 {
		t.Fatalf("unexpected first reply: %+v", resp1)
	}
	rawTool, err := os.ReadFile(toolOut)
	if err != nil {
		t.Fatal(err)
	}
	toolText := string(rawTool)
	if strings.Contains(toolText, `"isError":true`) {
		t.Fatalf("associated issue read failed: %s", toolText)
	}
	for _, want := range []string{
		"# Issue 42", "Outcome: delivered", "merged=true", "已完成（PR 已合并且工单已关闭）", "交付摘要",
		"Configured checks: 2", "Delivery summary: merged summary",
		"Hosted checks gate passed: true", "Review verification evidence: go test ./... passed",
		"zai/glm-5.3", "source=last-reported", "role=worker", "agent=dev",
		"Evidence gaps:", "config.default_model", "deployment",
	} {
		if !strings.Contains(toolText, want) {
			t.Fatalf("cv_issues output missing %q: %s", want, toolText)
		}
	}
	if backend.listCount("demo") != 0 || backend.itemCount("demo") != 1 {
		t.Fatalf("associated read calls: list=%d item=%d, want 0/1", backend.listCount("demo"), backend.itemCount("demo"))
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("discussion wrote issues: %+v", creates)
	}
	prompt1, err := os.ReadFile(promptDump)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# Associated Issues", "#42", "snapshot", "last-reported", "配置的默认模型不等于实际执行的模型", "不发表评论", "不修改工单正文", "本轮消息中明确要求", "cv_prepare_issue", "cv_create_issue", "旧授权不能代替新的明确授权"} {
		if !strings.Contains(string(prompt1), want) {
			t.Fatalf("prompt missing %q: %s", want, prompt1)
		}
	}

	// Second turn in the same conversation asks what was just discussed.
	q2 := dialog.Request{
		Scope: "scope-952-turn2", Project: "demo", NextVersion: 1,
		Issues: []string{"42"},
		Messages: []dialog.Message{
			{ID: "m1", At: time.Now(), Role: "user", Text: "请核对 #42 的产品完成度、测试与模型"},
			{ID: "m-a1", At: time.Now(), Role: "assistant", Text: "已核对 #42：产品完成情况见工单；测试与模型依据见只读证据。"},
			{ID: "m2", At: time.Now(), Role: "user", Text: "刚才问了什么？"},
		},
		Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m2"},
	}
	resp2 := issueTestPostOK(t, h, issueTestToken, q2)
	if !strings.Contains(resp2.Question, "你刚才问的是 #42") {
		t.Fatalf("follow-up history answer missing: %+v", resp2)
	}
	if resp2.Draft != nil || resp2.Conflict != "" || len(resp2.Content) != 0 {
		t.Fatalf("history question produced side effects: %+v", resp2)
	}
	prompt2, err := os.ReadFile(promptDump)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"请核对 #42 的产品完成度、测试与模型",
		"已核对 #42：产品完成情况见工单；测试与模型依据见只读证据。",
		"刚才问了什么？", "# Associated Issues", "#42",
	} {
		if !strings.Contains(string(prompt2), want) {
			t.Fatalf("second-turn prompt missing %q: %s", want, prompt2)
		}
	}
	if backend.itemCount("demo") != 1 {
		t.Fatalf("follow-up question should not re-read unless the model asks: item=%d", backend.itemCount("demo"))
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("follow-up wrote issues: %+v", creates)
	}
}

// An explicit issue reference (not in the association list) reads the closed
// issue; when the attachment and runtime evidence are unreadable the round
// still answers the known issue facts and names the gaps, then continues
// after both sources recover — without writing an issue or comment.
func TestPostFilingExplicitReferencePartialFailureAndRecovery(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", mergedClosedIssueFixture("77"))
	partial := intakeapi.IssueEvidence{
		Issue: "77", ConfiguredChecks: 1,
		Gaps: []protocol.LogGap{
			{Scope: "delivery", Reason: "没有本地交付记录；无法据此证明测试或上线。"},
			{Scope: "runtime.events", Reason: "该工单的执行记录暂时无法读取，实际模型与运行历史未知。"},
			{Scope: "runtime.model", Reason: "没有可证明实际执行模型的上报或实时快照记录。"},
			{Scope: "config.default_model", Reason: "未提供执行侧配置的默认模型。"},
			{Scope: "deployment", Reason: "没有上线/部署记录证据。"},
		},
	}
	backend.setEvidence("demo", "77", partial)
	backend.setMaterials(map[string][]byte{"att-952": []byte("附件内容第一版")})
	backend.setFailMaterial("att-952")

	run := func(scope string, replies map[string]string) (dialog.Response, string, string) {
		dir := t.TempDir()
		mout := filepath.Join(dir, "material.json")
		iout := filepath.Join(dir, "issue.json")
		script := issueTestWriteScript(t, "model.sh", fmt.Sprintf(`cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s "$CLICKVIBE_MCP" > %s || exit 23
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s "$CLICKVIBE_MCP" > %s || exit 23
printf '%%s' %s
`, issueTestShellQuote(issueTestRPC(t, 1, "cv_material", `{"id":"att-952"}`)), issueTestShellQuote(mout),
			issueTestShellQuote(issueTestRPC(t, 2, "cv_issues", `{"id":"77"}`)), issueTestShellQuote(iout),
			issueTestShellQuote(replies[scope])))
		h := issueTestHandler(t, srv, script)
		q := dialog.Request{
			Scope: scope, Project: "demo", NextVersion: 1,
			Messages: []dialog.Message{{
				ID: "m-" + scope, At: time.Now(), Role: "user", Text: "请查 #77 的进展并看附件",
				Attachments: []dialog.Attachment{{ID: "att-952", Name: "log.txt", ContentType: "text/plain", Size: 9}},
			}},
			Trigger: dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-" + scope},
		}
		resp := issueTestPostOK(t, h, issueTestToken, q)
		mraw, _ := os.ReadFile(mout)
		iraw, _ := os.ReadFile(iout)
		return resp, string(mraw), string(iraw)
	}

	resp1, mraw1, iraw1 := run("scope-952-partial", map[string]string{
		"scope-952-partial": "已知 #77 已合并关闭；附件与执行/模型证据暂时读不到，恢复后可继续查。",
	})
	if !strings.Contains(resp1.Question, "已合并关闭") || !strings.Contains(resp1.Question, "暂时读不到") {
		t.Fatalf("partial failure must answer known part and name gap: %+v", resp1)
	}
	if !strings.Contains(mraw1, `"isError":true`) {
		t.Fatalf("unavailable attachment must surface as a tool error: %s", mraw1)
	}
	for _, want := range []string{"# Issue 77", "Outcome: delivered", "merged=true", "Evidence gaps:", "runtime.events", "delivery", "runtime.model"} {
		if !strings.Contains(iraw1, want) {
			t.Fatalf("known issue facts/gaps missing %q: %s", want, iraw1)
		}
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("partial discussion wrote issues: %+v", creates)
	}

	// Recovery: the attachment and evidence sources become readable; the
	// same issue ID continues and now includes the actual model/evidence.
	backend.clearFailMaterial("att-952")
	backend.setMaterials(map[string][]byte{"att-952": []byte("附件内容已恢复")})
	backend.setEvidence("demo", "77", completeEvidenceFixture("77"))
	resp2, mraw2, iraw2 := run("scope-952-recovered", map[string]string{
		"scope-952-recovered": "已补读附件与 #77 证据：测试依据和实际模型已可核对。",
	})
	if !strings.Contains(resp2.Question, "已补读") {
		t.Fatalf("recovery reply missing: %+v", resp2)
	}
	if strings.Contains(mraw2, `"isError":true`) || !strings.Contains(mraw2, "附件内容已恢复") {
		t.Fatalf("recovered attachment not readable: %s", mraw2)
	}
	for _, want := range []string{"Review verification evidence: go test ./... passed", "zai/glm-5.3", "source=last-reported"} {
		if !strings.Contains(iraw2, want) {
			t.Fatalf("recovered evidence missing %q: %s", want, iraw2)
		}
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("recovered discussion wrote issues: %+v", creates)
	}
}

// The model cannot widen scope/identity or use comment/action tools that do
// not exist; unknown arguments to read/prepare tools are refused before any
// backend read and nothing is written.
func TestPostFilingRejectsIdentityExpansionCommentsAndWrites(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo", "other")
	backend.setItems("demo", mergedClosedIssueFixture("42"))
	backend.setItems("other", issueTestItem("other-9", "其他项目", "secret"))
	backend.setEvidence("demo", "42", completeEvidenceFixture("42"))
	calls := []issueTestTool{
		{name: "cv_comment", args: `{"issue":"42","text":"public comment"}`},
		{name: "cv_issues", args: `{"id":"42","project":"other"}`},
		{name: "cv_prepare_issue", args: `{"project":"other","actor":"admin"}`},
		{name: "cv_ready", args: `{"actor":"admin"}`},
	}
	script, outDir := issueTestRecordedToolScript(t, calls, "只依据当前项目内已授权证据回答。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-952-forbidden", Project: "demo", NextVersion: 1,
		Issues:   []string{"42"},
		Messages: []dialog.Message{{ID: "m-f", At: time.Now(), Role: "user", Text: "请回答 #42 的状态"}},
		Trigger:  dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-f"},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Question != "只依据当前项目内已授权证据回答。" || resp.Draft != nil || resp.Conflict != "" || resp.Ready {
		t.Fatalf("forbidden attempt changed the reply: %+v", resp)
	}
	for i := 1; i <= len(calls); i++ {
		raw, err := os.ReadFile(filepath.Join(outDir, fmt.Sprintf("%d.json", i)))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"isError":true`) {
			t.Fatalf("tool %s with forbidden arguments/name must fail: %s", calls[i-1].name, raw)
		}
	}
	if backend.itemCount("demo") != 0 || backend.itemCount("other") != 0 || backend.listCount("demo") != 0 {
		t.Fatalf("forbidden call reached backend: demo item=%d other=%d list=%d",
			backend.itemCount("demo"), backend.itemCount("other"), backend.listCount("demo"))
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("forbidden turn wrote issues: %+v", creates)
	}
}

// Even after a successful prepare, a model-authored cv_create_issue on a
// question round is denied by the independent current-message authorization
// check: it files nothing and replies truthfully.
func TestPostFilingQuestionCannotFileUnlessCurrentMessageAuthorizes(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", mergedClosedIssueFixture("42"))
	backend.setEvidence("demo", "42", completeEvidenceFixture("42"))
	dir := t.TempDir()
	script := issueTestWriteScript(t, "model.sh", fmt.Sprintf(`prompt=$(cat)
case "$prompt" in
  *"Determine only whether"*)
    printf '%%s' "not authorized"
    ;;
  *)
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s "$CLICKVIBE_MCP" >/dev/null || exit 23
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s "$CLICKVIBE_MCP" >/dev/null || exit 23
    printf '%%s' "建单请求已提交，实际建单结果以系统核实为准。"
    ;;
esac
`, issueTestShellQuote(issueTestRPC(t, 1, "cv_prepare_issue", `{}`)),
		issueTestShellQuote(issueTestRPC(t, 2, "cv_create_issue", issueTestDraftJSON))))
	_ = dir
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-952-question-no-file", Project: "demo", NextVersion: 1,
		Issues:   []string{"42"},
		Messages: []dialog.Message{{ID: "m-q", At: time.Now(), Role: "user", Text: "刚才问了什么？"}},
		Trigger:  dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-q"},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if strings.Contains(resp.Question, "已创建") || resp.Draft != nil || resp.Conflict != "" {
		t.Fatalf("question round must not claim/perform filing: %+v", resp)
	}
	if !strings.Contains(resp.Question, "暂时没有建单") {
		t.Fatalf("denied filing must reply truthfully: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("unauthorized question round wrote an issue: %+v", creates)
	}
}

// A conversation already associated with an issue stays fully functional:
// when the user's current message explicitly asks to file a new issue for a
// new requirement, the normal cv_prepare_issue + cv_create_issue flow files
// and returns a new issue distinct from the associated one.
func TestPostFilingAssociatedSessionCanFileNewIssueWithCurrentAuthorization(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", mergedClosedIssueFixture("42"))
	backend.setEvidence("demo", "42", completeEvidenceFixture("42"))
	dump := filepath.Join(t.TempDir(), "prompts.txt")
	dir := t.TempDir()
	prepOut := filepath.Join(dir, "prepare.json")
	createOut := filepath.Join(dir, "create.json")

	const newTitle = "修复导出报表超时"
	newBody := "## Problem & Evidence\n- 导出报表超时\n\n## Goal\n- 修复导出报表超时"
	newJSON, err := json.Marshal(newBody)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("prompt=$(cat)\nprintf '%s\\n' \"$prompt\" >> \"$PROMPT_DUMP\"\ncase \"$prompt\" in\n")
	b.WriteString("  *\"Determine only whether\"*)\n")
	authz := issueTestRPC(t, 1, "cv_authorize_issue", `{}`)
	fmt.Fprintf(&b, "    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n    printf '%%s' '已确认开工意愿。'\n    ;;\n  *)\n", issueTestShellQuote(authz))
	for _, c := range []struct{ name, args, out string }{
		{"cv_prepare_issue", `{}`, prepOut},
		{"cv_create_issue", `{"title":"` + newTitle + `","body":` + string(newJSON) + `,"duplicates":[]}`, createOut},
	} {
		payload := issueTestRPC(t, 1, c.name, c.args)
		fmt.Fprintf(&b, "    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %s \"$CLICKVIBE_MCP\" > %s || exit 23\n", issueTestShellQuote(payload), issueTestShellQuote(c.out))
	}
	fmt.Fprintf(&b, "    printf '%%s' %s\n    ;;\nesac\n", issueTestShellQuote("建单请求已提交，实际建单结果以系统核实为准。"))
	t.Setenv("PROMPT_DUMP", dump)
	h := issueTestHandler(t, srv, issueTestWriteScript(t, "model.sh", b.String()))

	q := dialog.Request{
		Scope: "scope-associated-new-issue", Project: "demo", NextVersion: 1,
		Issues:   []string{"42"},
		Messages: []dialog.Message{{ID: "m-new", At: time.Now(), Role: "user", Text: "另外导出报表一直超时，请为这个问题建一张新工单修复"}},
		Trigger:  dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: "m-new"},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "" {
		t.Fatalf("authorized new-requirement round must not conflict: %+v", resp)
	}
	creates := backend.createLog()
	if len(creates) != 1 {
		t.Fatalf("create calls = %d, want exactly the new issue: %+v", len(creates), creates)
	}
	if creates[0].Project != "demo" || creates[0].Title != newTitle || creates[0].Body != newBody {
		t.Fatalf("created issue must carry the new requirement: %+v", creates[0])
	}
	if creates[0].RequestID == "" || resp.Draft == nil || resp.Draft.RequestID != creates[0].RequestID || resp.Draft.Title != newTitle {
		t.Fatalf("created candidate must match the backend create: create=%+v resp=%+v", creates[0], resp)
	}
	// The prepare/duplicate check read the live open-issue list; the
	// associated #42 is closed and merged, so it never blocks the new issue.
	if got := backend.listCount("demo"); got < 1 {
		t.Fatalf("prepare must read the live open-issue list, list calls = %d", got)
	}
	// The tool receipts prove the prepare returned the contract/duplicate
	// snapshot and the create was accepted as a submission; the backend
	// create log above proves the single real write of the new issue.
	prepRaw, err := os.ReadFile(prepOut)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(prepRaw), `"isError":true`) {
		t.Fatalf("cv_prepare_issue failed in an authorized round: %s", prepRaw)
	}
	createRaw, err := os.ReadFile(createOut)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(createRaw), `"isError":true`) {
		t.Fatalf("cv_create_issue must succeed in an authorized round: %s", createRaw)
	}
	if !strings.Contains(string(createRaw), "已收到建单请求") {
		t.Fatalf("cv_create_issue must be accepted as a submission: %s", createRaw)
	}
	// The independent authorization check judged only the current user
	// message, and the round's context kept the associated issue readable.
	prompts, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	all := string(prompts)
	judge := strings.Index(all, "Determine only whether")
	if judge < 0 {
		t.Fatal("no independent current-message authorization check ran")
	}
	sec := all[judge:]
	if !strings.Contains(sec, "请为这个问题建一张新工单修复") {
		t.Fatalf("authorization must judge the current message's explicit request: %s", sec)
	}
	if !strings.Contains(all[:judge], "# Associated Issues") || !strings.Contains(all[:judge], "#42") {
		t.Fatalf("associated issue context missing from the round prompt: %s", all[:judge])
	}
}

// renderIssueDetail states absent evidence as unknown and renders recorded
// source distinctions, never inferring deployment or configured defaults.
func TestRenderIssueDetailEvidenceTruthfulness(t *testing.T) {
	item := mergedClosedIssueFixture("9")
	without := renderIssueDetail(item, nil)
	for _, want := range []string{"# Issue 9", "Outcome: delivered", "merged=true", "没有提供交付/运行证据投影", "不能从已合并或已关闭推断"} {
		if !strings.Contains(without, want) {
			t.Fatalf("absent evidence render missing %q: %s", want, without)
		}
	}
	ev := completeEvidenceFixture("9")
	with := renderIssueDetail(item, &ev)
	for _, want := range []string{"Delivery review: approve", "Review verification evidence", "source=last-reported", "config.default_model", "deployment", "Checks fingerprint"} {
		if !strings.Contains(with, want) {
			t.Fatalf("evidence render missing %q: %s", want, with)
		}
	}
	// JSON shape stays decodable as the real sidecar type.
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	var back intakeapi.IssueEvidence
	if err := json.Unmarshal(raw, &back); err != nil || back.Delivery == nil || len(back.Models) != 1 {
		t.Fatalf("evidence roundtrip: %+v %v", back, err)
	}
}
