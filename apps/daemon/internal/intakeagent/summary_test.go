package intakeagent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent/protocol"
)

func summaryTestRequest() Request {
	req := leadTestRequest()
	req.Actions = []string{"direct"}
	return req
}

const sampleDraft = `{"title":"修复登录超时","goal":"用户能正常登录","problem_evidence":"登录后 30 秒掉线","non_goals":"无","acceptance_criteria":"- 登录后保持会话超过 10 分钟","dependencies":[]}`

func runNative(req Request, name, args, text string) (Result, error) {
	return runIntakeResult(context.Background(), func(ctx context.Context) ([]byte, error) {
		return []byte(text), recordTool(ctx, name, json.RawMessage(args))
	}, req)
}

func runDraftTool(req Request, args string) (Result, error) {
	return runNative(req, "create_issue", draftWithNoDuplicate(args), "")
}

func draftWithNoDuplicate(args string) string {
	return strings.Replace(args, "{", "{\"duplicate_issue\":0,", 1)
}

func TestLeadDraftUsesCurrentRequester(t *testing.T) {
	for _, action := range []string{"direct", "confirm"} {
		req := summaryTestRequest()
		req.Actions = []string{action}
		r, err := runDraftTool(req, sampleDraft)
		if err != nil || r.Draft == nil || r.Draft.Title != "修复登录超时" || r.Intent != IntentComplete || r.DecisionMessageID != "m1" || r.DecisionSenderOpenID != "u1" || r.Action != action || r.DuplicateChoice != "" || r.DuplicateIssue != 0 {
			t.Fatal(action, r, err)
		}
	}
	for _, mutate := range []func(*Request){
		func(r *Request) { r.Turns[0].MessageID = "" },
		func(r *Request) { r.RequesterOpenID = "" },
		func(r *Request) { r.Turns[0].Handled = true },
		func(r *Request) { r.Turns[0].SenderOpenID = "other" },
		func(r *Request) { r.Actions = []string{"reuse", "new"} },
	} {
		req := summaryTestRequest()
		mutate(&req)
		if _, err := runDraftTool(req, sampleDraft); err == nil {
			t.Fatal("invalid authority", req)
		}
	}
}

func TestSummaryRejectsInvalidOrConflictingToolsWithoutRepair(t *testing.T) {
	for _, arg := range []string{
		"{}", sampleDraft + sampleDraft, "bad text", sampleDraft + " trailing", string([]byte{0xff}),
		strings.Replace(sampleDraft, "登录后 30 秒掉线", "", 1),
		strings.Replace(sampleDraft, "修复登录超时", strings.Repeat("长", 51), 1),
		strings.Replace(sampleDraft, "用户能正常登录", "", 1),
		strings.Replace(sampleDraft, `"non_goals":"无"`, `"non_goals":""`, 1),
		strings.Replace(sampleDraft, `"dependencies":[]`, `"dependencies":["invalid"]`, 1),
		strings.Replace(sampleDraft, `"dependencies":[]`, `"technical_constraints":["extra"]`, 1),
		`{"decision_message_id":"m2",` + sampleDraft[1:], `{"decision_sender_open_id":"other",` + sampleDraft[1:],
		`{"duplicate_choice":"reuse",` + sampleDraft[1:], `{"duplicate_issue":-1,` + sampleDraft[1:],
		`{"duplicate_choice":"reuse"}`, `{"unexpected":"private_value"}`,
	} {
		calls := 0
		_, err := runIntakeResult(t.Context(), func(ctx context.Context) ([]byte, error) {
			calls++
			return nil, recordTool(ctx, "create_issue", []byte(draftWithNoDuplicate(arg)))
		}, summaryTestRequest())
		if err == nil || calls != 1 || strings.Contains(err.Error(), "private_value") {
			t.Fatal(arg, calls, err)
		}
	}
	for _, tool := range []string{"create_issue", "propose_scope", "submit_draft", "already_satisfied"} {
		r, err := runIntakeResult(t.Context(), func(ctx context.Context) ([]byte, error) {
			if err := recordTool(ctx, "create_issue", []byte(draftWithNoDuplicate(sampleDraft))); err != nil {
				return nil, err
			}
			return nil, recordTool(ctx, tool, []byte(sampleDraft))
		}, summaryTestRequest())
		if err == nil && (r.Action != "" || r.Draft != nil || r.Reply == "") {
			t.Fatal("conflicting calls", tool)
		}
	}
}

func TestSummaryTextHasNoAuthority(t *testing.T) {
	for _, text := range []string{"要覆盖哪些终端？", sampleDraft, "说明文字\n```clickvibe-result\n" + sampleDraft + "\n```", "\u0060``json\n" + sampleDraft + "\n```", sampleDraft + sampleDraft} {
		r, err := runIntakeResult(t.Context(), func(context.Context) ([]byte, error) { return []byte(text), nil }, summaryTestRequest())
		if err != nil || r.Reply != text || r.Intent != "" || r.Draft != nil || r.DecisionMessageID != "" {
			t.Fatal(r, err)
		}
	}
	for _, invalid := range []string{"", string([]byte{0xff})} {
		if _, err := runIntakeResult(t.Context(), func(context.Context) ([]byte, error) { return []byte(invalid), nil }, summaryTestRequest()); err == nil {
			t.Fatal("missing or corrupt text")
		}
	}
}

func TestSummaryToolDiscardedOnFailureOrCancellation(t *testing.T) {
	transport := errors.New("transport")
	for _, want := range []error{transport, context.Canceled} {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		res, err := runIntakeResult(ctx, func(ctx context.Context) ([]byte, error) {
			calls++
			if e := recordTool(ctx, "create_issue", []byte(draftWithNoDuplicate(sampleDraft))); e != nil {
				return nil, e
			}
			if want == context.Canceled {
				cancel()
				return nil, nil
			}
			return nil, transport
		}, summaryTestRequest())
		cancel()
		if !errors.Is(err, want) || calls != 1 || res.Draft != nil {
			t.Fatal(res, err, calls)
		}
	}
}

func TestIntakePromptAllowsProseAndExplainsTools(t *testing.T) {
	for _, req := range []Request{summaryMaterialRequest(), discussionMaterialRequest()} {
		p := buildIntakePrompt(req, nil, protocol.Intake{})
		for _, bad := range []string{"clickvibe-result", "只输出一个 JSON", "decision_sender_open_id", "issue_draft", "scope_unchanged=true"} {
			if strings.Contains(p, bad) {
				t.Fatal(bad)
			}
		}
		if !strings.Contains(p, "read_materials") || !strings.Contains(p, "自然") || strings.Contains(p, "submit_draft") {
			t.Fatal(p)
		}
	}
}

func TestDiscussionNativeActionsBoundToRequester(t *testing.T) {
	req := Request{phase: phaseDiscussion, Actions: []string{"confirm", "cancel"}, RequesterOpenID: "owner", Turns: []Turn{{MessageID: "now", SenderOpenID: "owner", Text: "没错，就这样，先改成这样我看看"}}}
	r, err := runNative(req, "create_issue", leadDraftArgs(`"duplicate_issue":0`), "已创建")
	if err != nil || r.Action != "confirm" || r.DecisionMessageID != "now" || r.DecisionSenderOpenID != "owner" || r.Reply != "" {
		t.Fatal(r, err)
	}
	if _, err = runNative(req, "submit_draft", sampleDraft, ""); err == nil {
		t.Fatal("discussion accepted draft")
	}
	if _, err = runNative(req, "create_issue", leadDraftArgs(`"create_only":true,"duplicate_issue":0`), ""); err == nil {
		t.Fatal("unsupported mode")
	}
	req.Turns[0].Text = "先建单别动工"
	if r, err = runNative(req, "create_issue", leadDraftArgs(`"duplicate_issue":0,"labels":["clickvibe:ignore"]`), ""); err != nil || r.Draft == nil || len(r.Draft.Labels) != 1 || r.Draft.Labels[0] != "clickvibe:ignore" {
		t.Fatal(r, err)
	}
	req.Turns = append(req.Turns, Turn{SenderOpenID: "other", MessageID: "next"})
	if _, err = runNative(req, "create_issue", leadDraftArgs(`"duplicate_issue":0`), ""); err == nil {
		t.Fatal("other sender")
	}
}

func TestDiscussionScopeAndArtifacts(t *testing.T) {
	req := Request{phase: phaseDiscussion}
	res, err := runIntakeResult(t.Context(), func(ctx context.Context) ([]byte, error) {
		if e := recordTool(ctx, "attach_artifact", []byte(`{"name":"a.md","content_type":"text/markdown","description":"示意","content":"内容"}`)); e != nil {
			return nil, e
		}
		return []byte("可以。"), recordTool(ctx, "propose_scope", []byte(`{"scope":"使用标签"}`))
	}, req)
	if err != nil || res.ScopeRestatement != "使用标签" || res.Intent != IntentSupplement || res.Reply != "可以。" || len(res.Artifacts) != 1 {
		t.Fatal(res, err)
	}
}

func TestDraftDependencyRendering(t *testing.T) {
	for _, deps := range []string{`[]`, `["None"]`, `["#24","team/project#31"]`} {
		req := summaryTestRequest()
		r, err := runDraftTool(req, strings.Replace(sampleDraft, `"dependencies":[]`, `"dependencies":`+deps, 1))
		if err != nil {
			t.Fatal(deps, err)
		}
		body := BuildIssueBody(r.Draft, "")
		if strings.Contains(deps, "#24") {
			if !strings.Contains(body, "Depends-on: #24") || !strings.Contains(body, "Depends-on: team/project#31") {
				t.Fatal(body)
			}
		} else if !strings.Contains(body, "## Dependencies\n\n- None") {
			t.Fatal(body)
		}
	}
}

func TestBranchInConversationNeedsAnExplicitProposal(t *testing.T) {
	req := Request{phase: phaseDiscussion, RequesterOpenID: "u", Turns: []Turn{{Role: RoleUser, MessageID: "m", SenderOpenID: "u", Text: "请将目标分支设为 release/2.x 是什么意思？"}}}
	if _, selected, _ := ParseTargetBranch(req.Turns[0].Text); selected {
		t.Fatal("ordinary question selected a branch")
	}
	if b, selected, bad := ParseTargetBranch("/base-branch release/2.x\n修复登录"); b != "release/2.x" || !selected || bad {
		t.Fatal("explicit command")
	}
	const args = `{"scope":"修复登录","target_branch":"release/2.x"}`
	req.Turns[0].Text = "这次登录问题修在 release/2.x 上吧"
	r, err := runNative(req, "propose_scope", args, "")
	if err != nil || r.TargetBranch == nil || *r.TargetBranch != "release/2.x" || r.Action != "" {
		t.Fatal(r, err)
	}
	for _, bad := range []string{"refs/heads/other", "../head", "dev\nmain"} {
		raw, _ := json.Marshal(map[string]string{"scope": "修复登录", "target_branch": bad})
		if _, err := runNative(req, "propose_scope", string(raw), ""); err == nil {
			t.Fatal("invalid target", bad)
		}
	}
	req.Turns[0].SenderOpenID = "other"
	if _, err := runNative(req, "propose_scope", args, ""); err == nil {
		t.Fatal("other member selected the target")
	}
}

func TestSummaryKeepsConfirmedGoal(t *testing.T) {
	req := summaryTestRequest()
	req.ConfirmedScope = "已起名的作者仍显示认证名字。未起名时优先显示当次任务标签。"
	defs := intakeTools(req)
	for _, d := range defs {
		if d.Name == "create_issue" && d.InputSchema["properties"].(map[string]any)["goal"] != nil {
			t.Fatal("asked the model to redraft the confirmed goal")
		}
	}
	for _, args := range []string{sampleDraft, strings.Replace(sampleDraft, `"goal":"用户能正常登录",`, "", 1)} {
		res, err := runDraftTool(req, args)
		if err != nil || res.Draft.Goal != req.ConfirmedScope {
			t.Fatal(err, res.Draft)
		}
	}
	if !strings.Contains(buildIntakePrompt(req, nil, protocol.Intake{}), req.ConfirmedScope) {
		t.Fatal("missing authoritative scope")
	}
}

func TestSummaryPromptUsesTurnNumbersInsteadOfChannelIDs(t *testing.T) {
	req := summaryTestRequest()
	req.RequesterOpenID = "private-user"
	req.Turns = []Turn{{Role: RoleAssistant, MessageID: "private-offer", Handled: true, Text: "本次仅修复登录超时。"}, {Role: RoleUser, MessageID: "private-message", SenderOpenID: "private-user", Text: "这样处理吧"}}
	req.ConfirmedOfferID = "private-offer"
	p := buildIntakePrompt(req, nil, protocol.Intake{})
	if strings.Contains(p, "private-") || !strings.Contains(p, "[已确认方案]") || !strings.Contains(p, "2. [当前批次] [需求提出人]") {
		t.Fatal("expected numbered evidence without platform ids")
	}
}
