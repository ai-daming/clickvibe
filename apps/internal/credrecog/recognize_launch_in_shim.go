package credrecog

// TEMPORARY LOCAL SHIM — NOT PART OF THE intake-selection COMMIT.
//
// The actual-launch recognition helper is Runner-owned (#1194 wave 2) and
// agreed as `RecognizeIn(argv []string, stateDir string) Evidence` with the
// runner-selection worker. This local copy exists only so the Intake wiring
// can compile and run real-entry tests before the Runner commit lands via
// cv_sync; it must be excluded from the intake-selection commit and dropped
// once the Runner-owned implementation is integrated. Same conservative
// evidence rules as Recognize; src is exactly the given state dir.

import "github.com/ai-daming/clickvibe/apps/internal/protocol"

// RecognizeIn recognizes an actual launch's configuration and credential
// from the launch argv and the given private CLI state directory (the
// provisioned per-call copy or a durable generation) instead of the ambient
// source resolution. Read-only; never launches anything. An empty or
// unreadable directory stays read-failed/unknown per the existing rules.
func RecognizeIn(argv []string, stateDir string) Evidence {
	cli := NativeCLIFor(argv)
	if cli == "" {
		return Evidence{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnsupported}
	}
	sel := parseIntakeSelector(cli, argv)
	if _, ok := PrivateCLIStateNamesFor(cli); !ok {
		return Evidence{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnsupported}
	}
	if stateDir == "" {
		return Evidence{CLI: cli, State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonReadFailed}
	}
	switch cli {
	case NativePi:
		return recognizePiCredential(sel, stateDir)
	case NativeCodex:
		return recognizeCodexCredential(sel, stateDir)
	case NativeClaude:
		return recognizeClaudeCredential(sel, stateDir)
	}
	return Evidence{CLI: cli, State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnsupported}
}
