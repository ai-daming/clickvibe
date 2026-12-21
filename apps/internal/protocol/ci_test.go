package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

// The CI diagnosis travels inside the handoff blob that survives a Server
// restart, so its JSON shape is contract.
func TestHandoffCIDiagnosisJSON(t *testing.T) {
	h := Handoff{
		Reason: "hosted checks: ci/go completed unsuccessfully",
		Head:   "c0ffee1", Base: "base000", Decision: "approve",
		CI: &CIDiagnosis{
			Head: "c0ffee1",
			Failed: []CIFailure{
				{Job: "ci/go", Cause: "completed unsuccessfully", Log: "exit code 1\ncannot find package"},
			},
			Note: "annotations unreadable: rate limited",
		},
	}
	data, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var back Handoff
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.CI == nil || back.CI.Head != "c0ffee1" || len(back.CI.Failed) != 1 {
		t.Fatalf("round trip lost the diagnosis: %+v", back)
	}
	if back.CI.Failed[0].Job != "ci/go" || !strings.Contains(back.CI.Failed[0].Log, "cannot find package") {
		t.Fatalf("round trip lost the failure: %+v", back.CI.Failed)
	}
	if back.CI.Note == "" {
		t.Fatalf("round trip lost the note: %+v", back.CI)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["ci"]; !ok {
		t.Fatalf("diagnosis must be a named, optional field: %s", data)
	}

	empty := Handoff{Reason: "r"}
	data, err = json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "ci") {
		t.Fatalf("an absent diagnosis must stay absent: %s", data)
	}
}
