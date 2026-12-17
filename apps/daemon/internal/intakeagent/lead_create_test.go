package intakeagent

import (
	"context"
	"strings"
	"testing"
)

func leadTestRequest() Request {
	return Request{
		ConversationID:  "conv-1",
		phase:           phaseDiscussion,
		RequesterOpenID: "u1",
		Actions:         []string{"direct", "confirm"},
		Turns:           []Turn{{MessageID: "m1", SenderOpenID: "u1", Role: RoleUser, Text: "请修复登录超时并直接建单"}},
	}
}

func leadDraftArgs(extra string) string {
	body := strings.TrimSuffix(sampleDraft, "}")
	if extra != "" {
		body += "," + extra
	}
	return body + "}"
}

func TestLeadCreateIssueRequiresCompleteDraftAndDuplicateIssue(t *testing.T) {
	req := leadTestRequest()
	res, err := runNative(req, "create_issue", leadDraftArgs(`"duplicate_issue":0`), "已创建")
	if err != nil || res.Action != "direct" || res.Intent != IntentComplete || res.Draft == nil || len(res.Draft.Labels) != 0 ||
		res.Draft.Title != "修复登录超时" || res.DecisionMessageID != "m1" || res.DecisionSenderOpenID != "u1" ||
		res.DuplicateIssue != 0 || res.DuplicateChoice != "" || res.Reply != "" {
		t.Fatal(res, err)
	}
	if err := ValidateLeadDraft(req, res); err != nil {
		t.Fatal(err)
	}
	req.ConfirmedScope = "仅修复登录会话超时。"
	res, err = runNative(req, "create_issue", strings.Replace(leadDraftArgs(`"duplicate_issue":0`), `"goal":"用户能正常登录",`, "", 1), "")
	if err != nil || res.Draft == nil || res.Draft.Goal != req.ConfirmedScope {
		t.Fatal(res, err)
	}
	req.Turns[0].Text = "先建单，暂时不实施"
	res, err = runNative(req, "create_issue", leadDraftArgs(`"duplicate_issue":0,"labels":["clickvibe:ignore"]`), "")
	if err != nil || res.Draft == nil || len(res.Draft.Labels) != 1 || res.Draft.Labels[0] != "clickvibe:ignore" {
		t.Fatal(res, err)
	}
	if err := ValidateLeadDraft(req, res); err != nil {
		t.Fatal(err)
	}
	// A missing conversation must not re-enable the old confirmation-only path.
	legacy := Request{phase: phaseDiscussion, Actions: []string{"confirm"}, RequesterOpenID: "u1", Turns: []Turn{{MessageID: "m1", SenderOpenID: "u1", Text: "确认"}}}
	if r, err := runNative(legacy, "create_issue", "{}", ""); err == nil || r.Action != "" || r.Draft != nil {
		t.Fatal(r, err)
	}
}

func TestLeadCreateIssueRejectsMissingDuplicateIssueAndInvalidDraft(t *testing.T) {
	req := leadTestRequest()
	for _, args := range []string{
		"{}",
		leadDraftArgs(""),
		leadDraftArgs(`"duplicate_issue":-1`),
		leadDraftArgs(`"duplicate_issue":0,"labels":["other"]`),
		leadDraftArgs(`"duplicate_issue":0,"labels":["clickvibe:ignore","clickvibe:ignore"]`),
		leadDraftArgs(`"duplicate_issue":0,"create_only":true`),
		leadDraftArgs(`"duplicate_issue":0,"duplicate_choice":"new"`),
		leadDraftArgs(`"duplicate_issue":0,"decision_message_id":"other"`),
		leadDraftArgs(`"duplicate_issue":0,"unexpected":"private_value"`),
		strings.Replace(leadDraftArgs(`"duplicate_issue":0`), "登录后 30 秒掉线", "", 1),
		strings.Replace(leadDraftArgs(`"duplicate_issue":0`), "修复登录超时", strings.Repeat("长", 51), 1),
		strings.Replace(leadDraftArgs(`"duplicate_issue":0`), `"non_goals":"无"`, `"non_goals":""`, 1),
		strings.Replace(leadDraftArgs(`"duplicate_issue":0`), `"dependencies":[]`, `"dependencies":["bad"]`, 1),
		strings.Replace(leadDraftArgs(`"duplicate_issue":0`), `"dependencies":[]`, `"technical_constraints":["extra"]`, 1),
	} {
		calls := 0
		_, err := runIntakeResult(t.Context(), func(ctx context.Context) ([]byte, error) {
			calls++
			return nil, recordTool(ctx, "create_issue", []byte(args))
		}, req)
		if err == nil || calls != 1 || strings.Contains(err.Error(), "private_value") {
			t.Fatal(args, calls, err)
		}
	}
	// Material path leaks are rejected by the shared draft business check.
	leak := leadTestRequest()
	leak.MaterialDirectory = []string{"/private/materials"}
	leak.Turns[0].Attachments = []AttachmentRef{{Path: "/private/file.png", Name: "file.png", Kind: AttachmentKindImage}}
	leaked := strings.Replace(leadDraftArgs(`"duplicate_issue":0`), "登录后 30 秒掉线", "证据见 /private/file.png", 1)
	if _, err := runNative(leak, "create_issue", leaked, ""); err == nil {
		t.Fatal("material path leaked into lead draft")
	}
}

func TestValidateLeadDraftContract(t *testing.T) {
	req := leadTestRequest()
	valid, err := runNative(req, "create_issue", leadDraftArgs(`"duplicate_issue":0`), "")
	if err != nil {
		t.Fatal(err)
	}
	// req.phase is zero for external callers; validation uses Turns and RequesterOpenID only.
	external := req
	external.phase = 0
	if err := ValidateLeadDraft(external, valid); err != nil {
		t.Fatal(err)
	}
	mutations := []func(*Request, *Result){
		func(r *Request, res *Result) { res.Action = "cancel" },
		func(r *Request, res *Result) { res.Action = "" },
		func(r *Request, res *Result) { res.Intent = IntentUnclear },
		func(r *Request, res *Result) { res.Draft = nil },
		func(r *Request, res *Result) { res.Draft.Title = "" },
		func(r *Request, res *Result) { res.Draft.Labels = []string{"unknown"} },
		func(r *Request, res *Result) { res.Draft.NonGoals = "" },
		func(r *Request, res *Result) { res.Draft.Goal = "" },
		func(r *Request, res *Result) { res.Draft.Dependencies = []string{"bad"} },
		func(r *Request, res *Result) { res.Draft.DesignModuleAnchors = []string{"x"} },
		func(r *Request, res *Result) { res.DuplicateChoice = DupChoiceNew },
		func(r *Request, res *Result) { res.DuplicateChoice = DupChoiceReuse },
		func(r *Request, res *Result) { res.DuplicateIssue = -1 },
		func(r *Request, res *Result) { res.DecisionMessageID = "" },
		func(r *Request, res *Result) { res.DecisionSenderOpenID = "other" },
		func(r *Request, res *Result) { r.RequesterOpenID = "" },
		func(r *Request, res *Result) { r.Turns[0].Handled = true },
		func(r *Request, res *Result) { res.Investigate = true },
		func(r *Request, res *Result) { res.ScopeUnchanged = true },
		func(r *Request, res *Result) { res.SearchIssues = true },
		func(r *Request, res *Result) { res.MaterialIDs = []string{"m-1"} },
		func(r *Request, res *Result) { res.PreflightEvidence = []PreflightEvidence{{Path: "a", Fact: "b"}} },
	}
	for i, mutate := range mutations {
		r, res := external, valid
		draft := *valid.Draft
		res.Draft = &draft
		mutate(&r, &res)
		if err := ValidateLeadDraft(r, res); err == nil {
			t.Fatal("invalid lead draft accepted", i)
		}
	}
	// Pending preflight requires the shared AfterPreflight difference contract.
	pending := leadTestRequest()
	pending.PendingPreflight = true
	pending.phase = 0
	pending.Turns = []Turn{
		{MessageID: "m0", SenderOpenID: "u1", Role: RoleUser, Text: "之前建单"},
		{MessageID: "m1", SenderOpenID: "u1", Role: RoleUser, Text: "预检后补充：还需要支持超时重连", AfterPreflight: true},
	}
	res := valid
	res.DecisionMessageID, res.DecisionSenderOpenID = "m1", "u1"
	if err := ValidateLeadDraft(pending, res); err == nil {
		t.Fatal("pending complete without difference")
	}
	res.PreflightDifferenceMessageID = "m1"
	res.PreflightDifference = "还需要支持超时重连"
	if err := ValidateLeadDraft(pending, res); err != nil {
		t.Fatal(err)
	}
}

func TestLeadToolsExposeDraftAndSameRoundQueries(t *testing.T) {
	req := leadTestRequest()
	req.MaterialDirectory = []string{"/tmp/materials"}
	req.LoadOpenIssues = func(context.Context) ([]IssueRef, error) { return nil, nil }
	defs := intakeTools(req)
	seen := map[string]toolDefinition{}
	for _, d := range defs {
		seen[d.Name] = d
	}
	if _, ok := seen["keep_scope"]; ok {
		t.Fatal("new lead path must not expose keep_scope")
	}
	if _, ok := seen["already_satisfied"]; !ok {
		t.Fatal("new lead path must allow already_satisfied")
	}
	create, ok := seen["create_issue"]
	if !ok {
		t.Fatal("missing create_issue")
	}
	props := create.InputSchema["properties"].(map[string]any)
	if props["create_only"] != nil || props["labels"] == nil {
		t.Fatal("unexpected create_issue schema", props)
	}
	for _, field := range []string{"title", "goal", "problem_evidence", "non_goals", "acceptance_criteria", "dependencies", "duplicate_issue"} {
		if props[field] == nil {
			t.Fatal("create_issue schema missing", field)
		}
	}
	required := create.InputSchema["required"].([]string)
	joined := strings.Join(required, ",")
	for _, field := range []string{"title", "goal", "problem_evidence", "non_goals", "acceptance_criteria", "duplicate_issue"} {
		if !strings.Contains(joined, field) {
			t.Fatal("create_issue missing required", field, joined)
		}
	}
	for _, name := range []string{"search_issues", "read_materials", "inspect_repo"} {
		d, ok := seen[name]
		if !ok {
			t.Fatal("missing query tool", name)
		}
		if !strings.Contains(d.Description, "同轮") || !strings.Contains(d.Description, "多次") {
			t.Fatal("query tool description must explain same-round results and repeated use", name, d.Description)
		}
	}
	// A missing conversation does not switch the tool protocol.
	legacy := Request{phase: phaseDiscussion, Actions: []string{"confirm"}, RequesterOpenID: "u1", Turns: []Turn{{MessageID: "m1", SenderOpenID: "u1", Text: "确认"}}}
	legacySeen := map[string]toolDefinition{}
	for _, d := range intakeTools(legacy) {
		legacySeen[d.Name] = d
	}
	if _, ok := legacySeen["keep_scope"]; ok {
		t.Fatal("obsolete keep_scope returned")
	}
	if p := legacySeen["create_issue"].InputSchema["properties"].(map[string]any); p["title"] == nil {
		t.Fatal("missing draft schema")
	}
}

func TestRepeatedProposeScopeUsesLastProposalOnly(t *testing.T) {
	req := Request{
		phase:           phaseDiscussion,
		RequesterOpenID: "u1",
		Turns:           []Turn{{MessageID: "m1", SenderOpenID: "u1", Role: RoleUser, Text: "这次修在 release/2.x 上"}},
	}
	res, err := runIntakeResult(t.Context(), func(ctx context.Context) ([]byte, error) {
		if err := recordTool(ctx, "propose_scope", []byte(`{"scope":"第一版","target_branch":"release/2.x"}`)); err != nil {
			return nil, err
		}
		return []byte("最终方案。"), recordTool(ctx, "propose_scope", []byte(`{"scope":"第二版"}`))
	}, req)
	if err != nil || res.ScopeRestatement != "第二版" || res.TargetBranch != nil || res.Intent != IntentSupplement || res.Reply != "最终方案。" {
		t.Fatal(res, err)
	}
	res, err = runNative(req, "propose_scope", `{"scope":"唯一版","target_branch":"release/2.x"}`, "说明")
	if err != nil || res.TargetBranch == nil || *res.TargetBranch != "release/2.x" || res.ScopeRestatement != "唯一版" {
		t.Fatal(res, err)
	}
	for _, second := range []string{"keep_scope", "submit_draft", "create_issue"} {
		args := "{}"
		if second == "submit_draft" {
			args = sampleDraft
		}
		_, err := runIntakeResult(t.Context(), func(ctx context.Context) ([]byte, error) {
			if err := recordTool(ctx, "propose_scope", []byte(`{"scope":"第一版"}`)); err != nil {
				return nil, err
			}
			return []byte("文本"), recordTool(ctx, second, []byte(args))
		}, req)
		if err == nil {
			t.Fatal("conflicting formal operations accepted", second)
		}
	}
}
