package node

// Issue #1079: bounded, local, passive per-CLI metadata discovery for
// claude / codex / pi. This file answers exactly two questions per CLI —
// "is it configured/logged in" and "which logical model IDs does local
// evidence prove" — and nothing else. Availability and sandbox
// launchability are separate observations (owned by the composition
// wave); the configured host path itself is never reported here or
// anywhere else on the wire.
//
// Observation rules, shared with capabilities_probe.go and
// capabilities_login.go:
//
//   - Everything is passive: reading this Runner's own CLI configuration
//     files and running the CLIs' own documented, read-only status
//     queries. No login, no token refresh (pi auth check runs with
//     --no-refresh), no model invocation, no network model request, no
//     writes. Raw file contents and command output never leave the probe
//     process.
//   - Every read is bounded: regular files only, a fixed per-file size
//     cap, an overall context bound, and short per-command bounds with
//     WaitDelay so a stuck child can never hang the heartbeat loop.
//   - Only conclusions travel, never evidence: auth states are the fixed
//     protocol.Auth* values and models are vetted logical IDs. A model ID
//     is kept only if it passes the wire's logical-name validation and a
//     conservative secret-shape filter, so a credential value that
//     accidentally sits in a model field can never be reported.
//   - Failures degrade, never guess: a missing or unreadable config
//     yields an empty model list and an unknown (or, where a CLI's own
//     query answers explicitly, missing) auth state with a fixed reason.
//     No error text, path, URL, account or environment value is produced.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// cliMetaBound bounds one whole metadata pass per CLI. It stays below
	// the heartbeat cadence; exceeding it degrades the affected answers
	// to unknown/empty, never to a guess.
	cliMetaBound = 8 * time.Second
	// cliMetaMaxFile caps one configuration file read. Real CLI config
	// files are far smaller; anything larger is not trusted as evidence.
	cliMetaMaxFile = 1 << 20
	// cliMetaMaxModels caps the reported model list per CLI.
	cliMetaMaxModels = 64
)

// piAuthBound bounds one `pi auth check` query. It is a variable so tests
// can shrink the bound to exercise the timeout path quickly.
var (
	// piAuthBound bounds one `pi auth check` query. It is a variable so
	// tests can shrink the bound to exercise the timeout path quickly.
	piAuthBound = 5 * time.Second
)

// probeCLIModelMetadata observes one AI CLI's auth/config state and the
// model list local evidence proves, for the CLI named by cli (a trusted
// protocol CLI identifier) launched as executable. The returned auth
// pointer is never nil; an absent or unconclusive observation reads as
// unknown with a fixed reason. The returned model list holds only vetted
// logical model IDs (possibly empty); nil and empty are equivalent. The
// call is bounded by cliMetaBound on top of whatever ctx already carries.
func probeCLIModelMetadata(ctx context.Context, cli, executable string) (*p.CLIToolAuth, []string) {
	ctx, cancel := context.WithTimeout(ctx, cliMetaBound)
	defer cancel()
	switch cli {
	case p.CLIToolClaude:
		return probeClaudeMetadata(ctx)
	case p.CLIToolCodex:
		return probeCodexMetadata(ctx, executable)
	case p.CLIToolPi:
		return probePiMetadata(ctx, executable)
	}
	unknown := &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeUnsupported}
	return unknown, nil
}

// ---------------------------------------------------------------------------
// claude

// claudeConfigDir resolves Claude Code's configuration directory: the
// documented CLAUDE_CONFIG_DIR override, else ~/.claude.
func claudeConfigDir() string {
	if d := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// probeClaudeMetadata observes Claude's auth and models from local
// evidence only. Claude Code documents no read-only auth-status query
// this build can parse, so the auth conclusion comes from the documented
// credential file: on Linux Claude Code stores credentials in
// `<config-dir>/.credentials.json`, and the file's presence (a stat,
// never a read — its content is a credential) is explicit evidence of a
// configured login. On macOS the credentials live in the login keychain,
// where an absent file proves nothing, so absence stays unknown rather
// than missing. Models: only the configured default model from
// `<config-dir>/settings.json` is local evidence; no static catalog is
// invented here.
func probeClaudeMetadata(ctx context.Context) (*p.CLIToolAuth, []string) {
	dir := claudeConfigDir()
	auth := &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeUnsupported}
	if dir != "" && boundedStatIsRegular(ctx, filepath.Join(dir, ".credentials.json")) {
		auth = &p.CLIToolAuth{State: p.AuthConfigured}
	}
	var models []string
	if dir != "" {
		var settings struct {
			Model string `json:"model"`
		}
		if readBoundedJSON(ctx, filepath.Join(dir, "settings.json"), &settings) {
			models = vetModelIDs(models, settings.Model)
		}
	}
	return auth, models
}

// ---------------------------------------------------------------------------
// codex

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
// documented read-only status query (`codex login status`, already
// implemented and judged in probeCodexLogin) and its models from local
// evidence: the configured default model in `config.toml` and the model
// IDs cached in `models_cache.json`.
func probeCodexMetadata(ctx context.Context, executable string) (*p.CLIToolAuth, []string) {
	auth := mapLoginToAuth(probeCodexLogin(ctx, executable))
	var models []string
	if dir := codexHomeDir(); dir != "" {
		models = vetModelIDs(models, codexConfigDefaultModel(ctx, filepath.Join(dir, "config.toml")))
		models = append(models, codexCacheModels(ctx, filepath.Join(dir, "models_cache.json"))...)
		models = dedupeModels(models)
	}
	return auth, models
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

// codexConfigDefaultModel extracts the top-level `model = "…"` default
// from Codex's config.toml, stopping at the first section header so a
// per-profile model under `[profiles.x]` is never mistaken for the
// launch default. Parse errors and foreign shapes yield nothing.
func codexConfigDefaultModel(ctx context.Context, path string) string {
	lines := readBoundedLines(ctx, path)
	inSection := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inSection = true
			continue
		}
		if inSection || trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if _, value, ok := cutTOMLString(trimmed, "model"); ok {
			return value
		}
	}
	return ""
}

// cutTOMLString reports whether line assigns key = "value" and returns
// the value.
func cutTOMLString(line, key string) (string, string, bool) {
	name, rest, found := strings.Cut(line, "=")
	if !found || strings.TrimSpace(name) != key {
		return "", "", false
	}
	value := strings.TrimSpace(rest)
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		inner := value[1 : len(value)-1]
		if !strings.ContainsAny(inner, "\\\n\r") {
			return key, inner, true
		}
	}
	return "", "", false
}

// codexCacheModels extracts model IDs from Codex's models_cache.json.
// The cache is third-party CLI state whose exact shape may evolve, so the
// parser accepts only the plausible JSON shapes — an array of strings or
// of objects carrying id/slug/name, or an object holding such a list
// under "models" or "entries" — and every extracted string must still
// pass the shared vetting before it is reported.
func codexCacheModels(ctx context.Context, path string) []string {
	raw, ok := readBoundedBytes(ctx, path)
	if !ok {
		return nil
	}
	var ids []string
	// Shape 1: a bare array (of strings or objects).
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err == nil {
		ids = cacheEntryIDs(arr)
	} else {
		// Shape 2: an object with the list under a known key.
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err == nil {
			for _, key := range []string{"models", "entries"} {
				if list, ok := obj[key]; ok {
					var arr []json.RawMessage
					if err := json.Unmarshal(list, &arr); err == nil {
						ids = append(ids, cacheEntryIDs(arr)...)
					}
					break
				}
			}
		}
	}
	return dedupeModels(ids)
}

// cacheEntryIDs pulls the id/slug/name out of JSON array elements.
func cacheEntryIDs(arr []json.RawMessage) []string {
	var ids []string
	for _, el := range arr {
		var s string
		if err := json.Unmarshal(el, &s); err == nil {
			ids = append(ids, s)
			continue
		}
		var obj struct {
			ID   string `json:"id"`
			Slug string `json:"slug"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(el, &obj); err == nil {
			ids = append(ids, obj.ID, obj.Slug, obj.Name)
		}
	}
	return ids
}

// ---------------------------------------------------------------------------
// pi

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

// probePiMetadata observes Pi's auth through the CLI's own documented,
// read-only readiness query (`pi auth check --no-refresh`, which prints
// only ready/not_ready/invalid and never a credential) and its models
// from local evidence: `models.json` provider model IDs (reported as the
// namespaced `<provider>/<id>` Pi itself uses) and the configured
// `defaultModel` from `settings.json`.
func probePiMetadata(ctx context.Context, executable string) (*p.CLIToolAuth, []string) {
	auth := probePiAuth(ctx, executable)
	var models []string
	if dir := piAgentDir(); dir != "" {
		models = piConfigModels(ctx, filepath.Join(dir, "models.json"))
		var settings struct {
			DefaultModel string `json:"defaultModel"`
		}
		if readBoundedJSON(ctx, filepath.Join(dir, "settings.json"), &settings) {
			models = vetModelIDs(models, settings.DefaultModel)
		}
	}
	return auth, dedupeModels(models)
}

// piAuthStateVerdicts maps `pi auth check` exit codes onto the auth
// vocabulary: 0 ready → configured, 1 not_ready → missing, 2 invalid (or
// any other nonzero exit with the keyword) → missing, because in every
// failing case the actionable conclusion for the Server is that this
// provider has no usable stored credential and needs re-auth. A start
// failure, an exceeded bound, or output without the expected keyword is
// never trusted and stays unknown/probe-failed.
func probePiAuth(ctx context.Context, executable string) *p.CLIToolAuth {
	unknown := &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeFailed}
	if strings.TrimSpace(executable) == "" {
		return unknown
	}
	ctx, cancel := context.WithTimeout(ctx, piAuthBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "auth", "check", "--no-refresh")
	cmd.WaitDelay = time.Second
	stdout, stderr := &boundedWriter{max: loginStatusMaxStream}, &boundedWriter{max: loginStatusMaxStream}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Env = nil // inherit this process's environment: Pi's own credential resolution
	err := cmd.Run()
	if stdout.overflow || stderr.overflow {
		return unknown
	}
	out := strings.ToLower(stdout.buf.String() + "\n" + stderr.buf.String())
	switch {
	case err == nil && strings.Contains(out, "ready") && !strings.Contains(out, "not_ready"):
		return &p.CLIToolAuth{State: p.AuthConfigured}
	case err != nil && strings.Contains(out, "not_ready"):
		return &p.CLIToolAuth{State: p.AuthMissing}
	case err != nil && strings.Contains(out, "invalid"):
		return &p.CLIToolAuth{State: p.AuthMissing}
	}
	return unknown
}

// piConfigModels extracts `<provider>/<id>` model IDs from Pi's
// models.json. Only the models arrays are read; apiKey, baseUrl and every
// other provider field are never parsed into a reportable value.
func piConfigModels(ctx context.Context, path string) []string {
	var cfg struct {
		Providers map[string]struct {
			Models []struct {
				ID string `json:"id"`
			} `json:"models"`
		} `json:"providers"`
	}
	if !readBoundedJSON(ctx, path, &cfg) {
		return nil
	}
	var ids []string
	for provider, prov := range cfg.Providers {
		if provider == "" {
			continue
		}
		for _, m := range prov.Models {
			ids = append(ids, provider+"/"+m.ID)
		}
	}
	return ids
}

// ---------------------------------------------------------------------------
// shared bounded reads and vetting

// boundedStatIsRegular reports whether path exists as a regular file.
// The content is never read and the path is never reported.
func boundedStatIsRegular(ctx context.Context, path string) bool {
	if err := ctx.Err(); err != nil {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return true
}

// readBoundedBytes reads at most cliMetaMaxFile bytes of a regular file;
// anything else — missing, non-regular, oversized, or an exceeded bound —
// yields not-ok, never an error text.
func readBoundedBytes(ctx context.Context, path string) ([]byte, bool) {
	if !boundedStatIsRegular(ctx, path) {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	buf := make([]byte, cliMetaMaxFile+1)
	n, err := f.Read(buf)
	if err != nil && n == 0 {
		return nil, false
	}
	if n > cliMetaMaxFile {
		return nil, false
	}
	return buf[:n], true
}

// readBoundedJSON unmarshals a bounded regular file into v.
func readBoundedJSON(ctx context.Context, path string, v any) bool {
	raw, ok := readBoundedBytes(ctx, path)
	if !ok {
		return false
	}
	return json.Unmarshal(raw, v) == nil
}

// readBoundedLines reads a bounded text file as lines.
func readBoundedLines(ctx context.Context, path string) []string {
	raw, ok := readBoundedBytes(ctx, path)
	if !ok {
		return nil
	}
	return strings.Split(string(raw), "\n")
}

// vetModelIDs appends id to acc if it passes the wire's logical model
// validation and the secret-shape filter, and it is not already present.
func vetModelIDs(acc []string, ids ...string) []string {
	for _, id := range ids {
		if !p.ValidModelName(id) || looksLikeSecret(id) || containsModel(acc, id) {
			continue
		}
		if len(acc) >= cliMetaMaxModels {
			break
		}
		acc = append(acc, id)
	}
	return acc
}

// dedupeModels vets and dedupes a raw candidate list.
func dedupeModels(ids []string) []string {
	var out []string
	return vetModelIDs(out, ids...)
}

// containsModel reports membership in a short list.
func containsModel(ids []string, id string) bool {
	for _, have := range ids {
		if have == id {
			return true
		}
	}
	return false
}

// secretShaped matches credential-value shapes a stray string in a model
// field must never be reported as: provider API key prefixes and long
// opaque hex/base64url blobs.
var secretShaped = regexp.MustCompile(`^(sk-|ak-|ghp_|github_pat_|xox[baprs]-)`)

// looksLikeSecret is the conservative second filter behind the wire's
// logical-name validation: a long uninterrupted secret-shaped blob (a
// 32+ character hex or base64url run, or a known key prefix) is dropped
// even where it would technically pass as a model name.
func looksLikeSecret(id string) bool {
	if secretShaped.MatchString(id) {
		return true
	}
	for _, run := range strings.Split(id, "-") {
		if len(run) >= 40 {
			return true
		}
	}
	if hexRun(id) >= 32 {
		return true
	}
	return false
}

// hexRun returns the longest run of hex digits in id.
func hexRun(id string) int {
	best, cur := 0, 0
	for _, r := range id {
		if r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F' {
			cur++
			if cur > best {
				best = cur
			}
		} else {
			cur = 0
		}
	}
	return best
}
