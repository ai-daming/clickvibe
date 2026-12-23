package protocol

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestItemApprovalJSONCompatibility(t *testing.T) {
	const legacyJSON = `{"project":"clickvibe","issue":{"id":"668"},"status":"approval","pr":{"url":"https://example.com/pull/656"}}`
	var item Item
	if err := json.Unmarshal([]byte(legacyJSON), &item); err != nil {
		t.Fatal(err)
	}
	if item.Approval != nil || item.Status != "approval" || item.PR.URL != "https://example.com/pull/656" {
		t.Fatalf("legacy item decoded as %+v", item)
	}
	legacyFields := marshalItemFields(t, item)
	if _, exists := legacyFields["approval"]; exists {
		t.Fatalf("unset approval encoded as %s", legacyFields["approval"])
	}

	item.Approval = &ApprovalContext{
		Reason:           "候选命中受保护路径",
		ProtectedPaths:   []string{"AGENTS.md", ".github/workflows/ci.yml"},
		ReapprovalReason: "受保护路径的改动与原批准范围不同",
		Source:           "合并队列重验",
		Stats:            &ApprovalStats{Files: 2, Additions: 7, Deletions: 3},
		DeliverySummary:  "更新交付规则",
		ReviewSummary:    "独立审查通过，已核对规则和工作流",
		CIStatus:         "passed",
	}
	wantApprovalJSON := `{
		"reason":"候选命中受保护路径",
		"protected_paths":["AGENTS.md",".github/workflows/ci.yml"],
		"reapproval_reason":"受保护路径的改动与原批准范围不同",
		"source":"合并队列重验",
		"stats":{"files":2,"additions":7,"deletions":3},
		"delivery_summary":"更新交付规则",
		"review_summary":"独立审查通过，已核对规则和工作流",
		"ci_status":"passed"
	}`
	itemFields := marshalItemFields(t, item)
	var gotApproval, wantApproval map[string]any
	if err := json.Unmarshal(itemFields["approval"], &gotApproval); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(wantApprovalJSON), &wantApproval); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotApproval, wantApproval) {
		t.Fatalf("approval JSON = %s, want %s", itemFields["approval"], wantApprovalJSON)
	}
	var decoded Item
	if err := json.Unmarshal(marshalApprovalTestJSON(t, item), &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, item) {
		t.Fatalf("item changed after round trip: %+v", decoded)
	}

	// Readers with the old item shape still see the status and existing PR link.
	var oldReader struct {
		Status string `json:"status"`
		PR     PR     `json:"pr"`
	}
	if err := json.Unmarshal(marshalApprovalTestJSON(t, item), &oldReader); err != nil {
		t.Fatal(err)
	}
	if oldReader.Status != item.Status || oldReader.PR != item.PR {
		t.Fatalf("old reader decoded %+v", oldReader)
	}
}

func TestItemApprovalJSONMissingAndZeroStats(t *testing.T) {
	for _, test := range []struct {
		name     string
		stats    *ApprovalStats
		wantJSON string
	}{
		{name: "unavailable"},
		{name: "zero", stats: &ApprovalStats{}, wantJSON: `{"files":0,"additions":0,"deletions":0}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			item := Item{Status: "approval", Approval: &ApprovalContext{
				Reason: "项目要求人工审批",
				Stats:  test.stats,
			}}
			fields := marshalItemFields(t, item)
			var approvalFields map[string]json.RawMessage
			if err := json.Unmarshal(fields["approval"], &approvalFields); err != nil {
				t.Fatal(err)
			}
			if got := string(approvalFields["stats"]); got != test.wantJSON {
				t.Fatalf("stats JSON = %q, want %q", got, test.wantJSON)
			}
			var decoded Item
			if err := json.Unmarshal(marshalApprovalTestJSON(t, item), &decoded); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded.Approval, item.Approval) {
				t.Fatalf("approval changed after round trip: %+v", decoded.Approval)
			}
		})
	}
}

func marshalItemFields(t *testing.T, item Item) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(marshalApprovalTestJSON(t, item), &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func marshalApprovalTestJSON(t *testing.T, item Item) []byte {
	t.Helper()
	data, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
