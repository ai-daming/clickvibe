package intakeagent

import "strings"

// credentialEnvForbidden reports whether an explicit-connection CredentialEnv
// name must be rejected before any process launch. GitHub credential
// variables and anything namespaced to this daemon must never be forwarded
// as a provider key; matching is case-insensitive.
func credentialEnvForbidden(name string) bool {
	switch strings.ToUpper(name) {
	case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN":
		return true
	}
	return strings.HasPrefix(strings.ToUpper(name), "CLICKVIBE_")
}
