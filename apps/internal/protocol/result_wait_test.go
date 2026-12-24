package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestResultWaitJSONCompatibility(t *testing.T) {
	const summary = "已写入执行记录的过程与结论会保留。"
	retryAt := time.Date(2026, time.December, 24, 8, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		wait *WaitFailure
		wire string
	}{
		{name: "legacy wait"},
		{
			name: "model service",
			wait: &WaitFailure{Stage: WaitStageModelService, Reason: "rate limit"},
			wire: `,"wait":{"stage":"model_service","reason":"rate limit"}`,
		},
		{
			name: "project state read",
			wait: &WaitFailure{Stage: WaitStageProjectStateRead, Reason: "issue read returned 503"},
			wire: `,"wait":{"stage":"project_state_read","reason":"issue read returned 503"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := `{"status":"wait","summary":"` + summary + `","retry_at":"2026-12-24T08:30:00Z"` + tc.wire + `}`
			dec := json.NewDecoder(strings.NewReader(wire))
			dec.DisallowUnknownFields()
			var result Result
			if err := dec.Decode(&result); err != nil {
				t.Fatal(err)
			}
			if result.Status != "wait" || result.Summary != summary || !result.RetryAt.Equal(retryAt) {
				t.Fatalf("existing fields changed: %+v", result)
			}
			if tc.wait == nil {
				if result.Wait != nil {
					t.Fatalf("legacy result decoded with wait facts: %+v", result.Wait)
				}
			} else if result.Wait == nil || *result.Wait != *tc.wait {
				t.Fatalf("wait = %+v, want %+v", result.Wait, tc.wait)
			}

			data, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			if tc.wait == nil {
				if _, ok := fields["wait"]; ok {
					t.Fatalf("legacy result gained a wait field: %s", data)
				}
			} else if got, want := string(fields["wait"]), strings.TrimPrefix(tc.wire, `,"wait":`); got != want {
				t.Fatalf("encoded wait = %s, want %s", got, want)
			}
		})
	}
}
