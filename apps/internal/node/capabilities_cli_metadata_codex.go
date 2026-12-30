package node

// Issue #1079: Codex's own metadata probe. Query contract:
//
//   - `codex login status` exits 0 with the explicit logged-in answer, 1
//     with the explicit not-logged-in answer (the same #1064 judgment as
//     probeCodexLogin, with that observation's own wider bound).
//   - models: top-level `config.toml` default model, the `slug`
//     identifiers in the documented `models_cache.json` catalog
//     (ModelInfo.slug; a display name is never a model ID) and the
//     Runner's configured `--model`.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// codexHomeDir resolves Codex's configuration directory: the documented
// CODEX_HOME override, else ~/.codex.
func codexHomeDir() string {
	if d := strings.TrimSpace(os.Getenv("CODEX_HOME")); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex")
}

// probeCodexMetadata observes Codex's auth through the CLI's own
// documented read-only status query (`codex login status`, the single
// #1064 observation shared with the capability probe) and its models from
// local evidence: the configured default model in `config.toml`, the
// Runner's configured `--model`, and the `slug` identifiers of the
// documented `models_cache.json` catalog.
func probeCodexMetadata(ctx context.Context, executable, configuredModel string) (*p.CLIToolAuth, []string) {
	var auth *p.CLIToolAuth
	if strings.TrimSpace(executable) == "" {
		auth = &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeFailed}
	} else {
		// The #1064 observation carries its own bound and StartError/ExitError
		// attribution; a hung child is still bounded by its WaitDelay.
		auth = mapLoginToAuth(probeCodexLogin(ctx, executable))
	}
	var models []string
	tokens := codexCredentialTokens(ctx)
	if dir := codexHomeDir(); dir != "" {
		models = vetModelID(models, codexConfigDefaultModel(ctx, filepath.Join(dir, "config.toml")), tokens)
		models = append(models, codexCacheModels(ctx, filepath.Join(dir, "models_cache.json"), tokens)...)
	}
	models = vetModelID(models, configuredModel, tokens)
	return auth, dedupeModelsWithTokens(models, tokens)
}

// mapLoginToAuth translates the #1064 login observation onto the #1079
// auth vocabulary: the CLI's explicit positive answer is configured, its
// explicit negative answer is missing, everything else stays unknown with
// the observation's fixed reason.
func mapLoginToAuth(cap p.ModelLoginCapability) *p.CLIToolAuth {
	switch cap.State {
	case p.CapabilityReady:
		return &p.CLIToolAuth{State: p.AuthConfigured}
	case p.CapabilityUnavailable:
		return &p.CLIToolAuth{State: p.AuthMissing}
	}
	return &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeFailed}
}

// codexCredentialTokens collects the known credential values this
// process can see for Codex: the documented API-key/auth environment
// variables and the credential-named fields of CODEX_HOME/auth.json.
func codexCredentialTokens(ctx context.Context) []string {
	out := envCredentialValues()
	out = append(out, envCredentialTokens(codexCredentialEnvKeys)...)
	if dir := codexHomeDir(); dir != "" {
		out = append(out, jsonCredentialValues(ctx, filepath.Join(dir, "auth.json"))...)
	}
	return out
}

// codexCredentialEnvKeys are the documented environment variables that
// hold a Codex/OpenAI credential (the Codex CLI reads OPENAI_API_KEY and
// CODEX_ACCESS_TOKEN; the rest are credential-shaped names kept for the
// screening set).
var codexCredentialEnvKeys = []string{
	"OPENAI_API_KEY", "CODEX_ACCESS_TOKEN", "CODEX_API_KEY",
}

// codexConfigDefaultModel extracts the top-level `model = "…"` default
// from Codex's config.toml, stopping at the first section header so a
// per-profile model under `[profiles.x]` is never mistaken for the
// launch default. Parse errors and foreign shapes yield nothing. No TOML
// library is a module dependency, so this is a strict single-line scan
// of the documented top-level string assignment.
func codexConfigDefaultModel(ctx context.Context, path string) string {
	lines := readBoundedLines(ctx, path)
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			return "" // a later section's model is not the launch default
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if _, value, ok := cutTOMLString(trimmed, "model"); ok {
			return value
		}
	}
	return ""
}

// cutTOMLString reports whether line assigns key = "value" and returns
// the value. Only a basic single-line string is accepted; inline
// comments after the closing quote and escape sequences are refused so
// the value is exactly the literal.
func cutTOMLString(line, key string) (string, string, bool) {
	name, rest, found := strings.Cut(line, "=")
	if !found || strings.TrimSpace(name) != key {
		return "", "", false
	}
	value := strings.TrimSpace(rest)
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		inner := value[1 : len(value)-1]
		if !strings.ContainsAny(inner, "\\\"\n\r") {
			return key, inner, true
		}
	}
	return "", "", false
}

// codexCacheModels extracts model IDs from Codex's documented
// models_cache.json catalog (ModelsCacheEntry: an object with a `models`
// array whose entries carry the model identifier in `slug`). A display
// `name`/`display_name` is never a model ID; an undocumented shape
// (bare array, non-string slug, `entries` key) yields nothing. Every
// extracted slug is still vetted before it is reported.
func codexCacheModels(ctx context.Context, path string, tokens []string) []string {
	raw, ok := readBoundedBytes(ctx, path)
	if !ok {
		return nil
	}
	var doc struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	all := append(append([]string{}, tokens...), credentialValuesInJSON(raw)...)
	var ids []string
	for _, m := range doc.Models {
		ids = vetModelID(ids, m.Slug, all)
	}
	return ids
}
