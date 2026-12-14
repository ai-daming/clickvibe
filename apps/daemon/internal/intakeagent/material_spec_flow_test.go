package intakeagent

import "testing"

func TestSpecMaterialReadIsNotAFinalDecision(t *testing.T) {
	req := SpecRequest{Request: Request{MaterialDirectory: []string{"ninth"}}}
	for _, out := range []string{`{"material_ids":["ninth"],"status":"ready"}`, `{"material_ids":["ninth"],"artifacts":[]}`, `{"material_ids":[]}`} {
		if _, _, err := evaluateSpecOutput([]byte(out), "", "", req); err == nil {
			t.Fatalf("mixed selection accepted: %s", out)
		}
	}
	result, _, err := evaluateSpecOutput([]byte(`{"material_ids":["ninth"]}`), "", "", req)
	if err != nil || len(result.MaterialIDs) != 1 || result.Status != "" {
		t.Fatalf("material read: %+v %v", result, err)
	}
}
