package intakeagent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent/protocol"
)

func summaryTestRequest() Request {
	return Request{
		RequesterOpenID: "u1",
		PendingQuestion: "是否与已有单重复？",
		phase:           phaseSummary,
		checkRepo:       true,
		Turns:           []Turn{{MessageID: "m1", SenderOpenID: "u1", Role: RoleUser, Text: "请修复登录超时"}},
		authority:       summaryAuthority{messageID: "m1", choice: DupChoiceNew, issueNumber: 0},
	}
}

func summaryCompleteJSON(decisionID string) string {
	return `{"intent":"complete","reply":"好的","decision_message_id":"` + decisionID + `","decision_sender_open_id":"u1",` +
		`"issue_draft":{"title":"修复登录超时","goal":"用户能正常登录","problem_evidence":"登录后 30 秒掉线","non_goals":"无","acceptance_criteria":"- 登录后保持会话超过 10 分钟","dependencies":[]},` +
		`"duplicate_choice":"new","duplicate_issue":0}`
}

func TestRunSummaryResultFenceCarrierAccepted(t *testing.T) {
	calls := 0
	invoke := func(ctx context.Context, hint string) ([]byte, error) {
		calls++
		if hint != "" {
			t.Fatalf("unexpected repair hint: %q", hint)
		}
		out := "说明文字\n```clickvibe-result\n" + summaryCompleteJSON("m1") + "\n```\n结尾文字"
		return []byte(out), nil
	}
	res, err := runSummaryResult(context.Background(), invoke, summaryTestRequest())
	if err != nil {
		t.Fatalf("runSummaryResult: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	if res.Intent != IntentComplete || res.Draft == nil || res.Draft.Title != "修复登录超时" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestRunSummaryResultPlainAndJSONFenceStillAccepted(t *testing.T) {
	for name, out := range map[string]string{
		"plain":      summaryCompleteJSON("m1"),
		"json fence": "```json\n" + summaryCompleteJSON("m1") + "\n```",
	} {
		invoke := func(ctx context.Context, hint string) ([]byte, error) { return []byte(out), nil }
		res, err := runSummaryResult(context.Background(), invoke, summaryTestRequest())
		if err != nil {
			t.Fatalf("%s: runSummaryResult: %v", name, err)
		}
		if res.Intent != IntentComplete {
			t.Fatalf("%s: intent = %q", name, res.Intent)
		}
	}
}

func TestRunSummaryResultRepairableMissingFieldRetriedOnce(t *testing.T) {
	calls := 0
	var gotHint string
	invoke := func(ctx context.Context, hint string) ([]byte, error) {
		calls++
		gotHint = hint
		if calls == 1 {
			out := "```clickvibe-result\n" + strings.Replace(summaryCompleteJSON("m1"), `"decision_message_id":"m1",`, "", 1) + "\n```"
			return []byte(out), nil
		}
		return []byte(summaryCompleteJSON("m1")), nil
	}
	res, err := runSummaryResult(context.Background(), invoke, summaryTestRequest())
	if err != nil {
		t.Fatalf("runSummaryResult: %v", err)
	}
	if calls != 2 || gotHint == "" {
		t.Fatalf("calls = %d, hint = %q; want one repair with hint", calls, gotHint)
	}
	if res.Intent != IntentComplete {
		t.Fatalf("intent = %q", res.Intent)
	}
}

func TestRunSummaryResultRepairFailsStops(t *testing.T) {
	calls := 0
	invoke := func(ctx context.Context, hint string) ([]byte, error) {
		calls++
		out := "```clickvibe-result\n" + strings.Replace(summaryCompleteJSON("m1"), `"decision_message_id":"m1",`, "", 1) + "\n```"
		return []byte(out), nil
	}
	if _, err := runSummaryResult(context.Background(), invoke, summaryTestRequest()); err == nil {
		t.Fatal("expected error after failed repair")
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestRunSummaryResultDecisionConflictNotRepaired(t *testing.T) {
	calls := 0
	invoke := func(ctx context.Context, hint string) ([]byte, error) {
		calls++
		return []byte(summaryCompleteJSON("m2")), nil
	}
	if _, err := runSummaryResult(context.Background(), invoke, summaryTestRequest()); err == nil {
		t.Fatal("expected conflict error")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (no repair on authority conflict)", calls)
	}
}

func TestRunSummaryResultDuplicateConflictNotRepaired(t *testing.T) {
	calls := 0
	invoke := func(ctx context.Context, hint string) ([]byte, error) {
		calls++
		out := strings.Replace(summaryCompleteJSON("m1"), `"duplicate_choice":"new"`, `"duplicate_choice":"reuse"`, 1)
		out = strings.Replace(out, `"duplicate_issue":0`, `"duplicate_issue":7`, 1)
		return []byte(out), nil
	}
	if _, err := runSummaryResult(context.Background(), invoke, summaryTestRequest()); err == nil {
		t.Fatal("expected duplicate conflict error")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}

func TestRunSummaryResultMissingDuplicateFieldsRepairable(t *testing.T) {
	calls := 0
	req := summaryTestRequest()
	req.authority = summaryAuthority{messageID: "m1", choice: DupChoiceReuse, issueNumber: 7}
	invoke := func(ctx context.Context, hint string) ([]byte, error) {
		calls++
		if calls == 1 {
			out := strings.Replace(summaryCompleteJSON("m1"), `,"duplicate_choice":"new","duplicate_issue":0`, "", 1)
			return []byte(out), nil
		}
		reuse := strings.Replace(summaryCompleteJSON("m1"), `"duplicate_choice":"new"`, `"duplicate_choice":"reuse"`, 1)
		reuse = strings.Replace(reuse, `"duplicate_issue":0`, `"duplicate_issue":7`, 1)
		return []byte(reuse), nil
	}
	if _, err := runSummaryResult(context.Background(), invoke, req); err != nil {
		t.Fatalf("runSummaryResult: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestRunSummaryResultTransportErrorNotRepaired(t *testing.T) {
	calls := 0
	invoke := func(ctx context.Context, hint string) ([]byte, error) {
		calls++
		return nil, errors.New("boom")
	}
	if _, err := runSummaryResult(context.Background(), invoke, summaryTestRequest()); err == nil {
		t.Fatal("expected transport error")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}

func TestRunSummaryResultCancelledContextNotRepaired(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	invoke := func(ctx context.Context, hint string) ([]byte, error) {
		calls++
		return nil, ctx.Err()
	}
	if _, err := runSummaryResult(ctx, invoke, summaryTestRequest()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}

func TestRunSummaryResultRepairUsesFreshContext(t *testing.T) {
	invoke := func(ctx context.Context, hint string) ([]byte, error) {
		if hint != "" {
			if err := ctx.Err(); err != nil {
				t.Fatalf("repair context cancelled: %v", err)
			}
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("repair context has no timeout")
			}
			return []byte(summaryCompleteJSON("m1")), nil
		}
		return []byte("not json at all"), nil
	}
	if _, err := runSummaryResult(context.Background(), invoke, summaryTestRequest()); err != nil {
		t.Fatalf("runSummaryResult: %v", err)
	}
}

func TestParseSummaryResultRejectsAmbiguity(t *testing.T) {
	good := summaryCompleteJSON("m1")
	cases := map[string]string{
		"two carriers":     "```clickvibe-result\n{}\n```\n```clickvibe-result\n" + good + "\n```",
		"unterminated":     "```clickvibe-result\n" + good,
		"bad json in fix":  "说明\n```clickvibe-result\nnot json\n```",
		"invalid utf8":     "```clickvibe-result\n" + good + "\n```\n\xff\xfe",
		"two json objects": "```clickvibe-result\n{}\n" + good + "\n```",
	}
	for name, out := range cases {
		if _, err := parseSummaryResult([]byte(out)); err == nil {
			t.Fatalf("%s: expected rejection", name)
		}
	}
}

func TestParseSummaryResultUnknownFieldRejected(t *testing.T) {
	out := "```clickvibe-result\n{\"intent\":\"complete\",\"mystery\":1}\n```"
	if _, err := parseSummaryResult([]byte(out)); err == nil {
		t.Fatal("expected unknown-field rejection")
	}
}

func TestSummaryValidateRepairableClassification(t *testing.T) {
	req := summaryTestRequest()
	repairableOut := strings.Replace(summaryCompleteJSON("m1"), `"decision_message_id":"m1",`, "", 1)
	var res Result
	res, err := parseSummaryResult([]byte(repairableOut))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	err = validatePhaseResult(res, req)
	if err == nil || !summaryRepairable(err) {
		t.Fatalf("missing decision id: err = %v, want repairable", err)
	}
	res, err = parseSummaryResult([]byte(summaryCompleteJSON("m2")))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	err = validatePhaseResult(res, req)
	if err == nil || summaryRepairable(err) {
		t.Fatalf("decision mismatch: err = %v, want hard", err)
	}
	res, err = parseSummaryResult([]byte(summaryCompleteJSON("m1")))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := validatePhaseResult(res, req); err != nil {
		t.Fatalf("valid result rejected: %v", err)
	}
}

func TestDiscussionPromptPresentsSummaryCarrierAndMaterials(t *testing.T) {
	req := summaryTestRequest()
	summaryPrompt := buildIntakePrompt(req, nil, protocol.Intake{})
	for _, want := range []string{
		clickvibeResultFence,
		"重读", "更正", "否决", "未读", "非目标", "直接依赖", "非必要不补问",
	} {
		if !strings.Contains(summaryPrompt, want) {
			t.Fatalf("summary prompt missing %q", want)
		}
	}
	if strings.Contains(summaryPrompt, "原文片段") {
		t.Fatal("summary prompt still requires a verbatim excerpt")
	}
	discussion := req
	discussion.phase = phaseDiscussion
	discussionPrompt := buildIntakePrompt(discussion, nil, protocol.Intake{})
	if strings.Contains(discussionPrompt, clickvibeResultFence) {
		t.Fatal("discussion prompt must not carry the summary carrier")
	}
}

func TestParseSummaryResultRejectsBadFenceLines(t *testing.T) {
	good := summaryCompleteJSON("m1")
	cases := map[string]string{
		"labeled closing fence": "```clickvibe-result\n" + good + "\n```bad",
		"extra json fence":      "```json\n{}\n```\n```clickvibe-result\n" + good + "\n```",
		"nested fence":          "```clickvibe-result\n```json\n{}\n```\n" + good + "\n```",
		"trailing fence":        "```clickvibe-result\n" + good + "\n```\n```",
	}
	for name, out := range cases {
		if _, err := parseSummaryResult([]byte(out)); err == nil {
			t.Fatalf("%s: expected rejection", name)
		}
	}
}

func TestRunSummaryResultNoRepairAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	invoke := func(ctx context.Context, hint string) ([]byte, error) {
		calls++
		cancel()
		return []byte("not json at all"), nil
	}
	if _, err := runSummaryResult(ctx, invoke, summaryTestRequest()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}

func TestRunSummaryResultWrongDuplicateWithMissingDraftNotRepaired(t *testing.T) {
	out := `{"intent":"complete","reply":"好的","decision_message_id":"m1","decision_sender_open_id":"u1","duplicate_choice":"new","duplicate_issue":0}`
	calls := 0
	req := summaryTestRequest()
	req.authority = summaryAuthority{messageID: "m1", choice: DupChoiceReuse, issueNumber: 7}
	invoke := func(ctx context.Context, hint string) ([]byte, error) {
		calls++
		return []byte(out), nil
	}
	if _, err := runSummaryResult(context.Background(), invoke, req); err == nil {
		t.Fatal("expected hard duplicate mismatch")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (no repair)", calls)
	}
}

func TestParseSummaryResultRejectsInvalidUTF8InPlainJSON(t *testing.T) {
	out := []byte("{\"intent\":\"complete\xff\",\"reply\":\"好的\"}")
	if _, err := parseSummaryResult(out); err == nil {
		t.Fatal("expected invalid UTF-8 rejection")
	}
}
