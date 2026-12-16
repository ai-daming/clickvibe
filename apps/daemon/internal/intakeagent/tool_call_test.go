package intakeagent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent/protocol"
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
	a = &discussionAgent{replies: []Result{{SearchIssues: true}, {Reply: "参见 #8"}}}
	result, err := Discuss(t.Context(), a, req)
	if err != nil || reads != 1 || len(a.calls) != 2 || result.Reply != "参见 #8" || a.calls[1].checkRepo || a.calls[1].LoadOpenIssues != nil || !strings.Contains(buildIntakePrompt(a.calls[1], nil, protocol.Intake{}), "#8 候选") {
		t.Fatal(result, err, reads)
	}
	req.LoadOpenIssues = func(context.Context) ([]IssueRef, error) { return nil, errors.New("issue lookup: timeout") }
	a = &discussionAgent{replies: []Result{{SearchIssues: true}}}
	if _, err = Discuss(t.Context(), a, req); err == nil || !strings.Contains(err.Error(), "issue lookup") {
		t.Fatal(err)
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
