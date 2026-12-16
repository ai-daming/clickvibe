package config

import (
	"strings"
	"testing"
)

const rerunTestPin = ".github/workflows/ci.yml@sha256:00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

func TestNilCIRerunPolicyIsValid(t *testing.T) {
	if err := ValidateCIRerunPolicy(nil); err != nil {
		t.Fatalf("nil policy must be valid: %v", err)
	}
	if err := ValidateCIRerunPolicy(&CIRerunPolicy{}); err != nil {
		t.Fatalf("zero policy must be valid: %v", err)
	}
}

func fullCIRerunPolicy() *CIRerunPolicy {
	return &CIRerunPolicy{
		Enabled:            true,
		WorkflowPins:       []string{rerunTestPin},
		PreparationSteps:   []string{"Prepare FFmpeg"},
		TestSteps:          []string{"Run server tests"},
		AggregateJobs:      []string{"ci-summary"},
		TimeoutLogMarkers:  []string{"has exceeded the maximum execution time"},
		PrepTimeoutSeconds: 600,
		Attestation:        "root job and dependents are scheduling-only; no publish or deploy",
	}
}

func TestCIRerunPolicyEnabledRequiresFullEvidenceContract(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		mutate     func(*CIRerunPolicy)
	}{
		{"no pins", "workflow_pins", func(p *CIRerunPolicy) { p.WorkflowPins = nil }},
		{"no preparation steps", "preparation_steps", func(p *CIRerunPolicy) { p.PreparationSteps = nil }},
		{"no test steps", "test_steps", func(p *CIRerunPolicy) { p.TestSteps = nil }},
		{"no markers", "timeout_log_markers", func(p *CIRerunPolicy) { p.TimeoutLogMarkers = nil }},
		{"zero deadline", "prep_timeout_seconds", func(p *CIRerunPolicy) { p.PrepTimeoutSeconds = 0 }},
		{"no attestation", "attestation", func(p *CIRerunPolicy) { p.Attestation = "  " }},
		{"bad pin format", "sha256:", func(p *CIRerunPolicy) {
			p.WorkflowPins = []string{".github/workflows/ci.yml@sha256:short"}
		}},
		{"pin outside workflows dir", ".github/workflows", func(p *CIRerunPolicy) {
			p.WorkflowPins = []string{"ci.yml@sha256:" + strings.Repeat("a", 64)}
		}},
		{"pin with whitespace", "whitespace", func(p *CIRerunPolicy) {
			p.WorkflowPins = []string{".github/workflows/ci.yml @sha256:" + strings.Repeat("a", 64)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fullCIRerunPolicy()
			tc.mutate(p)
			err := ValidateCIRerunPolicy(p)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

func TestCIRerunPolicyPopulatedButDisabledIsRejected(t *testing.T) {
	p := fullCIRerunPolicy()
	p.Enabled = false
	if err := ValidateCIRerunPolicy(p); err == nil || !strings.Contains(err.Error(), "enabled") {
		t.Fatalf("populated disabled policy must be rejected, got %v", err)
	}
}

func TestRepoCIRerunDefaultsAndValidation(t *testing.T) {
	cfg, err := Parse([]byte(`{
		"node_id": "n", "state_dir": "state", "defaults": {"base_branch": "main"},
		"repos": [{"repo": "testorg/project", "enabled": true,
			"ci_rerun": {"enabled": true, "workflow_pins": ["` + rerunTestPin + `"],
			"preparation_steps": ["Prepare FFmpeg"], "test_steps": ["Run server tests"],
			"aggregate_jobs": ["ci-summary"],
			"timeout_log_markers": ["has exceeded the maximum execution time"],
			"prep_timeout_seconds": 600, "attestation": "scheduling-only"}}]
	}`))
	if err != nil {
		t.Fatalf("parse enabled policy: %v", err)
	}
	repo := cfg.Repos[0]
	if repo.CIRerun == nil || !repo.CIRerun.Enabled || repo.CIRerun.PrepTimeoutSeconds != 600 ||
		repo.CIRerun.Attestation == "" {
		t.Fatalf("repo-level policy not resolved: %+v", repo.CIRerun)
	}
}

func TestRepoCIRerunInvalidPolicyFailsParse(t *testing.T) {
	_, err := Parse([]byte(`{
		"node_id": "n", "state_dir": "state", "defaults": {"base_branch": "main"},
		"repos": [{"repo": "testorg/project", "enabled": true,
			"ci_rerun": {"enabled": true}}]
	}`))
	if err == nil || !strings.Contains(err.Error(), "ci_rerun") {
		t.Fatalf("enabled policy without pins must fail parse, got %v", err)
	}
}
