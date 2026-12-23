package protocol

// Runtime display skeleton contract (#832, first wave): the shared fields on
// Item, the team detail report, the usage query and the live snapshot stay
// backward compatible with records from before they existed, keep missing
// provably distinct from zero, and pin the start/model source vocabularies
// the list, dependency graph and team detail views share.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRuntimeFactsContract(t *testing.T) {
	t.Run("vocabulary values stay distinct and stable", func(t *testing.T) {
		if StartTeam != "team-start" || StartQueue != "queue-verification" {
			t.Fatalf("start kind vocabulary changed: %q %q", StartTeam, StartQueue)
		}
		if StartMissingUnstarted != "unstarted" || StartMissingUnproven != "unproven" || StartMissingArchive != "archive-unreadable" {
			t.Fatalf("missing start vocabulary changed: %q %q %q", StartMissingUnstarted, StartMissingUnproven, StartMissingArchive)
		}
		if ModelSourceReported != "last-reported" || ModelSourceSnapshot != "snapshot" {
			t.Fatalf("model source vocabulary changed: %q %q", ModelSourceReported, ModelSourceSnapshot)
		}
	})

	t.Run("legacy runtime report decodes with every new field absent", func(t *testing.T) {
		var r RuntimeReport
		if err := json.Unmarshal([]byte(`{"first_start":null}`), &r); err != nil {
			t.Fatalf("unmarshal legacy report: %v", err)
		}
		if r.FirstStart != nil || r.StartMissing != "" || r.Runs != nil || r.Members != nil || r.Usage != nil || r.Gaps != nil {
			t.Fatalf("legacy report gained facts: %+v", r)
		}
	})

	t.Run("first start and missing state are exclusive and off the wire when unset", func(t *testing.T) {
		start := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
		proven := RuntimeReport{FirstStart: &FirstStart{StartedAt: start, Kind: StartTeam, Session: "run-session"}}
		data, err := json.Marshal(&proven)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(data), `"started_at":"2026-07-14T14:00:00Z"`) ||
			!strings.Contains(string(data), `"kind":"team-start"`) ||
			!strings.Contains(string(data), `"session":"run-session"`) {
			t.Fatalf("first start wire wrong: %s", data)
		}
		if strings.Contains(string(data), "start_missing") {
			t.Fatalf("unset start_missing serialized: %s", data)
		}

		for _, reason := range []string{StartMissingUnstarted, StartMissingUnproven, StartMissingArchive} {
			missing := RuntimeReport{StartMissing: reason}
			data, err = json.Marshal(&missing)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if !strings.Contains(string(data), `"start_missing":"`+reason+`"`) || strings.Contains(string(data), "first_start") {
				t.Fatalf("missing state %q wire wrong: %s", reason, data)
			}
		}

		q := FirstStart{StartedAt: start, Kind: StartQueue}
		data, err = json.Marshal(&q)
		if err != nil || strings.Contains(string(data), `"session"`) {
			t.Fatalf("queue start without session must omit it: %s %v", data, err)
		}
	})

	t.Run("run and member seconds keep missing distinct from measured zero", func(t *testing.T) {
		zero, zero64 := 0, int64(0)
		r := RuntimeReport{
			Runs: []RunFacts{
				{Session: "sess", Instance: "inst", Seconds: &zero},
				{Session: "sess-2"},
			},
			Members: []MemberFacts{
				{Session: "sess", ID: "api", Seconds: &zero, Usage: &UsageSummary{
					UsageRow: UsageRow{Requests: 2, Reported: 1, Missing: 1, InputTokens: &zero64},
					Gaps:     []LogGap{{Scope: "journal:sess/api", Reason: "unread"}},
				}},
				{Session: "sess", ID: "web"},
			},
		}
		data, err := json.Marshal(&r)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(data), `"seconds":0`) || !strings.Contains(string(data), `"input_tokens":0`) {
			t.Fatalf("measured zero dropped from wire: %s", data)
		}
		if !strings.Contains(string(data), `"requests":2`) || !strings.Contains(string(data), `"missing":1`) {
			t.Fatalf("usage counts dropped: %s", data)
		}
		var back RuntimeReport
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if back.Runs[0].Seconds == nil || *back.Runs[0].Seconds != 0 {
			t.Fatalf("measured run zero became missing: %+v", back.Runs[0])
		}
		if back.Runs[1].Seconds != nil {
			t.Fatalf("absent run seconds became a value: %+v", back.Runs[1])
		}
		if back.Members[0].Seconds == nil || *back.Members[0].Seconds != 0 {
			t.Fatalf("measured member zero became missing: %+v", back.Members[0])
		}
		if back.Members[0].Usage == nil || back.Members[0].Usage.InputTokens == nil || *back.Members[0].Usage.InputTokens != 0 {
			t.Fatalf("member measured zero token dropped: %+v", back.Members[0].Usage)
		}
		if len(back.Members[0].Usage.Gaps) != 1 {
			t.Fatalf("member usage gaps lost: %+v", back.Members[0].Usage)
		}
		if back.Members[1].Seconds != nil || back.Members[1].Usage != nil {
			t.Fatalf("absent member facts became values: %+v", back.Members[1])
		}
	})

	t.Run("member usage summary reuses UsageRow unknown semantics", func(t *testing.T) {
		u := UsageSummary{UsageRow: UsageRow{Requests: 1, Missing: 1}}
		data, err := json.Marshal(&u)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(data), "input_tokens") || strings.Contains(string(data), "output_tokens") {
			t.Fatalf("unknown token sums materialized: %s", data)
		}
		var back UsageSummary
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if back.Requests != 1 || back.Reported != 0 || back.TrueZero != 0 || back.Missing != 1 || back.InputTokens != nil {
			t.Fatalf("unknown usage summary drifted: %+v", back)
		}
	})

	t.Run("latest model sources pin snapshot as the only current marker", func(t *testing.T) {
		m := LatestModel{
			Model: "glm-test", Provider: "zai", Source: ModelSourceSnapshot,
			OccurredAt: "2026-07-14T14:02:00Z", Session: "sess", Instance: "inst",
		}
		data, err := json.Marshal(&m)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(data), `"source":"snapshot"`) ||
			!strings.Contains(string(data), `"session":"sess"`) ||
			!strings.Contains(string(data), `"instance":"inst"`) {
			t.Fatalf("latest model wire wrong: %s", data)
		}
		if strings.Contains(string(data), "run_token") {
			t.Fatalf("model association must use the run marker, not a claim token: %s", data)
		}
		var back LatestModel
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if back.Source != ModelSourceSnapshot || back.Session != "sess" || back.Instance != "inst" {
			t.Fatalf("latest model association lost: %+v", back)
		}

		reported := LatestModel{Model: "glm-old", Source: ModelSourceReported}
		data, err = json.Marshal(&reported)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(data), `"source":"last-reported"`) || strings.Contains(string(data), "occurred_at") ||
			strings.Contains(string(data), "session") || strings.Contains(string(data), "instance") {
			t.Fatalf("reported model without launch association must stay unassociated: %s", data)
		}
	})

	t.Run("item optional runtime fields are additive and keep old fields", func(t *testing.T) {
		var legacy Item
		if err := json.Unmarshal([]byte(`{"project":"p","status":"running","run_seconds":120}`), &legacy); err != nil {
			t.Fatalf("unmarshal legacy item: %v", err)
		}
		if legacy.FirstStart != nil || legacy.StartMissing != "" || legacy.Usage != nil {
			t.Fatalf("legacy item gained runtime facts: %+v", legacy)
		}
		if legacy.RunSeconds != 120 || legacy.RunStartedAt != nil {
			t.Fatalf("legacy run fields changed: %+v", legacy)
		}

		start := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
		zero := int64(0)
		it := Item{
			Project: "p", Status: "running", RunSeconds: 600, RunStartedAt: &start,
			FirstStart: &FirstStart{StartedAt: start, Kind: StartTeam, Session: "sess"},
			Usage: &UsageSummary{
				UsageRow: UsageRow{Requests: 3, Reported: 2, TrueZero: 1, InputTokens: &zero},
				Gaps:     []LogGap{{Scope: "issuearchive:p#1", Reason: "unread"}},
			},
		}
		data, err := json.Marshal(&it)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(data), `"first_start":{`) || !strings.Contains(string(data), `"usage":{`) {
			t.Fatalf("item runtime fields missing: %s", data)
		}
		if strings.Contains(string(data), "start_missing") {
			t.Fatalf("unset item start_missing serialized: %s", data)
		}
		var back Item
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if back.FirstStart == nil || back.FirstStart.Kind != StartTeam || back.FirstStart.Session != "sess" {
			t.Fatalf("item first start lost: %+v", back.FirstStart)
		}
		if back.Usage == nil || back.Usage.Requests != 3 || back.Usage.TrueZero != 1 ||
			back.Usage.InputTokens == nil || *back.Usage.InputTokens != 0 || len(back.Usage.Gaps) != 1 {
			t.Fatalf("item usage summary lost: %+v", back.Usage)
		}
		if back.RunSeconds != 600 || back.RunStartedAt == nil || !back.RunStartedAt.Equal(start) {
			t.Fatalf("item run clock changed: %+v", back)
		}

		missing := Item{Project: "p", Status: "starting", StartMissing: StartMissingUnstarted}
		data, err = json.Marshal(&missing)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(data), `"start_missing":"unstarted"`) || strings.Contains(string(data), "first_start") ||
			strings.Contains(string(data), `"usage"`) {
			t.Fatalf("missing item wire wrong: %s", data)
		}
	})

	t.Run("usage query adds the optional run session filter without changing old validation", func(t *testing.T) {
		q := UsageQuery{Project: "p", Session: "run-session"}
		if err := q.Validate(); err != nil {
			t.Fatalf("session must not change validation: %v", err)
		}
		data, err := json.Marshal(&q)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(data), `"session":"run-session"`) {
			t.Fatalf("usage query session missing: %s", data)
		}
		data, err = json.Marshal(UsageQuery{Project: "p"})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(data), "session") {
			t.Fatalf("unset usage query session serialized: %s", data)
		}
		// Existing usage report and drill-down locators stay reusable.
		var u UsageReport
		if err := json.Unmarshal([]byte(`{"generated":"g","time_zone":"UTC","rows":[],"details":[{"record_key":"run-session","record_event_id":"ev","record_digest":"d","record_rel":"usage.json","record_attempt":1,"fact":{"model":"glm-test"}}],"gaps":[{"scope":"journal:x","reason":"unread"}]}`), &u); err != nil {
			t.Fatalf("usage report reuse drift: %v", err)
		}
		if len(u.Details) != 1 || u.Details[0].RecordKey != "run-session" || u.Details[0].RecordEventID != "ev" || len(u.Gaps) != 1 {
			t.Fatalf("usage drill-down locators lost: %+v", u)
		}
	})
}

func TestSnapshotRuntimeContract(t *testing.T) {
	t.Run("legacy snapshot decodes with new optional fields absent", func(t *testing.T) {
		var snap TeamSnapshot
		legacy := `{"used_seconds":120,"limit_seconds":3600,"paused":false,"watchdog_seconds":30,"rotate_bytes":2048,"members":[{"id":"dev","role":"worker","state":"running","elapsed_seconds":45,"idle_seconds":3,"tool_active":false,"context_bytes":1024,"rotations":1}]}`
		if err := json.Unmarshal([]byte(legacy), &snap); err != nil {
			t.Fatalf("unmarshal legacy snapshot: %v", err)
		}
		if snap.Session != "" || snap.Instance != "" {
			t.Fatalf("legacy snapshot gained run association: %+v", snap)
		}
		if len(snap.Members) != 1 || snap.Members[0].Model != "" || snap.Members[0].Provider != "" {
			t.Fatalf("legacy member gained model facts: %+v", snap.Members)
		}
	})

	t.Run("snapshot run association and current model round-trip when present", func(t *testing.T) {
		snap := TeamSnapshot{
			Session: "run-session", Instance: "run-instance",
			UsedSeconds: 120, LimitSeconds: 3600, WatchdogSeconds: 30, RotateBytes: 2048,
			Members: []MemberSnapshot{{
				ID: "api", Role: "worker", State: "running", Activity: "go test",
				ElapsedSeconds: 45, IdleSeconds: 3, ToolActive: true, ContextBytes: 1024, Rotations: 1,
				Model: "zai/glm-5.3", Provider: "zai",
			}},
		}
		data, err := json.Marshal(&snap)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		for _, want := range []string{
			`"session":"run-session"`, `"instance":"run-instance"`,
			`"model":"zai/glm-5.3"`, `"provider":"zai"`,
		} {
			if !strings.Contains(string(data), want) {
				t.Fatalf("snapshot wire missing %s: %s", want, data)
			}
		}
		var back TeamSnapshot
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if back.Session != "run-session" || back.Instance != "run-instance" ||
			back.Members[0].Model != "zai/glm-5.3" || back.Members[0].Provider != "zai" {
			t.Fatalf("snapshot runtime facts lost: %+v", back)
		}

		empty, err := json.Marshal(&TeamSnapshot{Members: []MemberSnapshot{{ID: "api", Role: "worker", State: "idle"}}})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		for _, omit := range []string{"session", "instance", "model", "provider"} {
			if strings.Contains(string(empty), `"`+omit+`"`) {
				t.Fatalf("unproven snapshot %s serialized: %s", omit, empty)
			}
		}
	})
}
