package server

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestStorageDetailContractLegacyEndpoint(t *testing.T) {
	t.Parallel()
	_, _, handler, _, _ := storageServer(t)
	resp := storageGet(handler, "admin", "pass")
	if resp.Code != http.StatusOK || resp.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("legacy storage GET: %d, headers %v", resp.Code, resp.Header())
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(resp.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"generated_at", "total_bytes", "total_state", "runners", "deploy", "git", "trend", "alerts", "retention"} {
		if _, present := fields[key]; !present {
			t.Errorf("legacy field missing: %s", key)
		}
	}
	for _, key := range []string{"log_budget", "history"} {
		if _, present := fields[key]; !present {
			t.Errorf("wired field missing: %s", key)
		}
	}
	for _, key := range []string{"inventory", "failures"} {
		if _, present := fields[key]; present {
			t.Errorf("unavailable field %s must be omitted", key)
		}
	}
}

func TestStorageDetailContractJSON(t *testing.T) {
	t.Parallel()
	// A measured zero survives alongside unknown and absent values. Legacy
	// reclaim content bytes are independent of physical estimates and results.
	const fixture = `{
		"generated_at":"2026-12-23T04:00:00Z",
		"total_bytes":0,"total_state":"unknown","runners":[],"deploy":null,"git":{},"trend":[],
		"alerts":[{"kind":"disk","label":"disk space","detail":"low space","scope":{"source":"server"}}],
		"inventory":{
			"at":"2026-12-23T04:00:00Z","stale":false,"truncated":true,
			"groups":[{"scope":{"source":"server","project":"demo"},"kind":"issue_archive","allocated_bytes":0,
				"growth":{"days_7":{"measured_days":7,"bytes_per_day":-32},"days_30":{"measured_days":7,"bytes_per_day":null}}}],
			"entries":[{"scope":{"source":"server","project":"demo","issue":"643"},"kind":"issue_archive",
				"retention":"permanent","reason":"unique original","logical_bytes":null,"stored_bytes":0,
				"allocated_bytes":0,"pending_supplement":0}]
		},
		"log_budget":{"limit_bytes":107374182400,"warning_pct":80,"warning_days":30,"allocated_bytes":null},
		"failures":[{"at":"2026-12-23T04:00:00Z","scope":{"source":"server","project":"demo","issue":"643"},
			"kind":"write_failed","reason":"low inodes","safe_action":"protect pending evidence","pending_supplement":2}],
		"history":{"events":[{"id":"event-1","at":"2026-12-23T04:00:00Z","scope":{"source":"server"},
			"kind":"reclaim","outcome":"failed","version":"v1.2.3","cleanup_batch":"batch-1"}],"truncated":false},
		"retention":{"at":"2026-12-23T04:00:00Z","batches":[
			{"batch":"preview-1","scope":"server","at":"2026-12-23T04:00:00Z","entries":[],"estimated_bytes":100,
			 "estimated_allocated_bytes":4096}
		],"runs":[
			{"batch":"batch-1","scope":"server","at":"2026-12-23T04:00:00Z","state":"failed","estimated_bytes":100,
			 "entries":[{"scope":"server","owner":"server","target":"copy","reason":"expired copy","estimated_bytes":100,
			             "failure":"reclaim failed","released_allocated_bytes":0}],
			 "failure":"reclaim failed","released_allocated_bytes":0}
		]}
	}`
	var view storageView
	if err := json.Unmarshal([]byte(fixture), &view); err != nil {
		t.Fatal(err)
	}
	if b := view.LogBudget; b.LimitBytes != storageLogBudgetBytes ||
		b.WarningPct != storageLogBudgetWarningPct || b.WarningDays != storageLogBudgetWarningDays {
		t.Fatalf("budget wire defaults do not match constants: %+v", b)
	}
	data, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal([]byte(fixture), &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("storage contract changed on round-trip: %s", data)
	}

	var oldBatch p.CleanupBatch
	if err := json.Unmarshal([]byte(`{"estimated_bytes":100,"released_bytes":40,"entries":[{"estimated_bytes":100,"released_bytes":40}]}`), &oldBatch); err != nil {
		t.Fatal(err)
	}
	if oldBatch.ReleasedBytes != 40 || oldBatch.EstimatedAllocatedBytes != nil || oldBatch.ReleasedAllocatedBytes != nil ||
		oldBatch.Entries[0].EstimatedAllocatedBytes != nil || oldBatch.Entries[0].ReleasedAllocatedBytes != nil {
		t.Fatalf("legacy record must retain content bytes and leave allocation unknown: %+v", oldBatch)
	}
}

func TestStorageDetailContractLocalLogSnapshot(t *testing.T) {
	t.Parallel()
	scope := serverStorageScope{}
	before, err := json.Marshal(scope)
	if err != nil {
		t.Fatal(err)
	}
	if scope.LocalLogAllocatedBytes != nil {
		t.Fatal("an unmeasured snapshot must be unknown")
	}
	scope.LocalLogAllocatedBytes = new(int64)
	after, err := json.Marshal(scope)
	if err != nil {
		t.Fatal(err)
	}
	if scope.LocalLogAllocatedBytes == nil || *scope.LocalLogAllocatedBytes != 0 || string(before) != string(after) {
		t.Fatalf("internal measured zero must not change the legacy server section: %s", after)
	}
}
