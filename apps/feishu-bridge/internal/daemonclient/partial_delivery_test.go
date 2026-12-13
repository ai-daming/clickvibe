package daemonclient

import (
	"encoding/json"
	"testing"
)

// TestTaskPartialDeliveryWire pins the optional partial_delivery object
// (issue #478): a present object decodes with its turn, deferred evidence
// names and remaining-work Markdown on every task surface (snapshot,
// task.updated flat and nested forms, task detail), while older daemons that
// omit the field leave the pointer nil, never an empty look-alike.
func TestTaskPartialDeliveryWire(t *testing.T) {
	const task = `"id":"task-1","state":"merged","partial_delivery":{"turn_id":12,` +
		`"deferred":["真实机构验收"],"remaining":"- [ ] 真实第二家机构全链路端到端验收\n- [ ] 礼玥实际环境核心流程回归"}`
	var snapshot Snapshot
	if err := json.Unmarshal([]byte(`{"tasks":[{`+task+`},{"id":"legacy"}],"stream_cursor":"7"}`), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Cursor != "7" || len(snapshot.Tasks) != 2 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	got := snapshot.Tasks[0]
	if got.State != "merged" || got.PartialDelivery == nil || got.PartialDelivery.TurnID != 12 ||
		len(got.PartialDelivery.Deferred) != 1 || got.PartialDelivery.Deferred[0] != "真实机构验收" ||
		got.PartialDelivery.Remaining == "" {
		t.Fatalf("partial snapshot task = %+v", got)
	}
	if snapshot.Tasks[1].PartialDelivery != nil {
		t.Fatalf("legacy snapshot task carries a partial delivery: %+v", snapshot.Tasks[1])
	}

	var update TaskUpdated
	if err := json.Unmarshal([]byte(`{`+task+`,"human_reply":{"source":"feishu"}}`), &update); err != nil {
		t.Fatal(err)
	}
	if update.PartialDelivery == nil || update.PartialDelivery.TurnID != 12 || update.HumanReply == nil {
		t.Fatalf("flat task.updated = %+v", update)
	}

	var nested TaskUpdated
	if err := json.Unmarshal([]byte(`{"task":{`+task+`},"human_reply":{"source":"feishu"}}`), &nested); err != nil {
		t.Fatal(err)
	}
	if nested.PartialDelivery == nil || nested.PartialDelivery.TurnID != 12 ||
		len(nested.PartialDelivery.Deferred) != 1 || nested.HumanReply == nil {
		t.Fatalf("nested task.updated = %+v", nested)
	}

	var detail TaskDetail
	if err := json.Unmarshal([]byte(`{`+task+`,"runs":[]}`), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.PartialDelivery == nil || detail.PartialDelivery.TurnID != 12 || detail.Runs == nil {
		t.Fatalf("task detail = %+v", detail)
	}

	// Deferred stays optional on the wire: absent and present-empty both
	// decode, and Remaining may be absent before the first delivery.
	var sparse Task
	if err := json.Unmarshal([]byte(`{"id":"task-2","state":"running","partial_delivery":{"turn_id":3,"deferred":[]}}`), &sparse); err != nil {
		t.Fatal(err)
	}
	if sparse.PartialDelivery == nil || sparse.PartialDelivery.TurnID != 3 ||
		len(sparse.PartialDelivery.Deferred) != 0 || sparse.PartialDelivery.Remaining != "" {
		t.Fatalf("sparse partial delivery = %+v", sparse)
	}
}

// TestTaskDeliveryHistoryWire pins the optional delivery_history array
// (issue #478 continued rounds): a present array decodes oldest first with
// each round's number, merged PR, remaining work, deferred evidence and
// merge instant on every task surface (snapshot, task.updated flat and
// nested forms, task detail), while older daemons that omit the field —
// and tasks without history — leave the slice nil, never an empty
// look-alike.
func TestTaskDeliveryHistoryWire(t *testing.T) {
	const record = `"round":1,"pr_number":12,"pr_url":"https://github.com/1b-coach/mr-1b/pull/12",` +
		`"remaining":"- [ ] 真实机构验收","deferred":["真实机构验收"],"merged_at":"2026-12-14T08:00:00Z"`
	const task = `"id":"task-1","state":"queued","delivery_history":[{` + record + `}]`
	var snapshot Snapshot
	if err := json.Unmarshal([]byte(`{"tasks":[{`+task+`},{"id":"legacy"}],"stream_cursor":"7"}`), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Cursor != "7" || len(snapshot.Tasks) != 2 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	got := snapshot.Tasks[0]
	if len(got.DeliveryHistory) != 1 {
		t.Fatalf("snapshot delivery history = %+v", got.DeliveryHistory)
	}
	record0 := got.DeliveryHistory[0]
	if record0.Round != 1 || record0.PRNumber != 12 ||
		record0.PRURL != "https://github.com/1b-coach/mr-1b/pull/12" ||
		record0.Remaining != "- [ ] 真实机构验收" ||
		len(record0.Deferred) != 1 || record0.Deferred[0] != "真实机构验收" ||
		record0.MergedAt.IsZero() {
		t.Fatalf("delivery record = %+v", record0)
	}
	if snapshot.Tasks[1].DeliveryHistory != nil {
		t.Fatalf("legacy snapshot task carries a delivery history: %+v", snapshot.Tasks[1])
	}

	var update TaskUpdated
	if err := json.Unmarshal([]byte(`{`+task+`,"human_reply":{"source":"feishu"}}`), &update); err != nil {
		t.Fatal(err)
	}
	if len(update.DeliveryHistory) != 1 || update.DeliveryHistory[0].Round != 1 || update.HumanReply == nil {
		t.Fatalf("flat task.updated = %+v", update)
	}

	var nested TaskUpdated
	if err := json.Unmarshal([]byte(`{"task":{`+task+`},"human_reply":{"source":"feishu"}}`), &nested); err != nil {
		t.Fatal(err)
	}
	if len(nested.DeliveryHistory) != 1 || nested.DeliveryHistory[0].PRNumber != 12 || nested.HumanReply == nil {
		t.Fatalf("nested task.updated = %+v", nested)
	}

	var detail TaskDetail
	if err := json.Unmarshal([]byte(`{`+task+`,"runs":[]}`), &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.DeliveryHistory) != 1 || detail.DeliveryHistory[0].MergedAt.IsZero() || detail.Runs == nil {
		t.Fatalf("task detail = %+v", detail)
	}

	// An older daemon (field omitted) and an explicitly empty array both
	// mean "no finished rounds".
	var older Task
	if err := json.Unmarshal([]byte(`{"id":"task-2","state":"running"}`), &older); err != nil {
		t.Fatal(err)
	}
	if older.DeliveryHistory != nil {
		t.Fatalf("older-daemon task carries a delivery history: %+v", older.DeliveryHistory)
	}
	var empty Task
	if err := json.Unmarshal([]byte(`{"id":"task-3","state":"queued","delivery_history":[]}`), &empty); err != nil {
		t.Fatal(err)
	}
	if len(empty.DeliveryHistory) != 0 {
		t.Fatalf("empty delivery history = %+v", empty.DeliveryHistory)
	}
}
