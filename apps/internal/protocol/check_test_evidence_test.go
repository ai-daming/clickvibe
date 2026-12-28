package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestProjectCheckEvidenceConfiguration(t *testing.T) {
	var p Project
	decoder := json.NewDecoder(strings.NewReader(`{"checks":[["tests"]],"check_evidence":{"0":{"plan":["plan-tests"],"results":true}}}`))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&p); err != nil {
		t.Fatal(err)
	}
	if err := p.ValidateCheckEvidence(); err != nil {
		t.Fatal(err)
	}
	legacy := CheckSet(p.Checks)
	if p.CheckFingerprint() == legacy || (Project{Checks: p.Checks}).CheckFingerprint() != legacy {
		t.Fatal("evidence settings must change the fingerprint, while legacy argv keep their existing value")
	}
	p.CheckEvidence[0] = CheckEvidenceConfig{Results: true}
	if err := p.ValidateCheckEvidence(); err != nil {
		t.Fatal(err)
	}
	p.CheckEvidence[1] = CheckEvidenceConfig{Results: true}
	if err := p.ValidateCheckEvidence(); err == nil || !strings.Contains(err.Error(), "check_evidence[1]") {
		t.Fatalf("unset check reference: %v", err)
	}
	delete(p.CheckEvidence, 1)
	p.CheckEvidence[0] = CheckEvidenceConfig{}
	if err := p.ValidateCheckEvidence(); err == nil || !strings.Contains(err.Error(), "plan or results") {
		t.Fatalf("empty evidence settings: %v", err)
	}
}
