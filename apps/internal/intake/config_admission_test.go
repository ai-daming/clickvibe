package intake

// Focused startup admission tests (#998): only Codex, Claude Code and Pi
// with the existing configured command shapes pass admission; a command
// without a supported explicit resume contract is rejected before serving.

import "testing"

func TestValidateModelCommand(t *testing.T) {
	accepted := [][]string{
		// Existing configured command shapes from apps/examples and tests.
		{"codex", "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"},
		{"codex", "exec"},
		{"claude", "-p", "--output-format", "stream-json", "--verbose", "-"},
		{"claude"},
		{"pi", "--provider", "zai-coding-cn", "--model", "glm-5.3-flash", "-p"},
		{"pi"},
		// Normal documented argv that merely resembles selectors is kept:
		// codex `-c key=value` is a config override, not a session selector,
		// and positional prompt text after `--` is not examined.
		{"codex", "exec", "-c", "mcp_servers.clickvibe.url=http://127.0.0.1:1", "--last-but-not-a-flag", "--", "--last"},
		{"codex", "exec", "-c", "model=xyz", "--", "resume the plan with a fresh session"},
		{"claude", "--model", "sonnet", "-p", "--", "--continue"},
		{"pi", "-p", "--", "--session", "--session-dir", "--resume", "--agent-dir"},
	}
	for _, argv := range accepted {
		if err := ValidateModelCommand(argv); err != nil {
			t.Errorf("ValidateModelCommand(%q) = %v, want accepted", argv, err)
		}
	}
	rejected := [][]string{
		{},
		{"gemini", "-p"},
		{"codex"},
		{"codex", "resume", "abc"},
		{"codexx", "exec"},
		// Configured session selectors would conflict with or bypass the
		// lifecycle's explicit injected session identity (#998 no-guess).
		{"codex", "exec", "resume", "abc"},
		{"codex", "exec", "--last"},
		{"codex", "exec", "resume", "--last"},
		// Lead-confirmed bypass: exec options may precede the resume
		// subcommand, so `resume` must be rejected in any position.
		{"codex", "exec", "--sandbox", "read-only", "resume"},
		{"codex", "exec", "--sandbox", "read-only", "resume", "abc123"},
		{"codex", "exec", "--skip-git-repo-check", "resume"},
		{"claude", "--continue"},
		{"claude", "-c"},
		{"claude", "--resume", "abc123"},
		{"claude", "-r", "abc123"},
		{"claude", "--fork-session"},
		{"claude", "--session-id=abc123"},
		{"pi", "--continue"},
		{"pi", "-c"},
		{"pi", "--resume"},
		{"pi", "-r", "abc"},
		{"pi", "--session-id", "abc"},
		{"pi", "--fork"},
		// Lead-confirmed bypass: Pi's explicit session store selectors in
		// both split and equals forms conflict with the injected identity.
		{"pi", "--session", "abc"},
		{"pi", "--session=abc"},
		{"pi", "--session-dir", "/tmp/pi-sessions"},
		{"pi", "--session-dir=/tmp/pi-sessions"},
		// Pi's `--agent-dir` outranks the app-controlled agent-dir env, so a
		// configured value would bypass the app-managed private directory
		// (both split and equals forms).
		{"pi", "--agent-dir", "/tmp/ambient"},
		{"pi", "--agent-dir=/tmp/ambient"},
	}
	for _, argv := range rejected {
		err := ValidateModelCommand(argv)
		if err == nil {
			t.Errorf("ValidateModelCommand(%q) accepted, want rejection", argv)
			continue
		}
		if len(err.Error()) == 0 || len(err.Error()) > 300 {
			t.Errorf("ValidateModelCommand(%q) error unbounded: %q", argv, err.Error())
		}
	}

	// Rejection messages stay bounded and name the offending selector.
	for _, argv := range [][]string{
		{"pi", "--session-id", "abc"},
		{"pi", "--session-dir", "/tmp/pi-sessions"},
		{"codex", "exec", "resume", "abc"},
		{"codex", "exec", "--sandbox", "read-only", "resume", "abc"},
	} {
		if msg := ValidateModelCommand(argv).Error(); len(msg) > 200 {
			t.Errorf("ValidateModelCommand(%q) error too long: %q", argv, msg)
		}
	}
}
