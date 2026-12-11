package config

// Named model connections: top-level provider profiles that roles and the
// intake agent select by name. Parsing and validation stay here; consumers
// only ever see resolved, validated values.

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// Wire protocols accepted by model_connections entries.
const (
	ProtocolAnthropicMessages = "anthropic-messages"
	ProtocolOpenAIResponses   = "openai-responses"
	ProtocolOpenAICompletions = "openai-completions"
)

// ModelConnection is one named service-provider profile. CredentialEnv names
// the environment variable that carries the credential; the credential value
// itself never appears in configuration, validation output or diagnostics.
type ModelConnection struct {
	Protocol      string `json:"protocol"`
	BaseURL       string `json:"base_url"`
	CredentialEnv string `json:"credential_env"`
}

var (
	connectionNameRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9_-]{0,63})$`)
	credentialEnvRe  = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
)

// githubCredentialEnv names are GitHub CLI credentials: the runner never
// hands them to agent children, so a model connection may not claim them.
var githubCredentialEnv = map[string]bool{
	"GH_TOKEN":                true,
	"GITHUB_TOKEN":            true,
	"GH_CONFIG_DIR":           true,
	"GH_ENTERPRISE_TOKEN":     true,
	"GITHUB_ENTERPRISE_TOKEN": true,
}

// piBackendsProtocols lists the wire protocols Pi natively supports.
var piProtocols = map[string]bool{
	ProtocolAnthropicMessages: true,
	ProtocolOpenAIResponses:   true,
	ProtocolOpenAICompletions: true,
}

// validateConnectionProtocol checks that the connection's wire protocol is
// compatible with the selected backend tool.
func validateConnectionProtocol(field, backend, protocol string) error {
	switch backend {
	case BackendCodex:
		if protocol != ProtocolOpenAIResponses {
			return fmt.Errorf("%s requires protocol %q for backend codex, got %q", field, ProtocolOpenAIResponses, protocol)
		}
	case BackendClaude:
		if protocol != ProtocolAnthropicMessages {
			return fmt.Errorf("%s requires protocol %q for backend claude, got %q", field, ProtocolAnthropicMessages, protocol)
		}
	case BackendPi:
		if !piProtocols[protocol] {
			return fmt.Errorf("%s protocol %q is not supported by backend pi", field, protocol)
		}
	default:
		return fmt.Errorf("%s does not support provider connections with backend %q", field, backend)
	}
	return nil
}

// parseModelConnections validates and resolves the top-level
// "model_connections" block. A missing block yields nil: legacy behavior.
func parseModelConnections(raw map[string]ModelConnection) (map[string]ModelConnection, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]ModelConnection, len(raw))
	for name, conn := range raw {
		if !connectionNameRe.MatchString(name) {
			return nil, fmt.Errorf("config: model_connections.%s is not a valid connection name (lowercase letters, digits, '-', '_')", name)
		}
		protocol := strings.TrimSpace(conn.Protocol)
		switch protocol {
		case ProtocolAnthropicMessages, ProtocolOpenAIResponses, ProtocolOpenAICompletions:
		default:
			return nil, fmt.Errorf("config: model_connections.%s.protocol must be one of anthropic-messages, openai-responses, openai-completions", name)
		}
		baseURL := strings.TrimSpace(conn.BaseURL)
		if err := validateConnectionBaseURL(name, baseURL); err != nil {
			return nil, err
		}
		credEnv := strings.TrimSpace(conn.CredentialEnv)
		if !credentialEnvRe.MatchString(credEnv) {
			return nil, fmt.Errorf("config: model_connections.%s.credential_env must be an uppercase environment variable name", name)
		}
		if credEnv == ControlTokenEnv || strings.HasPrefix(credEnv, "CLICKVIBE_") {
			return nil, fmt.Errorf("config: model_connections.%s.credential_env %q is reserved for the daemon", name, credEnv)
		}
		if githubCredentialEnv[credEnv] {
			return nil, fmt.Errorf("config: model_connections.%s.credential_env %q is reserved for GitHub credentials", name, credEnv)
		}
		out[name] = ModelConnection{Protocol: protocol, BaseURL: baseURL, CredentialEnv: credEnv}
	}
	return out, nil
}

// validateConnectionBaseURL requires an absolute http(s) endpoint that
// carries no embedded credentials, query or fragment: the credential travels
// only through CredentialEnv, and the URL is safe to echo in diagnostics.
func validateConnectionBaseURL(name, rawURL string) error {
	if strings.ContainsFunc(rawURL, unicode.IsControl) {
		return fmt.Errorf("config: model_connections.%s.base_url must be an absolute http(s) URL without control characters", name)
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" {
		return fmt.Errorf("config: model_connections.%s.base_url must be an absolute http(s) URL", name)
	}
	if u.User != nil {
		return fmt.Errorf("config: model_connections.%s.base_url must not embed credentials; declare credential_env instead", name)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("config: model_connections.%s.base_url must not contain a query or fragment", name)
	}
	return nil
}

// validConcreteModel reports whether model names a concrete model. Explicit
// connection selection must pin the model: "default" would silently resolve
// against the tool's ambient configuration instead of the selected provider.
func validConcreteModel(model string) bool {
	model = strings.TrimSpace(model)
	return model != "" && model != "default"
}
