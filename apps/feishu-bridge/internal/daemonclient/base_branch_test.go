package daemonclient

import (
	"encoding/json"
	"testing"
)

func TestTaskBranchWire(t *testing.T) {
	const task = `"id":"task-1","state":"running","base_branch":"release/2.x","effective_base_branch":"stable/2.x","default_base_branch":"dev"`
	var snapshot Snapshot
	if err := json.Unmarshal([]byte(`{"tasks":[{`+task+`},{"id":"legacy"},{"id":"partial","base_branch":42,"default_base_branch":{"malformed":true}}],"stream_cursor":"7"}`), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Cursor != "7" || len(snapshot.Tasks) != 3 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if got := snapshot.Tasks[0]; got.ID != "task-1" || got.BaseBranch != "release/2.x" || got.EffectiveBaseBranch != "stable/2.x" || got.DefaultBaseBranch != "dev" {
		t.Fatalf("bound snapshot task = %+v", got)
	}
	for _, got := range snapshot.Tasks[1:] {
		if got.ID == "" || got.BaseBranch != "" || got.EffectiveBaseBranch != "" || got.DefaultBaseBranch != "" {
			t.Fatalf("legacy or malformed snapshot task = %+v", got)
		}
	}

	var update TaskUpdated
	if err := json.Unmarshal([]byte(`{`+task+`,"human_reply":{"source":"feishu"}}`), &update); err != nil {
		t.Fatal(err)
	}
	if update.EffectiveBaseBranch != "stable/2.x" || update.DefaultBaseBranch != "dev" || update.HumanReply == nil || update.HumanReply.Source != "feishu" {
		t.Fatalf("task.updated = %+v", update)
	}

	var detail TaskDetail
	if err := json.Unmarshal([]byte(`{`+task+`,"runs":[],"attention":{"kind":"ready_to_merge","external_refs":{"protected_branch":"stable/2.x"}}}`), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.BaseBranch != "release/2.x" || detail.DefaultBaseBranch != "dev" || detail.Runs == nil || detail.Attention == nil || detail.Attention.ExternalRefs["protected_branch"] != "stable/2.x" {
		t.Fatalf("task detail = %+v", detail)
	}
}

func TestTaskBranchWireNestedUpdate(t *testing.T) {
	const payload = `{"task":{"id":"nested","base_branch":"old","effective_base_branch":false,"default_base_branch":"dev"},"human_reply":{"source":"feishu"}}`
	var update TaskUpdated
	if err := json.Unmarshal([]byte(payload), &update); err != nil {
		t.Fatal(err)
	}
	if update.ID != "nested" || update.DefaultBaseBranch != "dev" || update.EffectiveBaseBranch != "" ||
		!update.HasBranchBinding() || update.HumanReply == nil || update.HumanReply.Source != "feishu" {
		t.Fatalf("nested task.updated = %+v", update)
	}
}
