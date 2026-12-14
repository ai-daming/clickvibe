// Trusted operator opt-in policy for bounded GitHub Actions reruns (#517).
//
// The policy is deliberately fail-closed: the zero value (a nil CIRerun
// field) disables every rerun path, and an enabled policy requires explicit
// workflow content pins, explicit step identities, a positive preparation
// deadline, a positive runner-timeout corroboration marker set and a
// non-empty replay-safety attestation. Nothing in the policy is derived from
// candidate-authored data: workflow paths, job and step identities, marker
// phrases and the attestation all come from the trusted repository operator
// configuration alone.
package config

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// CIRerunPolicy is the per-repository opt-in that lets the daemon classify
// and admit a bounded Actions rerun of an infrastructure preparation
// failure. Empty (nil) everywhere is the shipped default: no reruns.
type CIRerunPolicy struct {
	// Enabled turns the policy on for this repository. A populated but
	// disabled policy is rejected: a half-configured policy must never look
	// inert while actually arming nothing the operator reviewed.
	Enabled bool `json:"enabled,omitempty"`

	// WorkflowPins pins the exact workflow file content identity the policy
	// may arm. Each entry is "<workflow-path>@sha256:<64 lowercase hex>".
	// The path is the repository-relative Actions path (for example
	// .github/workflows/ci.yml) and the digest is over the raw file content
	// at the candidate HEAD. Pinning content, not names, is what keeps a
	// renamed or edited workflow from inheriting a previous attestation.
	WorkflowPins []string `json:"workflow_pins,omitempty"`

	// PreparationSteps names the steps (by step identity) whose failure may
	// be classified as an infrastructure preparation timeout root. Failures
	// in any other step are never rerunnable.
	PreparationSteps []string `json:"preparation_steps,omitempty"`

	// TestSteps names the step identities whose failure is a real test
	// failure. A structured failure in any declared test step anywhere in the
	// run rejects the rerun outright, regardless of other evidence.
	TestSteps []string `json:"test_steps,omitempty"`

	// AggregateJobs names the downstream aggregate jobs the operator allows
	// to be red alongside the root because they only report the skipped
	// upstream work. Any failed job outside this list plus the single
	// preparation root rejects the rerun.
	AggregateJobs []string `json:"aggregate_jobs,omitempty"`

	// TimeoutLogMarkers pins the exact runner timeout phrases that count as
	// positive corroboration in the bounded failed-step log (for example the
	// GitHub runner's own "exceeded the maximum execution time" sentence).
	// Free-form log text never arms a write; only these exact operator-pinned
	// markers, in a bounded, redacted log read, corroborate the deadline.
	TimeoutLogMarkers []string `json:"timeout_log_markers,omitempty"`

	// PrepTimeoutSeconds is the minimum failed preparation-step duration
	// corroborating the infrastructure timeout. A step that failed fast is a
	// software failure, not an environment timeout.
	PrepTimeoutSeconds int `json:"prep_timeout_seconds,omitempty"`

	// Attestation is the operator's non-empty declaration that replaying the
	// pinned workflow's root preparation job — including its scripts,
	// actions, transitive execution and every dependent job GitHub replays
	// with it — is scheduling-only and carries no publish, deploy or other
	// irreversible side effect. It is recorded verbatim with the policy; the
	// daemon does not parse it.
	Attestation string `json:"attestation,omitempty"`
}

var ciRerunPinDigest = regexp.MustCompile(`\Asha256:[0-9a-f]{64}\z`)

// ValidateCIRerunPolicy rejects a misconfigured rerun policy fail-closed.
func ValidateCIRerunPolicy(p *CIRerunPolicy) error {
	if p == nil {
		return nil
	}
	if !p.Enabled {
		// A disabled policy must be truly empty: any populated member means
		// someone drafted an armable policy and then forgot to review it.
		if len(p.WorkflowPins) > 0 || len(p.PreparationSteps) > 0 || len(p.TestSteps) > 0 ||
			len(p.AggregateJobs) > 0 || len(p.TimeoutLogMarkers) > 0 ||
			p.PrepTimeoutSeconds != 0 || strings.TrimSpace(p.Attestation) != "" {
			return fmt.Errorf("ci_rerun: a populated policy must also be enabled")
		}
		return nil
	}
	if len(p.WorkflowPins) == 0 {
		return fmt.Errorf("ci_rerun.enabled requires at least one workflow_pins entry")
	}
	for _, pin := range p.WorkflowPins {
		if err := validateCIRerunPin(pin); err != nil {
			return fmt.Errorf("ci_rerun.workflow_pins: %w", err)
		}
	}
	if len(p.PreparationSteps) == 0 {
		return fmt.Errorf("ci_rerun.enabled requires at least one preparation_steps identity")
	}
	if len(p.TestSteps) == 0 {
		return fmt.Errorf("ci_rerun.enabled requires at least one test_steps identity")
	}
	if len(p.TimeoutLogMarkers) == 0 {
		return fmt.Errorf("ci_rerun.enabled requires at least one timeout_log_markers phrase")
	}
	if p.PrepTimeoutSeconds <= 0 {
		return fmt.Errorf("ci_rerun.prep_timeout_seconds must be > 0 when enabled")
	}
	if strings.TrimSpace(p.Attestation) == "" {
		return fmt.Errorf("ci_rerun.attestation is required when enabled")
	}
	return nil
}

func validateCIRerunPin(pin string) error {
	if !utf8.ValidString(pin) || strings.ContainsFunc(pin, unicode.IsSpace) {
		return fmt.Errorf("pin %q must be <path>@sha256:<64 hex> without whitespace", pin)
	}
	path, digest, ok := strings.Cut(pin, "@")
	if !ok || path == "" || digest == "" {
		return fmt.Errorf("pin %q must be <path>@sha256:<64 hex>", pin)
	}
	if !strings.HasPrefix(path, ".github/workflows/") || strings.HasSuffix(path, "/") {
		return fmt.Errorf("pin path %q must be a repository-relative .github/workflows/ path", path)
	}
	if !ciRerunPinDigest.MatchString(digest) {
		return fmt.Errorf("pin digest for %q must be sha256:<64 lowercase hex>", path)
	}
	return nil
}
