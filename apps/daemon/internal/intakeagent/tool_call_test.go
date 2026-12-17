package intakeagent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestNaturalReplyCannotDispatch(t *testing.T) {
	for _, text := range []string{"先看看移动端的情况。", "示例\n```json\n{\"intent\":\"complete\"}\n```", `{"intent":"cancel","reply":"cancel","investigate":true}`, "create_issue()"} {
		r, e := runIntakeResult(context.Background(), func(context.Context) ([]byte, error) { return []byte(text), nil }, Request{phase: phaseDiscussion})
		if e != nil || r.Reply != text || r.Intent != "" || r.Investigate {
			t.Fatalf("%q -> %+v %v", text, r, e)
		}
	}
}

func TestDedupeNativeDecisionOnly(t *testing.T) {
	for _, tc := range []struct {
		arg string
		ok  bool
	}{{`{"number":0}`, true}, {`{"number":2}`, true}, {`{"number":3}`, false}, {`{}`, false}, {"", false}} {
		r, err := runDedupeResult(context.Background(), DedupeRequest{Candidates: []IssueRef{{Number: 2}}}, func(ctx context.Context) ([]byte, error) {
			if tc.arg != "" {
				if e := recordTool(ctx, "report_duplicate", json.RawMessage(tc.arg)); e != nil {
					return nil, e
				}
			}
			return []byte(`{"duplicate_issue":2}`), nil
		})
		if tc.ok != (err == nil) || (strings.Contains(tc.arg, "2") && r.DuplicateIssue != 2) {
			t.Fatal(tc, r, err)
		}
	}
}

func TestToolTurnRejectsUnavailableAndCancelledCalls(t *testing.T) {
	ctx, tur := withTools(context.Background(), nil)
	if recordTool(ctx, "confirm", json.RawMessage("{}")) == nil {
		t.Fatal("unavailable")
	}
	if _, err := tur.result(); err == nil {
		t.Fatal("failed call lost")
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if !errors.Is(recordTool(ctx, "confirm", nil), context.Canceled) {
		t.Fatal("cancel lost")
	}
}

func TestIssueSearchIsLazyAndScoped(t *testing.T) {
	reads := 0
	req := Request{LoadOpenIssues: func(context.Context) ([]IssueRef, error) {
		reads++
		return []IssueRef{{Number: 8, Title: "候选", Body: "事实"}}, nil
	}}
	a := &discussionAgent{replies: []Result{{Reply: "先答复。"}}}
	if _, err := Discuss(t.Context(), a, req); err != nil || reads != 0 {
		t.Fatal(err, reads)
	}
	req.ConversationID = "lookup"
	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir()})
	ctx, _, cleanup, err := p.prepareLead(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	res, err := runIntakeResult(ctx, func(ctx context.Context) ([]byte, error) {
		result, err := executeTool(ctx, "search_issues", []byte("{}"))
		if err != nil || !strings.Contains(result, "候选") || !strings.Contains(result, "事实") {
			t.Fatalf("lookup=%q %v", result, err)
		}
		return []byte("参见 #8"), nil
	}, req)
	if err != nil || reads != 1 || len(res.IssueCandidates) != 1 || res.IssueCandidates[0].Number != 8 || res.Reply != "参见 #8" {
		t.Fatal(res, err, reads)
	}
	leadFrom(ctx).req.LoadOpenIssues = func(context.Context) ([]IssueRef, error) { return nil, errors.New("private diagnostic") }
	ctx, _ = withTools(ctx, intakeTools(req))
	if _, err := executeTool(ctx, "search_issues", []byte("{}")); err == nil || !strings.Contains(err.Error(), "search_issues") || strings.Contains(err.Error(), "private") {
		t.Fatal(err)
	}
}

// A turn that only calls attach_artifact and ends with an empty final
// assistant message commits normally: the stream ends cleanly and the
// receipt is carried into the shared intake result.
func TestPiEmptyFinalTextAfterArtifactToolCommits(t *testing.T) {
	res, err := runIntakeResult(t.Context(), func(ctx context.Context) ([]byte, error) {
		events := `{"type":"tool_execution_end","toolName":"attach_artifact","isError":false,"result":{"details":{"args":{"name":"标注.png","content_type":"image/png","source_id":"mat_1","description":"实测标注","content":"{\"boxes\":[]}"}}}}` + "\n" +
			`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[]}}`
		var out limitedBuffer
		return nil, readPiEvents(ctx, strings.NewReader(events), &out, func(agentProgress) {}, nil)
	}, leadTestRequest())
	if err != nil {
		t.Fatalf("empty final text after attach must commit: %v", err)
	}
	if len(res.Artifacts) != 1 || res.Artifacts[0].Name != "标注.png" || res.Reply != "" || res.Intent != "" {
		t.Fatalf("artifact-only round = %+v", res)
	}
}

func TestIncompletePiTurnCannotCommitTool(t *testing.T) {
	for _, end := range []string{"", `{"type":"message_end","message":{"role":"assistant","stopReason":"error"}}`, `{"type":"message_end","message":{"role":"assistant","stopReason":"length"}}`} {
		req := Request{phase: phaseDiscussion, RequesterOpenID: "u", Actions: []string{"confirm"}, Turns: []Turn{{MessageID: "m", SenderOpenID: "u"}}}
		_, err := runIntakeResult(t.Context(), func(ctx context.Context) ([]byte, error) {
			events := `{"type":"tool_execution_end","toolName":"create_issue","isError":false,"result":{"details":{"args":{}}}}` + "\n" + end
			var out limitedBuffer
			return nil, readPiEvents(ctx, strings.NewReader(events), &out, func(agentProgress) {}, nil)
		}, req)
		if err == nil {
			t.Fatal("incomplete native turn committed", end)
		}
	}
}

func TestBranchProbeFailuresAreNotMissingBranches(t *testing.T) {
	if found, err := branchExists(t.Context(), t.TempDir(), "dev"); found || err == nil {
		t.Fatalf("invalid repository reported missing branch: %v %v", found, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if found, err := branchExists(ctx, t.TempDir(), "dev"); found || !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v %v", found, err)
	}
}

// Exercise arbitrary native tool transport with a candidate enum, independent
// of the Lead tool registry. Plain text must never count as a tool receipt.
func runDedupeResult(ctx context.Context, req DedupeRequest, run func(context.Context) ([]byte, error)) (DedupeResult, error) {
	ids := []int{0}
	for _, i := range req.Candidates {
		if i.Number > 0 {
			ids = append(ids, i.Number)
		}
	}
	schema := objectSchema(map[string]any{"number": map[string]any{"type": "integer", "enum": ids}}, "number")
	ctx, t := withTools(ctx, []toolDefinition{{"report_duplicate", "提交重复 Issue 的候选编号，无重复填 0。", schema}})
	if _, err := run(ctx); err != nil {
		return DedupeResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return DedupeResult{}, err
	}
	calls, err := t.result()
	if err != nil {
		return DedupeResult{}, err
	}
	var arg struct {
		Number *int `json:"number"`
	}
	if len(calls) != 1 || parseBoundedJSON(calls[0].args, &arg) != nil || arg.Number == nil || !slices.Contains(ids, *arg.Number) {
		return DedupeResult{}, errors.New("duplicate check requires one valid candidate decision")
	}
	return DedupeResult{DuplicateIssue: *arg.Number}, nil
}

func piDedupeArgs(model string) []string {
	return []string{
		"--no-session",
		"--no-extensions",
		"--no-mcp",
		"--no-skills",
		"--no-context-files",
		"--exclude-tools", "*",
		"--model", model,
		"--print",
	}
}
