package intakeagent

import (
	"os"
	"regexp"
	"strings"
)

var (
	gitProxyUserinfo = regexp.MustCompile(`[^\s"'<>/:@]+:[^\s"'<>/@]+@`)
	gitLocalPath     = regexp.MustCompile(`'\/[^'\r\n]*'|"\/[^"\r\n]*"|(^|[[:space:]"'(=:])/[^\s"'<>]+`)
)

func sanitizeGitDiagnostic(detail string) string {
	detail = SanitizeSecrets(detail)
	detail = gitProxyUserinfo.ReplaceAllString(detail, "[REDACTED]@")
	return gitLocalPath.ReplaceAllString(detail, "${1}[PATH]")
}

// SanitizeSecrets redacts configured GitHub credential environment values
// and common credential patterns (token-shaped strings, authorization
// assignments, URLs) from untrusted text while preserving line structure,
// whitespace and length. It is the formatting-preserving stage of the
// sanitizer: use it before shipping data onward (model prompts, durable
// logs).
// The same compiled patterns as the intake sanitizer are reused.
func SanitizeSecrets(detail string) string {
	return diagnosticURL.ReplaceAllString(SanitizeSecretsKeepLinks(detail), "[URL]")
}

// SanitizeSecretsKeepLinks is the credential stage of SanitizeSecrets that
// PRESERVES ordinary URLs: safe links (issue/PR references) survive into
// consumers that need them, while credential-bearing
// query values still lose their secret to the token/assignment patterns.
// Like SanitizeSecrets it is formatting-preserving.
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
