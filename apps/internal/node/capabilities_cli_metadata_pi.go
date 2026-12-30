package node

// Issue #1079: Pi's own metadata probe. Query contract:
//
//   - `pi auth check` REQUIRES `--provider <provider>` or `--model <model>`;
//     without a selector it always errors. The selector comes from the
//     Runner's own configured launch argv for the selected pi executable
//     (all matching argvs must agree, passed in by cli_probe.go), else
//     from Pi's documented settings.json defaultProvider/defaultModel.
//     Without any truthful selector the probe never invents one and auth
//     stays unknown.
//   - Exit 0 = ready (configured), exit 1 = not_ready (missing), exit 2 =
//     invalid (missing: needs re-auth); every other output, exit or start
//     failure stays unknown/probe-failed.
//   - models: `models.json` provider model IDs (reported as the namespaced
//     `<provider>/<id>` Pi itself uses), the configured `defaultModel`
//     from `settings.json`, and the Runner's configured `--model`.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// piAgentDir resolves Pi's agent directory: the documented
// PI_CODING_AGENT_DIR override, else ~/.pi/agent.
func piAgentDir() string {
	if d := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".pi", "agent")
}

// piAuthSelector resolves the truthful selector for `pi auth check`:
// the Runner's own configured launch selector (`--provider` / `--model`
// of the selected pi executable, passed by cli_probe.go) wins because it
// is the exact identity the launch resolves; otherwise Pi's own documented
// settings.json defaultProvider/defaultModel, when the local file names
// one. Nothing is invented when neither exists.
func piAuthSelector(ctx context.Context, dir, provider, model string) (string, string) {
	if provider != "" || model != "" {
		return provider, model
	}
	var settings struct {
		DefaultProvider string `json:"defaultProvider"`
		DefaultModel    string `json:"defaultModel"`
	}
	if dir != "" && readBoundedJSON(ctx, filepath.Join(dir, "settings.json"), &settings) {
		return strings.TrimSpace(settings.DefaultProvider), strings.TrimSpace(settings.DefaultModel)
	}
	return "", ""
}

// probePiMetadata observes Pi's auth through the CLI's own documented,
// read-only readiness query (`pi auth check --provider|--model
// --no-refresh`, which prints only ready/not_ready/invalid and never a
// credential) using only a truthful local selector, and its models from
// local evidence: `models.json` provider model IDs (reported as the
// namespaced `<provider>/<id>` Pi itself uses), the configured
// `defaultModel` from `settings.json`, and the Runner's configured
// `--model`.
//
// `pi --list-models` is deliberately not invoked: the installed pi
// (1.7.0) creates auth.json/models-store.json in an agent dir when they
// are missing — a write — and can stall on catalog refresh, so it is not
// a passive bounded probe. Model IDs therefore come only from the
// documented read-only configuration files.
func probePiMetadata(ctx context.Context, executable, provider, model string) (*p.CLIToolAuth, []string) {
	dir := piAgentDir()
	selectorProvider, selectorModel := piAuthSelector(ctx, dir, provider, model)
	auth := probePiAuth(ctx, executable, selectorProvider, selectorModel)
	var models []string
	tokens := piCredentialTokens(ctx, dir)
	if dir != "" {
		models = piConfigModels(ctx, filepath.Join(dir, "models.json"), tokens)
		var settings struct {
			DefaultModel string `json:"defaultModel"`
		}
		if readBoundedJSON(ctx, filepath.Join(dir, "settings.json"), &settings) {
			models = vetModelID(models, settings.DefaultModel, tokens)
		}
	}
	models = vetModelID(models, model, tokens)
	return auth, dedupeModelsWithTokens(models, tokens)
}

// probePiAuth runs the documented read-only readiness query with the
// local selector. The command requires --provider or --model (an
// invocation without a selector always errors), so:
//
//   - no truthful selector exists -> never invoked; auth stays
//     unknown/probe-unsupported (no provider is invented);
//   - exit 0 with the `ready` keyword -> configured;
//   - exit 1 with `not_ready`, or exit 2 with `invalid` -> missing
//     (this provider has no usable stored credential and needs re-auth);
//   - a start failure, an exceeded bound, a stream overflow, or output
//     without the expected keyword is never trusted: unknown/probe-failed.
func probePiAuth(ctx context.Context, executable, provider, model string) *p.CLIToolAuth {
	unsupported := &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeUnsupported}
	unknown := &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeFailed}
	if strings.TrimSpace(executable) == "" {
		return unknown
	}
	if provider == "" && model == "" {
		return unsupported
	}
	args := []string{"auth", "check"}
	if provider != "" {
		args = append(args, "--provider", provider)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, "--no-refresh")
	res := runStatusQuery(ctx, executable, args...)
	if res.stdoutOverflow || res.stderrOverflow {
		return unknown
	}
	err := res.err
	// Documented answer: `ready` (exit 0), `not_ready` (exit 1) or
	// `invalid` (exit 2) on stdout. The keyword and the exit code must
	// agree; any other output, exit or start failure is untrusted.
	word := strings.ToLower(strings.TrimSpace(res.stdout))
	switch {
	case err == nil && word == "ready":
		return &p.CLIToolAuth{State: p.AuthConfigured}
	case err != nil && word == "not_ready" && exitCodeIs(err, 1):
		return &p.CLIToolAuth{State: p.AuthMissing}
	case err != nil && word == "invalid" && exitCodeIs(err, 2):
		return &p.CLIToolAuth{State: p.AuthMissing}
	}
	return unknown
}

// piCredentialTokens collects the known credential values this process
// can see for Pi: credential-shaped process environment variables and
// the credential-named fields of Pi's auth.json and models.json
// (apiKey, headers values, env values).
func piCredentialTokens(ctx context.Context, dir string) []string {
	out := envCredentialValues()
	if dir != "" {
		out = append(out, jsonCredentialValues(ctx, filepath.Join(dir, "auth.json"))...)
		out = append(out, jsonCredentialValues(ctx, filepath.Join(dir, "models.json"))...)
	}
	return out
}

// piConfigModels extracts `<provider>/<id>` model IDs from Pi's
// documented models.json schema (providers.<provider>.models[].id). Only
// the `id` fields of the models arrays are read: `name` is a display
// string, and apiKey/baseUrl/headers and every other provider field are
// never parsed into a reportable value. Each id is vetted against the
// known credential values of the same document.
func piConfigModels(ctx context.Context, path string, tokens []string) []string {
	raw, ok := readBoundedBytes(ctx, path)
	if !ok {
		return nil
	}
	var cfg struct {
		Providers map[string]struct {
			Models []struct {
				ID string `json:"id"`
			} `json:"models"`
		} `json:"providers"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return nil
	}
	docTokens := credentialValuesInJSON(raw)
	all := append(append([]string{}, tokens...), docTokens...)
	var ids []string
	for provider, prov := range cfg.Providers {
		if provider == "" {
			continue
		}
		for _, m := range prov.Models {
			ids = vetModelID(ids, provider+"/"+m.ID, all)
		}
	}
	return ids
}
