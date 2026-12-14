package intakeagent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent/protocol"
)

type discussionAgent struct {
	Agent
	calls     []Request
	replies   []Result
	failure   error
	callIndex int
}

func (agent *discussionAgent) Intake(ctx context.Context, req Request) (Result, error) {
	agent.calls = append(agent.calls, req)
	if agent.callIndex >= len(agent.replies) {
		agent.callIndex++
		return Result{}, agent.failure
	}
	result := agent.replies[agent.callIndex]
	agent.callIndex++
	return result, nil
}

func discussionTurns() []Turn {
	return []Turn{
		{MessageID: "m1", SenderOpenID: "ou requester", Role: "requester", Text: "修复登录页报错，新增项目下拉筛选", Handled: true},
		{MessageID: "m2", SenderOpenID: "ou requester", Role: "requester", Text: "这是什么意思，能举个例子吗", Handled: false},
	}
}

func TestDiscussFirstRoundNeverReadsRepo(t *testing.T) {
	agent := &discussionAgent{replies: []Result{{Intent: IntentUnclear, Reply: "请具体说明报错场景。"}}}
	request := Request{
		Repo:            "example/project",
		BaseBranch:      "main",
		ExplicitBranch:  true,
		Turns:           discussionTurns(),
		RequesterOpenID: "ou requester",
	}
	result, err := Discuss(context.Background(), agent, request)
	if err != nil {
		t.Fatalf("Discuss: %v", err)
	}
	if len(agent.calls) != 1 {
		t.Fatalf("round count = %d, want a single first round", len(agent.calls))
	}
	if agent.calls[0].checkRepo {
		t.Fatal("first round must never open a repo snapshot")
	}
	if result.Reply != "请具体说明报错场景。" {
		t.Fatalf("reply = %q", result.Reply)
	}
}

func TestDiscussInvestigateOpensReadOnlySecondRound(t *testing.T) {
	agent := &discussionAgent{replies: []Result{
		{Intent: IntentSupplement, Reply: "需要看一下仓库才能确认。", Investigate: true},
		{Intent: IntentUnclear, Reply: "仓库里 main.go 第 12 行已经有该筛选。"},
	}}
	request := Request{Repo: "example/project", BaseBranch: "main", Turns: discussionTurns(), RequesterOpenID: "ou requester"}
	result, err := Discuss(context.Background(), agent, request)
	if err != nil {
		t.Fatalf("Discuss: %v", err)
	}
	if len(agent.calls) != 2 {
		t.Fatalf("round count = %d, want two rounds", len(agent.calls))
	}
	if agent.calls[0].checkRepo || !agent.calls[1].checkRepo {
		t.Fatal("snapshot must only be opened in the second round")
	}
	if agent.calls[1].explicitBranch != request.ExplicitBranch {
		t.Fatal("second round lost the explicit branch requirement")
	}
	if result.Investigate {
		t.Fatal("second round result must not request another investigation")
	}
	if result.Reply != "仓库里 main.go 第 12 行已经有该筛选。" {
		t.Fatalf("reply = %q", result.Reply)
	}
}

func TestDiscussSecondRoundFailureKeepsPlainAnswer(t *testing.T) {
	agent := &discussionAgent{replies: []Result{
		{Intent: IntentSupplement, Reply: "这个功能在登录模块。", Investigate: true},
	}, failure: context.DeadlineExceeded}
	request := Request{Repo: "example/project", BaseBranch: "main", Turns: discussionTurns(), RequesterOpenID: "ou requester"}
	result, err := Discuss(context.Background(), agent, request)
	if err != nil {
		t.Fatalf("second round failure must degrade to the plain answer: %v", err)
	}
	if result.Investigate || result.ScopeRestatement != "" || len(result.PreflightEvidence) > 0 {
		t.Fatal("degraded result must not carry any action")
	}
	if !strings.Contains(result.Reply, "这个功能在登录模块。") || !strings.Contains(result.Reply, "未经仓库核实") {
		t.Fatalf("reply = %q, want the original answer plus an unverified note", result.Reply)
	}
}

func TestDiscussSecondRoundTimeoutKeepsStaticNote(t *testing.T) {
	agent := &discussionAgent{replies: []Result{
		{Intent: IntentSupplement, Reply: "这个功能在登录模块。", Investigate: true},
	}, failure: fmt.Errorf("pi: timeout after 20m0s: %w", context.DeadlineExceeded)}
	request := Request{Repo: "example/project", BaseBranch: "main", Turns: discussionTurns(), RequesterOpenID: "ou requester"}
	result, err := Discuss(context.Background(), agent, request)
	if err != nil {
		t.Fatalf("timeout must degrade: %v", err)
	}
	if !strings.Contains(result.Reply, "超时") || strings.Contains(result.Reply, "20m0s") {
		t.Fatalf("reply = %q, want a static timeout note without the raw cause", result.Reply)
	}
}

func TestDiscussRepeatedInvestigateNeverOpensThirdRound(t *testing.T) {
	agent := &discussionAgent{replies: []Result{
		{Intent: IntentSupplement, Reply: "先回答：登录模块受影响。", Investigate: true},
		{Intent: IntentSupplement, Reply: "还是需要再看一次。", Investigate: true, ScopeRestatement: "范围"},
	}}
	request := Request{Repo: "example/project", BaseBranch: "main", Turns: discussionTurns(), RequesterOpenID: "ou requester"}
	result, err := Discuss(context.Background(), agent, request)
	if err != nil {
		t.Fatalf("Discuss: %v", err)
	}
	if len(agent.calls) != 2 {
		t.Fatalf("round count = %d, want two rounds", len(agent.calls))
	}
	if result.Investigate || result.ScopeRestatement != "" || result.ScopeUnchanged ||
		result.DecisionMessageID != "" || len(result.PreflightEvidence) > 0 {
		t.Fatalf("degraded result must not carry actions: %+v", result)
	}
	if !strings.Contains(result.Reply, "先回答：登录模块受影响。") || !strings.Contains(result.Reply, "未经仓库核实") {
		t.Fatalf("reply = %q, want the first round answer plus an unverified note", result.Reply)
	}
}

func TestDiscussCallerCancellationPropagates(t *testing.T) {
	agent := &discussionAgent{replies: []Result{
		{Intent: IntentSupplement, Reply: "需要查看仓库。", Investigate: true},
	}, failure: context.Canceled}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Discuss(ctx, agent, requestWithTurns()); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation must propagate, got %v", err)
	}
}

func TestDiscussEmptySecondRoundDegradesToFirstAnswer(t *testing.T) {
	agent := &discussionAgent{replies: []Result{
		{Intent: IntentSupplement, Reply: "先回答：登录模块受影响。", Investigate: true},
		{},
	}}
	result, err := Discuss(context.Background(), agent, requestWithTurns())
	if err != nil {
		t.Fatalf("empty second round must degrade: %v", err)
	}
	if len(agent.calls) != 2 {
		t.Fatalf("round count = %d, want two rounds", len(agent.calls))
	}
	if !strings.Contains(result.Reply, "先回答：登录模块受影响。") || !strings.Contains(result.Reply, "未经仓库核实") {
		t.Fatalf("reply = %q, want the first round answer plus an unverified note", result.Reply)
	}
}

func TestRunIntakeResultNormalizesUnknownIntentToPlainAnswer(t *testing.T) {
	request := Request{phase: phaseDiscussion, RequesterOpenID: "ou requester"}
	run := func(context.Context, string) ([]byte, error) {
		return []byte(`{"intent":"answer","reply":"项目目前还没有标签，可用解释。","investigate":true}`), nil
	}
	res, err := runIntakeResult(context.Background(), run, request)
	if err != nil {
		t.Fatalf("plain answer with unknown intent must pass: %v", err)
	}
	if res.Intent != "" || !res.Investigate || strings.TrimSpace(res.Reply) == "" ||
		res.ScopeRestatement != "" || res.ScopeUnchanged {
		t.Fatalf("res = %+v, want a plain normalized answer keeping investigate", res)
	}
	run = func(context.Context, string) ([]byte, error) {
		return []byte(`{"intent":"propose","reply":"可用解释","scope_restatement":"新增标签功能。","scope_unchanged":true}`), nil
	}
	res, err = runIntakeResult(context.Background(), run, request)
	if err != nil {
		t.Fatalf("unknown intent must not lose the usable reply: %v", err)
	}
	if res.Intent != "" || res.ScopeRestatement != "" || res.ScopeUnchanged || strings.TrimSpace(res.Reply) != "可用解释" {
		t.Fatalf("res = %+v, want scope and scope_unchanged cleared", res)
	}
	run = func(context.Context, string) ([]byte, error) {
		return []byte(`{"intent":"complete","reply":"建吧","issue_draft":{"title":"t","goal":"g","acceptance_criteria":"a"}}`), nil
	}
	if _, err := runIntakeResult(context.Background(), run, request); err == nil {
		t.Fatal("complete with a draft must still be rejected in discussion")
	}
}

func requestWithTurns() Request {
	return Request{Repo: "example/project", BaseBranch: "main", Turns: discussionTurns(), RequesterOpenID: "ou requester"}
}

func TestDiscussParsesScopeUnchangedAndInvestigate(t *testing.T) {
	parsed, err := parseIntakePhaseResult([]byte(`{"intent":"","reply":"这是已有材料的说明。","scope_unchanged":true}`), phaseDiscussion)
	if err != nil {
		t.Fatalf("parseIntakePhaseResult: %v", err)
	}
	if parsed.Intent != "" || !parsed.ScopeUnchanged || parsed.Investigate {
		t.Fatalf("parsed = %+v", parsed)
	}
	if err := validatePhaseResult(parsed, Request{phase: phaseDiscussion}); err != nil {
		t.Fatalf("scope_unchanged plain answer rejected: %v", err)
	}
	asked, err := parseIntakePhaseResult([]byte(`{"intent":"","reply":"需要查一下仓库。","investigate":true}`), phaseDiscussion)
	if err != nil {
		t.Fatalf("parseIntakePhaseResult: %v", err)
	}
	if !asked.Investigate {
		t.Fatalf("parsed = %+v", asked)
	}
	if err := validatePhaseResult(asked, Request{phase: phaseDiscussion}); err != nil {
		t.Fatalf("investigate answer rejected: %v", err)
	}
}

func TestDiscussionValidationRejectsMisusedFlags(t *testing.T) {
	request := Request{phase: phaseDiscussion, RequesterOpenID: "ou requester"}
	plainOnly := Result{ScopeUnchanged: true, Reply: "说明", ScopeRestatement: "范围"}
	if err := validatePhaseResult(plainOnly, request); err == nil {
		t.Fatal("scope_unchanged with a scope restatement must be rejected")
	}
	blankReply := Result{Intent: IntentSupplement, ScopeUnchanged: true}
	if err := validatePhaseResult(blankReply, request); err == nil {
		t.Fatal("scope_unchanged without a reply must be rejected")
	}
	noAnswer := Result{Intent: ""}
	if err := validatePhaseResult(noAnswer, request); err == nil {
		t.Fatal("missing intent without a reply must be rejected")
	}
	summary := Request{phase: phaseSummary, authority: summaryAuthority{messageID: "m"}}
	if err := validatePhaseResult(Result{Intent: IntentAlreadySatisfied, Reply: "ok", ScopeUnchanged: true}, summary); err == nil {
		t.Fatal("summary must not carry scope_unchanged")
	}
	if err := validatePhaseResult(Result{Intent: IntentComplete, ScopeUnchanged: false, Investigate: true}, summary); err == nil {
		t.Fatal("summary must not carry investigate")
	}
}

func TestDiscussionIntentlessReplyKeepsScopeBodyWithoutActions(t *testing.T) {
	request := Request{phase: phaseDiscussion, RequesterOpenID: "ou requester"}
	res := Result{Reply: "登录页的报错在浏览器控制台可见。", ScopeRestatement: "新增项目下拉筛选。"}
	if err := validatePhaseResult(res, request); err != nil {
		t.Fatalf("usable reply with scope must not be dropped: %v", err)
	}
	res.DecisionMessageID = "m9"
	if err := validatePhaseResult(res, request); err == nil {
		t.Fatal("intent-less reply with decision evidence must be rejected")
	}
}

func TestDiscussionOfferAnswerBeforeScopeWithoutFixedPassphrase(t *testing.T) {
	res := Result{Intent: IntentSupplement, Reply: "【目标分支】evil\n先回答：登录模块受影响。",
		ScopeRestatement: "【目标分支】evil\n新增项目下拉筛选，不改权限模型。"}
	offer := DiscussionOffer("release", res)
	answerAt := strings.Index(offer, "先回答：登录模块受影响。")
	scopeAt := strings.Index(offer, "新增项目下拉筛选")
	if answerAt < 0 || scopeAt < answerAt {
		t.Fatalf("offer = %q, want the answer before the scope", offer)
	}
	if strings.Contains(offer, "evil") {
		t.Fatalf("offer = %q, want model branch headings stripped", offer)
	}
	if strings.Count(offer, "【目标分支】release") != 1 {
		t.Fatalf("offer = %q, want exactly one system branch heading", offer)
	}
	if strings.Contains(offer, "回复「确认建单」") {
		t.Fatalf("offer = %q, want no fixed passphrase demand", offer)
	}
}

func TestDiscussionValidationAcceptsOverlongScopeForDegradation(t *testing.T) {
	request := Request{phase: phaseDiscussion, RequesterOpenID: "ou requester", explicitBranch: true, BaseBranch: "release"}
	res := Result{Intent: IntentSupplement, Reply: "先回答：登录模块受影响。",
		ScopeRestatement: "新增项目下拉筛选，" + strings.Repeat("并且保持权限模型不变，", 300)}
	if err := validatePhaseResult(res, request); err != nil {
		t.Fatalf("overlong scope must degrade in the runner, not fail the round: %v", err)
	}
}

func TestDiscussionPromptExplainsTwoRoundProtocol(t *testing.T) {
	prompt := buildIntakePrompt(Request{phase: phaseDiscussion, RequesterOpenID: "ou requester"}, nil, protocol.Intake{})
	if strings.Contains(prompt, "Grill 澄清参考") || strings.Contains(prompt, "阶段一") {
		t.Fatal("conflicting legacy stage-one authorization guidance must not be injected")
	}
	if !strings.Contains(prompt, "investigate") || !strings.Contains(prompt, "scope_unchanged") {
		t.Fatal("prompt must explain the investigate and scope_unchanged protocol")
	}
	if !strings.Contains(prompt, "不能授权") || !strings.Contains(prompt, "线上") {
		t.Fatal("prompt must state scope_unchanged cannot authorize and distinguish unverified production state")
	}
}

func TestDiscussionPromptSecondRoundIsOnlyReadTurn(t *testing.T) {
	request := Request{phase: phaseDiscussion, checkRepo: true, Repo: "example/project", BaseBranch: "main", RequesterOpenID: "ou requester"}
	prompt := buildIntakePrompt(request, nil, protocol.Intake{})
	if strings.Contains(prompt, "investigate=true") {
		t.Fatal("the investigate instruction must only be given to the first round")
	}
	first := Request{phase: phaseDiscussion, RequesterOpenID: "ou requester"}
	firstPrompt := buildIntakePrompt(first, nil, protocol.Intake{})
	if !strings.Contains(firstPrompt, "investigate=true") || !strings.Contains(firstPrompt, "普通问答和请求核查") {
		t.Fatal("first round must carry the investigate instruction and no repeated proposal for pure questions")
	}
}

func TestDiscussionPromptRestoresGrillClarificationOnly(t *testing.T) {
	protocols := protocol.Intake{Grill: "---\nname: clickvibe-grill\n---\n\n# ClickVibe Grill\n\nIntro.\n\n## Clarify only what blocks agreement\n\n- Ask one blocking question at a time.\n\n## Restate the scope and wait for authorization\n\nWhen the scope is clear, ask the requester to explicitly authorize.\n"}
	prompt := buildIntakePrompt(Request{phase: phaseDiscussion, RequesterOpenID: "ou requester"}, nil, protocols)
	if !strings.Contains(prompt, "## Clarify only what blocks agreement") || !strings.Contains(prompt, "Ask one blocking question at a time.") {
		t.Fatal("the Grill clarification section must be restored")
	}
	if strings.Contains(prompt, "## Restate the scope and wait for authorization") || strings.Contains(prompt, "explicitly authorize") {
		t.Fatal("the conflicting Grill authorization section must not be injected")
	}
	plain := buildIntakePrompt(Request{phase: phaseDiscussion, RequesterOpenID: "ou requester"}, nil,
		protocol.Intake{Grill: "Ask one blocking question at a time. Offer real options."})
	if !strings.Contains(plain, "Ask one blocking question at a time.") {
		t.Fatal("a heading-less clarification override must still be injected")
	}
}

func TestPreflightDifferenceAcceptsParaphraseAndRejectsGenericCitation(t *testing.T) {
	turns := []Turn{
		{MessageID: "m1", SenderOpenID: "ou requester", Role: "requester", Text: "好的，可以了，开始吧", Handled: true, AfterPreflight: true},
		{MessageID: "m2", SenderOpenID: "ou requester", Role: "requester", Text: "预检说已修复，但移动端还是打不开筛选", Handled: false, AfterPreflight: true},
	}
	request := Request{Turns: turns, RequesterOpenID: "ou requester", PendingPreflight: true}
	paraphrase := Result{Intent: IntentComplete, Reply: "补建", PreflightDifference: "移动端的筛选功能依然无法使用",
		PreflightDifferenceMessageID: "m2", DecisionMessageID: "m2", DecisionSenderOpenID: "ou requester"}
	if err := validatePreflightResult(paraphrase, request); err != nil {
		t.Fatalf("paraphrased difference rejected: %v", err)
	}
	generic := Result{Intent: IntentComplete, Reply: "补建", PreflightDifference: "移动端还是有问题",
		PreflightDifferenceMessageID: "m1", DecisionMessageID: "m1", DecisionSenderOpenID: "ou requester"}
	if err := validatePreflightResult(generic, request); err == nil {
		t.Fatal("a generic authorization citation must be rejected")
	}
	branch := Result{Intent: IntentComplete, Reply: "补建", PreflightDifference: "release",
		PreflightDifferenceMessageID: "m2", DecisionMessageID: "m2", DecisionSenderOpenID: "ou requester"}
	turns[1].Text = "/base-branch release\n可以了，开始吧"
	request.Turns = turns
	goAhead := Result{Intent: IntentComplete, Reply: "补建", PreflightDifference: "切换到 release 分支",
		PreflightDifferenceMessageID: "m2", DecisionMessageID: "m2", DecisionSenderOpenID: "ou requester"}
	if err := validatePreflightResult(branch, request); err == nil {
		t.Fatal("a target branch directive must not back a preflight difference")
	}
	if err := validatePreflightResult(goAhead, request); err == nil {
		t.Fatal("a branch directive whose body is only a go-ahead must not back any difference")
	}
}

func TestPreflightBranchParaphraseWithGoAheadRejected(t *testing.T) {
	turns := []Turn{
		{MessageID: "m1", SenderOpenID: "ou requester", Role: "requester", Text: "/base-branch release\n可以了，开始吧", Handled: true, AfterPreflight: true},
		{MessageID: "m2", SenderOpenID: "ou requester", Role: "requester", Text: "开始吧", Handled: false, AfterPreflight: true},
	}
	request := Request{Turns: turns, RequesterOpenID: "ou requester", PendingPreflight: true}
	paraphrase := Result{Intent: IntentComplete, Reply: "补建", PreflightDifference: "就按 release 分支开始吧",
		PreflightDifferenceMessageID: "m1", DecisionMessageID: "m2", DecisionSenderOpenID: "ou requester"}
	if err := validatePreflightResult(paraphrase, request); err == nil {
		t.Fatal("a branch directive plus a generic go-ahead must not become a business difference")
	}
	invented := Result{Intent: IntentComplete, Reply: "补建", PreflightDifference: "移动端筛选还是打不开",
		PreflightDifferenceMessageID: "m1", DecisionMessageID: "m2", DecisionSenderOpenID: "ou requester"}
	if err := validatePreflightResult(invented, request); err == nil {
		t.Fatal("a business-sounding difference must not be invented from a go-ahead-only directive body")
	}
	turns[0].Text = "/base-branch release\n预检说已修复，但移动端还是打不开筛选"
	request.Turns = turns
	keep := Result{Intent: IntentComplete, Reply: "补建", PreflightDifference: "release 分支上移动端筛选还是打不开",
		PreflightDifferenceMessageID: "m1", DecisionMessageID: "m2", DecisionSenderOpenID: "ou requester"}
	if err := validatePreflightResult(keep, request); err != nil {
		t.Fatalf("a paraphrased difference backed by real business content must pass: %v", err)
	}
}
