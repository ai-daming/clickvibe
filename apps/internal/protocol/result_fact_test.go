package protocol

import (
	"encoding/json"
	"testing"
)

func TestItemResultFactWire(t *testing.T) {
	const historical = `{"status":"needs_input","detail":"Older explanation","proposal":{"id":"proposal-1"}}`
	var legacy Item
	if err := json.Unmarshal([]byte(historical), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Result != nil || legacy.Status != "needs_input" || legacy.Detail != "Older explanation" || legacy.Proposal == nil || legacy.Proposal.ID != "proposal-1" {
		t.Fatalf("historical item changed: %+v", legacy)
	}

	const question = "Which environment should we use?"
	for _, tc := range []struct {
		name, status, questionID string
		fact                     *ResultFact
		wire                     string
	}{
		{"historical", "needs_input", "", nil, ""},
		{"unclassified", "needs_input", "", &ResultFact{Detail: "Known explanation"}, `{"detail":"Known explanation"}`},
		{"input without known question", "needs_input", "", &ResultFact{Kind: ResultNeedsInput}, `{"kind":"needs_input"}`},
		{"running question", "running", "ask-1", &ResultFact{Kind: ResultNeedsInput, Question: question, WaitID: "ask-1"},
			`{"kind":"needs_input","question":"Which environment should we use?","wait_id":"ask-1"}`},
		{"replacement with identical text", "running", "ask-2", &ResultFact{Kind: ResultNeedsInput, Question: question, WaitID: "ask-2"},
			`{"kind":"needs_input","question":"Which environment should we use?","wait_id":"ask-2"}`},
		{"stopped question", "needs_input", "", &ResultFact{Kind: ResultNeedsInput, Question: question, WaitID: "hold-1"},
			`{"kind":"needs_input","question":"Which environment should we use?","wait_id":"hold-1"}`},
		{"failure", "needs_input", "", &ResultFact{Kind: ResultFailed, Detail: "Hosted checks: timeout", WaitID: "hold-2"},
			`{"kind":"failed","detail":"Hosted checks: timeout","wait_id":"hold-2"}`},
		{"no changes", "needs_input", "", &ResultFact{Kind: ResultNoChanges, Detail: "Current behavior matches the issue."},
			`{"kind":"no_changes","detail":"Current behavior matches the issue."}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := legacy
			item.Status, item.QuestionID, item.Result = tc.status, tc.questionID, tc.fact
			data, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			// A reader predating result still receives the existing display and
			// identity fields, including an independently pending proposal.
			var wire struct {
				Status     string          `json:"status"`
				Detail     string          `json:"detail"`
				QuestionID string          `json:"question_id"`
				Proposal   *Proposal       `json:"proposal"`
				Result     json.RawMessage `json:"result"`
			}
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			if wire.Status != tc.status || wire.Detail != legacy.Detail || wire.QuestionID != tc.questionID || wire.Proposal == nil || wire.Proposal.ID != legacy.Proposal.ID {
				t.Fatalf("existing fields changed: %s", data)
			}
			if string(wire.Result) != tc.wire {
				t.Fatalf("result = %s, want %s", wire.Result, tc.wire)
			}
			var decoded Item
			if err := json.Unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			if tc.fact == nil && decoded.Result != nil || tc.fact != nil && (decoded.Result == nil || *decoded.Result != *tc.fact) {
				t.Fatalf("decoded result = %+v, want %+v", decoded.Result, tc.fact)
			}
		})
	}
}

func TestActionExpectedWaitIDWire(t *testing.T) {
	const legacyJSON = `{"project":"p","issue":"876","action":"reply","text":"Use staging","expected_status":"running","request_id":"reply-1"}`
	for _, tc := range []struct {
		name, wire, want string
	}{
		{"legacy", "", ""},
		{"no current wait", `""`, ""},
		{"current wait", `"ask-1"`, "ask-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := legacyJSON
			if tc.wire != "" {
				fixture = fixture[:len(fixture)-1] + `,"expected_wait_id":` + tc.wire + `}`
			}
			var action Action
			if err := json.Unmarshal([]byte(fixture), &action); err != nil {
				t.Fatal(err)
			}
			if tc.wire == "" && action.ExpectedWaitID != nil || tc.wire != "" && (action.ExpectedWaitID == nil || *action.ExpectedWaitID != tc.want) {
				t.Fatalf("unexpected waiting identity for %s: %v", fixture, action.ExpectedWaitID)
			}
			if action.Action != "reply" || action.ExpectedStatus != "running" || action.RequestID != "reply-1" {
				t.Fatalf("existing action fields changed: %+v", action)
			}
			data, err := json.Marshal(action)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			if got := string(fields["expected_wait_id"]); got != tc.wire {
				t.Fatalf("expected_wait_id = %s, want %s", got, tc.wire)
			}
		})
	}
}
