package intake

import (
	"context"
	"os"
	"strings"
	"time"
)

// FrontDeskTimeout is the strict wall-clock upper bound for ONE front-desk
// responder Pi invocation. The front desk answers bound-task-thread chat
// messages, so it must behave like a chat reply, not a research run: any
// invocation exceeding this bound is a failure and is reported as such.
const FrontDeskTimeout = 10 * time.Second

// FrontDeskPassEnv is the credential allowlist forwarded to the front-desk
// Pi process: exactly the intake Pi allowlist (provider credentials plus
// the purpose-specific agent auth dir), never anything else from the app
// or daemon environment.
var FrontDeskPassEnv = []string{"ZAI_API_KEY", "ZAI_CODING_CN_API_KEY", "PI_CODING_AGENT_DIR"}

// piFrontDeskArgs builds the base argv for a front-desk responder
// invocation. It is IDENTICAL to the dedupe path: no repo, no session, no
// extensions, no MCP, no skills, no context files and ALL tools excluded,
// so the model is a pure read-only classifier with no side channels. The
// prompt is delivered via stdin by runPi, so user/report data can never
// parse as option flags.
func piFrontDeskArgs(model string) []string {
	return piDedupeArgs(model)
}

// clampFrontDeskTimeout bounds a caller-supplied timeout to the strict
// wall-clock contract: non-positive or oversized values become
// FrontDeskTimeout, mid-range values pass through unchanged.
func clampFrontDeskTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 || timeout > FrontDeskTimeout {
		return FrontDeskTimeout
	}
	return timeout
}

// RunFrontDesk runs one strictly bounded, tool-free Pi invocation over an
// EMPTY scope for the front-desk responder, reusing the intake Pi engine
// (runPi), the sanitized environment allowlist and bounded output capture.
// The timeout is clamped by clampFrontDeskTimeout; the parent ctx (already
// carrying the caller's deadline) and the clamped timeout jointly form the
// wall-clock bound, and lingering process I/O cannot extend it (runPi sets
// WaitDelay). The returned bytes are the bounded final assistant text.
// Unlike intake/dedupe, failures preserve a redacted, bounded, single-line
// stderr reason (opt-in via withStderrReason); context cancellation and
// timeout errors stay matchable via errors.Is.
func (p *PiAgent) RunFrontDesk(ctx context.Context, prompt string, timeout time.Duration) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Same empty-scope workdir contract as Dedupe: never touches the repo
	// cache, never fetches, no scope roots exist at all.
	tmp, err := os.MkdirTemp("", "clickvibe-frontdesk-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	_ = os.Chmod(tmp, 0o700)
	cctx, cancel := context.WithTimeout(ctx, clampFrontDeskTimeout(timeout))
	defer cancel()
	return p.runPi(cctx, tmp, piFrontDeskArgs(p.model), prompt, nil, nil, nil, withStderrReason())
}

// frontDeskStderrReason renders the last non-empty stderr line of a failed
// front-desk Pi process as the safe diagnostic reason. Values of forwarded
// provider credential variables are redacted first (a crashing process or
// provider SDK may echo its environment), then the intake single-line
// sanitizer redacts, strips ANSI and bounds the rest. Empty when stderr was
// truncated at the capture boundary (a secret could be split there) or
// carried no complete line — the caller then keeps the generic reason.
func frontDeskStderrReason(stderr *limitedBuffer, passEnv []string) string {
	if stderr == nil || stderr.limitExceeded || len(stderr.b) == 0 {
		return ""
	}
	detail := string(stderr.b)
	for _, name := range passEnv {
		if v := forwardedCredentialValue(name); v != "" {
			detail = strings.ReplaceAll(detail, v, "[REDACTED]")
		}
	}
	var line string
	for _, ln := range strings.Split(detail, "\n") {
		if strings.TrimSpace(ln) != "" {
			line = ln
		}
	}
	return SanitizeDiagnostic(line)
}

// forwardedCredentialValue returns the current value of a forwarded env
// variable when it is credential-shaped (the name suggests key/token/
// secret/password/credential) and long enough for exact-match redaction
// without mangling informative text. Non-credential allowlist entries
// (like the agent auth dir) are kept verbatim.
func forwardedCredentialValue(name string) string {
	upper := strings.ToUpper(name)
	if !strings.Contains(upper, "KEY") && !strings.Contains(upper, "TOKEN") &&
		!strings.Contains(upper, "SECRET") && !strings.Contains(upper, "PASSWORD") &&
		!strings.Contains(upper, "CREDENTIAL") {
		return ""
	}
	v := os.Getenv(name)
	if len(v) < 8 || strings.ContainsAny(v, "\x00\r\n") {
		return ""
	}
	return v
}

// ParseBoundedJSON decodes exactly one complete, strict JSON object
// (optionally wrapped in an exact ``` / ```json Markdown fence), rejecting
// unknown fields, trailing data, prose and invalid UTF-8. Exported for
// sibling packages that consume Pi output under the same strict contract
// (e.g. the front-desk responder); intake itself uses it unchanged.
func ParseBoundedJSON(data []byte, v any) error {
	return parseBoundedJSON(data, v)
}

// SanitizeDiagnostic renders untrusted detail (subprocess stderr, model or
// command output, error snippets) as the intake single-line, secret-redacted,
// length-bounded diagnostic. Exported for sibling packages (e.g. the
// front-desk responder) so every user-facing failure notice shares one
// redaction pipeline; the result never contains credential-shaped data.
func SanitizeDiagnostic(detail string) string {
	return ghDiagnostic(detail)
}

// SanitizeSecrets redacts configured GitHub credential environment values
// and common credential patterns (token-shaped strings, authorization
// assignments, URLs) from untrusted text while preserving line structure,
// whitespace and length. It is the formatting-preserving stage of the
// sanitizer: use it before shipping data onward (model prompts, durable
// logs); for user-facing single-line diagnostics use SanitizeDiagnostic.
// The same compiled patterns as the intake sanitizer are reused.
func SanitizeSecrets(detail string) string {
	return diagnosticURL.ReplaceAllString(SanitizeSecretsKeepLinks(detail), "[URL]")
}

// SanitizeSecretsKeepLinks is the credential stage of SanitizeSecrets that
// PRESERVES ordinary URLs: safe links (issue/PR references) survive into
// consumers that need them (e.g. model prompts), while credential-bearing
// query values still lose their secret to the token/assignment patterns.
// Like SanitizeSecrets it is formatting-preserving; for user-facing
// single-line diagnostics use SanitizeDiagnostic.
func SanitizeSecretsKeepLinks(detail string) string {
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if secret := os.Getenv(key); secret != "" {
			detail = strings.ReplaceAll(detail, secret, "[REDACTED]")
		}
	}
	detail = diagnosticToken.ReplaceAllString(detail, "[REDACTED]")
	detail = diagnosticAssignment.ReplaceAllString(detail, "[REDACTED]")
	return detail
}
