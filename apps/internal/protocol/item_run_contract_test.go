package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Item runtime contract (#677): the optional run_seconds, run_started_at
// and waiting_for fields stay fully backward compatible with records
// persisted before they existed.
func TestItemRunContract(t *testing.T) {
	t.Run("legacy record without the fields deserializes as zero", func(t *testing.T) {
		var it Item
		if err := json.Unmarshal([]byte(`{"project":"p","status":"running"}`), &it); err != nil {
			t.Fatalf("unmarshal legacy record: %v", err)
		}
		if it.RunSeconds != 0 {
			t.Fatalf("RunSeconds = %d, want 0", it.RunSeconds)
		}
		if it.RunStartedAt != nil {
			t.Fatalf("RunStartedAt = %v, want nil", it.RunStartedAt)
		}
		if it.WaitingFor != nil {
			t.Fatalf("WaitingFor = %v, want nil", it.WaitingFor)
		}
	})

	t.Run("new fields round-trip with RFC3339 start", func(t *testing.T) {
		start := time.Date(2026, 7, 14, 9, 30, 0, 0, time.UTC)
		it := Item{Project: "p", Status: "running", RunSeconds: 1470, RunStartedAt: &start}
		data, err := json.Marshal(&it)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var back Item
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if back.RunSeconds != 1470 {
			t.Fatalf("RunSeconds = %d, want 1470", back.RunSeconds)
		}
		if back.RunStartedAt == nil || !back.RunStartedAt.Equal(start) {
			t.Fatalf("RunStartedAt = %v, want %v", back.RunStartedAt, start)
		}
		if s := string(data); !strings.Contains(s, `"run_seconds":1470`) || !strings.Contains(s, `"run_started_at":"2026-07-14T09:30:00Z"`) {
			t.Fatalf("wire fields wrong: %s", s)
		}
	})

	t.Run("unset fields stay off the wire", func(t *testing.T) {
		data, err := json.Marshal(Item{Project: "p", Status: "available"})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		for _, key := range []string{"run_seconds", "run_started_at"} {
			if strings.Contains(string(data), key) {
				t.Fatalf("unset %s serialized: %s", key, data)
			}
		}
	})

	t.Run("waiting_for carries only actual dependency references", func(t *testing.T) {
		it := Item{Project: "demo", Status: "blocked", WaitingFor: []string{"demo#700"}}
		data, err := json.Marshal(&it)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if s := string(data); !strings.Contains(s, `"waiting_for":["demo#700"]`) {
			t.Fatalf("waiting_for wire form wrong: %s", s)
		}
		var back Item
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(back.WaitingFor) != 1 || back.WaitingFor[0] != "demo#700" {
			t.Fatalf("WaitingFor = %v, want [demo#700]", back.WaitingFor)
		}
		data, err = json.Marshal(Item{Project: "demo", Status: "blocked"})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(data), "waiting_for") {
			t.Fatalf("unset waiting_for serialized: %s", data)
		}
	})
}
