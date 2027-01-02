package team

import "testing"

// The wrapper-refusal check must mirror the intake model-launch contract
// exactly: only the sandbox-exec wrapper's own opening sandbox_apply
// diagnostic is an isolation refusal; a wrapped command that ran inside the
// boundary and merely prints or exits with such text stays the command's
// own failure.
func TestSandboxApplyRefusalMatchesOnlyWrapperDiagnostic(t *testing.T) {
	const wrapper = "/usr/bin/sandbox-exec"
	cases := []struct {
		name    string
		argv0   string
		output  string
		refusal bool
	}{
		{"wrapper apply failure", wrapper, "sandbox-exec: sandbox_apply: Operation not permitted\n", true},
		{"leading blank space", wrapper, "  sandbox-exec: sandbox_apply: Operation not permitted", true},
		{"wrapper with trailing detail", wrapper, "sandbox-exec: sandbox_apply: Operation not permitted (engine))\n", true},
		{"non-wrapper launcher", "/bin/bwrap", "sandbox-exec: sandbox_apply: Operation not permitted\n", false},
		{"plain command argv", "/bin/sh", "sandbox-exec: sandbox_apply: Operation not permitted\n", false},
		{"mid-output candidate text", wrapper, "candidate log: sandbox_apply: Operation not permitted\n", false},
		{"candidate own stderr first", wrapper, "my tool started\nsandbox-exec: sandbox_apply: refused\n", false},
		{"empty output", wrapper, "", false},
		{"empty argv", "", "sandbox-exec: sandbox_apply: refused\n", false},
	}
	for _, tc := range cases {
		if got := SandboxApplyRefusal(tc.argv0, tc.output); got != tc.refusal {
			t.Errorf("%s: SandboxApplyRefusal(%q, %q) = %v, want %v", tc.name, tc.argv0, tc.output, got, tc.refusal)
		}
	}
}
