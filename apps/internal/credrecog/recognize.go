package credrecog

// Issue #1193: local, read-only recognition of an actual model launch
// configuration and its credential, shared by the Intake and the Runner. The recognition happens where the
// credential lives; only the redacted conclusion (protocol.CredentialUsage)
// is ever reported. Nothing here launches a model, sends a request or
// changes any business selection.
//
// Evidence rules, all conservative:
//
//   - Known facts come from the actual startup argv (the configured model
//     command is what actually launches) plus the same controlled CLI state
//     source the launches use (PrivateCLIStateNamesFor / PrivateCLISourceDir),
//     read with bounded reads. A value the evidence does not prove stays
//     empty (unknown), never guessed.
//   - The credential evidence order is exactly the order the launches
//     resolve (see procenv env login mapping), always read through the
//     actual managed launch environment: the model process starts from the
//     closed allowlisted base environment (team execution.go procBaseEnv →
//     procenv.BaseEnv; intake model.go modelEnvWithPath → procenv.BaseEnv),
//     so a host credential value reaches the CLI only through the launch's
//     own provisioning — the file/helper login provisioned into the private
//     state (procenv.ProvisionEnvLogin) or a configuration file the CLI
//     itself reads. A documented provider API-key variable never passes the
//     allowlist, so a host value that provisioning does not map is a dormant
//     credential: it never proves a credential in effect, a template that
//     references it never resolves, and Pi's own environment-variable
//     fallback sources never fire. The runtime key override, the stored
//     auth.json entry of the selected provider, the provisioned
//     environment key (auth.json absent — the provisioning gate), then the
//     models.json apiKey. A higher-precedence source that exists but
//     cannot be read blocks the
//     conclusion (read-failed) — it is never skipped in favour of a lower
//     one, and an OAuth entry never falls back to another API key.
//   - unconfigured is reserved for provable absence: every credential
//     source the binding could use is demonstrably absent or empty. A read
//     that is missing or a credential that cannot be confirmed stays
//     unknown with a fixed reason.
//   - Only a documented builtin provider may be reported as a builtin
//     service; any other name without endpoint evidence keeps the known
//     facts and stays unknown (service-unresolved). A custom endpoint
//     canonicalizes into the identity — a local alias is never invented.
//   - A model or provider label that carries credential material — it
//     equals the resolved credential, a local key/account value or a
//     documented API-key environment value — is filtered out: such a label
//     is never reported.
//   - The subject material (the key itself) is local derivation input only.
//     It never enters any report, log or error, and this module holds no
//     serialization of it.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// maxCredentialConfigBytes bounds every configuration read: a bigger file
// is not parseable evidence, it is an anomaly and stays read-failed.
const maxCredentialConfigBytes = 1 << 20 // 1 MiB

// Evidence is the local recognition result. SubjectMaterial is
// the credential value itself (the API key or the stable account
// identifier) and exists only in memory as the derivation input; it is
// never logged, serialized or reported. State is one of the
// protocol.CredentialState* values.
type Evidence struct {
	CLI      string
	Model    string
	Provider string // public service/Provider label, valid shape or empty
	State    string
	Reason   string // fixed protocol.CredentialReason*; only with State unknown
	Service  protocol.ServiceIdentity
	Subject  string // protocol.CredentialSubject*; only with State identified
	// subject material; intentionally unexported and never serialized.
	material string
}

// boundedReadFile reads a regular file with the credential configuration
// bound. A missing file is not a failure: it is a fact (ok=false, missing
// =true). Any other read error or an oversized file leaves recognition
// read-failed.
func boundedReadFile(path string) (data []byte, missing, failed bool) {
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, true, false
		}
		return nil, false, true
	}
	if !st.Mode().IsRegular() || st.Size() > maxCredentialConfigBytes {
		return nil, false, true
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false, true
	}
	return raw, false, false
}

// selector is the launch selector parsed from the actual startup argv:
// which model, which provider and which runtime credential override the
// launch explicitly selects. Anything the argv does not name stays empty.
type selector struct {
	model     string
	provider  string
	apiKey    string // runtime credential override (Pi --api-key), raw value
	profile   string // Codex -p/--profile value
	overrides []codexConfigOverride
}

// codexConfigOverride is one Codex `-c key=value` configuration override.
// complete is false when the argv carried a `-c` without a `key=value`
// pair; recognition must then stay unknown rather than guess the intent.
type codexConfigOverride struct {
	key      string
	value    string
	complete bool
}

// readValue reads one split or `=`-form flag value at argv[i]. A value that
// is another flag selects nothing.
func readSelectorValue(flag, arg string, argv []string, i *int) string {
	if v, ok := strings.CutPrefix(arg, flag+"="); ok {
		return strings.TrimSpace(v)
	}
	if arg == flag && *i+1 < len(argv) {
		v := strings.TrimSpace(argv[*i+1])
		if v != "" && !strings.HasPrefix(v, "-") {
			*i++
			return v
		}
	}
	return ""
}

// parseIntakeSelector parses the trusted startup argv before any `--`
// positional separator. Pi: `-m`/`--model`/`--models` select the model —
// in the documented `provider/id[:effort]` form they also name the
// provider, exactly as the launch mapping resolves — and `--provider`
// selects the provider directly; `--api-key` is the runtime credential
// override. Codex options start after its `exec` subcommand: `--model`,
// `-p`/`--profile` and repeatable `-c key=value` overrides. Nothing is
// invented: a flag without a value selects nothing.
func parseIntakeSelector(cli string, argv []string) selector {
	start := 1
	if cli == NativeCodex {
		start = 2 // "codex exec ..."
	}
	var sel selector
	for i := start; i < len(argv); i++ {
		if argv[i] == "--" {
			break
		}
		if v := readSelectorValue("--model", argv[i], argv, &i); v != "" {
			sel.model = v
			continue
		}
		if v := readSelectorValue("-m", argv[i], argv, &i); v != "" {
			sel.model = v
			continue
		}
		if cli == NativePi {
			if v := readSelectorValue("--provider", argv[i], argv, &i); v != "" {
				sel.provider = v
				continue
			}
			if v := readSelectorValue("--models", argv[i], argv, &i); v != "" {
				sel.model = v
				continue
			}
			if v := readSelectorValue("--api-key", argv[i], argv, &i); v != "" {
				sel.apiKey = v
				continue
			}
		}
		if cli == NativeCodex {
			if v := readSelectorValue("--profile", argv[i], argv, &i); v != "" {
				sel.profile = v
				continue
			}
			if v := readSelectorValue("-p", argv[i], argv, &i); v != "" {
				sel.profile = v
				continue
			}
			for _, flag := range []string{"-c", "--config"} {
				if v := readSelectorValue(flag, argv[i], argv, &i); v != "" {
					sel.overrides = append(sel.overrides, parseCodexOverride(v))
				}
			}
		}
	}
	// Pi's documented model pattern: the first `provider/id` form names the
	// provider the launch restricts itself to (same resolution as the
	// launch mapping). The argv `--provider` flag keeps precedence.
	if cli == NativePi && sel.provider == "" {
		pattern := strings.SplitN(sel.model, ",", 2)[0]
		if provider, _, ok := strings.Cut(pattern, "/"); ok {
			sel.provider = strings.TrimSpace(provider)
		}
	}
	return sel
}

// parseCodexOverride splits one `-c key=value` argument. A surrounding
// quote layer on the value is stripped; a `-c` without an `=` stays
// incomplete and recognition treats it as unrecognizable.
func parseCodexOverride(v string) codexConfigOverride {
	key, value, ok := strings.Cut(v, "=")
	ov := codexConfigOverride{key: strings.TrimSpace(key), complete: ok}
	if ok {
		value = strings.TrimSpace(value)
		if unquoted, had := stripOneQuoteLayer(value); had {
			value = unquoted
		}
		ov.value = value
	}
	return ov
}

// stripOneQuoteLayer removes one matching layer of surrounding double or
// single quotes. The bool reports whether a complete layer was present.
func stripOneQuoteLayer(v string) (string, bool) {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1], true
	}
	return v, false
}

// piModelLabel reduces Pi's documented `provider/id[:effort]` model form to
// the logical model ID the report can carry: a trailing `:<effort>` suffix
// is thinking effort, not part of the model ID.
func piModelLabel(pattern string) string {
	model := strings.TrimSpace(strings.SplitN(pattern, ",", 2)[0])
	if _, effort, ok := strings.Cut(model, ":"); ok && effort != "" && !strings.Contains(effort, "/") {
		model = strings.TrimSuffix(model, ":"+effort)
	}
	return strings.TrimSpace(model)
}

// Recognize recognizes the Intake's actual startup model
// configuration and its credential from the configured launch argv and the
// controlled CLI state source. It is read-only and never launches anything.
func Recognize(argv []string) Evidence {
	cli := NativeCLIFor(argv)
	if cli == "" {
		return Evidence{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnsupported}
	}
	sel := parseIntakeSelector(cli, argv)
	names, ok := PrivateCLIStateNamesFor(cli)
	if !ok {
		return Evidence{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnsupported}
	}
	src, err := PrivateCLISourceDir(cli, names)
	if err != nil {
		// The controlled configuration source could not be resolved: no
		// recognition ran.
		return Evidence{CLI: cli, State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonReadFailed}
	}
	switch cli {
	case NativePi:
		return recognizePiCredential(sel, src)
	case NativeCodex:
		return recognizeCodexCredential(sel, src)
	case NativeClaude:
		return recognizeClaudeCredential(sel, src)
	}
	return Evidence{CLI: cli, State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnsupported}
}

// RecognizeIn recognizes the actual credential in effect for one real
// launch or call against ITS OWN private CLI state directory — the copy the
// launcher provisioned (Team member state, Intake per-call cli-state copy or
// durable conversation generation) — instead of the ambient host source
// PrivateCLISourceDir resolves. It runs after provisioning, so the provisioned
// file login is what gets recognized. The evidence rules are exactly
// Recognize's: the same argv selector parse, the same bounded reads against
// the given directory (its layout mirrors the source: auth.json, settings.json
// and the rest sit directly inside), the same conservative conclusions — a
// directory that cannot serve the CLI's configuration sources reads as
// read-failed, a credential that cannot be confirmed stays unknown with a
// fixed reason, and no credential material ever leaves as a label. Read-only;
// never launches anything.
func RecognizeIn(argv []string, stateDir string) Evidence {
	cli := NativeCLIFor(argv)
	if cli == "" {
		return Evidence{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnsupported}
	}
	if _, ok := PrivateCLIStateNamesFor(cli); !ok {
		return Evidence{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnsupported}
	}
	if stateDir == "" {
		// The launch never recorded where its own private state lives: no
		// recognition ran, and nothing about it is guessed.
		return Evidence{CLI: cli, State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonReadFailed}
	}
	if !filepath.IsAbs(stateDir) {
		return Evidence{CLI: cli, State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonReadFailed}
	}
	sel := parseIntakeSelector(cli, argv)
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

// credentialEvidenceWith fills the CLI/model facts shared by every CLI and
// applies the fixed label shapes: a configured provider whose label does
// not pass the wire shape stays unknown rather than being transformed, and
// a model label outside the logical model ID shape is dropped (empty =
// unknown) while recognition continues. A label that carries credential
// material — it equals a documented API-key environment value — is never
// reported: the whole evidence becomes unknown/unrecognized with the
// labels cleared.
func credentialEvidenceWith(cli, model, provider string) (Evidence, bool) {
	ev := Evidence{CLI: cli, Model: model, State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnrecognized}
	if model != "" && !protocol.ValidIdentityModel(model) {
		ev.Model = ""
	}
	if provider != "" && !protocol.ValidCredentialProvider(provider) {
		ev.Provider = ""
		return ev, false
	}
	if procenv.CredentialEnvMaterial(ev.Model) || procenv.CredentialEnvMaterial(provider) {
		ev.Model, ev.Provider = "", ""
		return ev, false
	}
	ev.Provider = provider
	return ev, true
}

// readFailedEvidence is the shared read-failed conclusion: recognition ran
// but a required configuration source could not be read or parsed, so it
// could not conclude.
func readFailedEvidence(cli string) Evidence {
	return Evidence{CLI: cli, State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonReadFailed}
}

// unrecognizedEvidence clears every label: the evidence carried credential
// material in a reportable position, so nothing about it may be shown.
func unrecognizedEvidence(ev Evidence) Evidence {
	ev.Model, ev.Provider = "", ""
	ev.State = protocol.CredentialStateUnknown
	ev.Reason = protocol.CredentialReasonUnrecognized
	ev.Service = protocol.ServiceIdentity{}
	ev.Subject = ""
	ev.material = ""
	return ev
}

// credentialLabelsReportable applies the secret-safety filter over the
// resolved labels: a model or provider label that equals the credential
// material, one of the other local credential values, or a documented
// API-key environment value must never be reported.
func credentialLabelsReportable(model, provider, material string, localKeys []string) bool {
	secret := func(v string) bool {
		if v == "" {
			return false
		}
		if v == material {
			return true
		}
		for _, k := range localKeys {
			if k != "" && v == k {
				return true
			}
		}
		return procenv.CredentialEnvMaterial(v)
	}
	return !secret(model) && !secret(provider)
}

// piProviderConfig is one provider entry of Pi's documented models.json:
// only the fields recognition needs. apiKey is the credential material and
// stays local; baseUrl is the endpoint evidence of a custom service.
type piProviderConfig struct {
	APIKey  string `json:"apiKey"`
	BaseURL string `json:"baseUrl"`
}

// piModelsConfig is the bounded shape of Pi's models.json.
type piModelsConfig struct {
	Providers map[string]piProviderConfig `json:"providers"`
}

// piSettings is the bounded shape of Pi's settings.json defaults.
type piSettings struct {
	DefaultProvider string `json:"defaultProvider"`
	DefaultModel    string `json:"defaultModel"`
}

// piAuthEntry is one provider entry of Pi's auth.json, in the documented
// schema: an API credential carries a key field; an OAuth credential
// carries tokens, which are never account identifiers. Only an explicitly
// account-named field could serve as a stable OAuth account identifier, and
// none is documented, so OAuth entries stay without account evidence.
type piAuthEntry struct {
	Type   string `json:"type"`
	Key    string `json:"key"`
	APIKey string `json:"api_key"`
	AccKey string `json:"apiKey"`
}

// piAuthKeyField returns the entry's documented API-key field value, if one
// is present. Empty fields are not evidence.
func piAuthKeyField(entry piAuthEntry) string {
	for _, v := range []string{entry.Key, entry.APIKey, entry.AccKey} {
		if v != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// piAuthIsOAuth reports whether the entry's type names an OAuth login. Such
// an entry never falls back to another provider's API key: tokens are not
// account identifiers and no account field is documented.
func piAuthIsOAuth(entry piAuthEntry) bool {
	t := strings.ToLower(strings.TrimSpace(entry.Type))
	return t != "" && t != "api" && t != "api_key"
}

// envCredential reports whether the provider has a documented API-key
// environment variable whose value the launch provisioning would map (the
// host value the same process reads, exactly what provisionPiEnvLogin
// consumes). It is only consulted behind the provisioning gate — auth.json
// absent — never as a standalone source.
func envCredential(provider string) bool {
	return envKeyValue(provider) != ""
}

// envKeyValue returns the provider's documented API-key environment value
// the launch provisioning maps, trimmed; an undocumented provider or an
// empty value yields "". This is deliberately the host process value:
// provisionPiEnvLogin reads exactly this value in this same process and
// writes it into the fresh private auth.json when the provisioning gate is
// open, so it is the provable file injection the managed launch applies —
// never an inherited process environment (the closed allowlist keeps
// provider credential variables out of the CLI process).
func envKeyValue(provider string) string {
	envKey, documented := procenv.PiProviderEnvKey(provider)
	if !documented {
		return ""
	}
	return strings.TrimSpace(os.Getenv(envKey))
}

// managedEnvValue resolves an environment variable the way the actual
// managed launch resolves it: the model process starts from the closed
// allowlisted base environment (team execution.go procBaseEnv →
// procenv.BaseEnv; intake model.go modelEnvWithPath → procenv.BaseEnv), so
// a host value reaches the CLI only when procenv.BaseEntry allows the name.
// Documented credential variables never pass, and what the launch appends
// on top (member directories, CLI state keys, the CLICKVIBE_* tool
// endpoint) is task metadata, never credential material. A name the
// allowlist does not carry resolves to nothing — the host value is a
// dormant credential the launch never sees. A name the base environment
// carries but the launch rewrites when composing it (the proxy family:
// userinfo stripped, spelling canonicalized, credential-only values
// dropped) is equally unresolvable — the recognition process reads its own
// host value, not the one the managed child receives — so it too resolves
// to nothing and a reference to it stays unknown.
func managedEnvValue(name string) (string, bool) {
	if !procenv.BaseEntry(name) || procenv.RewrittenEntry(name) {
		return "", false
	}
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return "", false
	}
	return value, true
}

// recognizePiCredential recognizes the Pi binding. The provider comes from
// the launch argv (--provider, or the provider/id model pattern), else the
// documented settings.json default; the model the same way. Credential
// evidence follows the launch precedence: the runtime --api-key override,
// the selected provider's auth.json entry, then — when auth.json is absent,
// because the managed launch provisions it from the provider's documented
// API-key environment variable before Pi resolves any stored source — that
// environment variable, then the models.json apiKey. A models.json baseUrl
// turns the provider into a custom service with endpoint evidence; without
// one only a documented builtin provider may be reported as builtin — any
// other name keeps the facts and stays unknown (service-unresolved).
func recognizePiCredential(sel selector, src string) Evidence {
	var settings piSettings
	if sel.provider == "" || sel.model == "" {
		raw, missing, failed := boundedReadFile(filepath.Join(src, "settings.json"))
		if failed {
			return readFailedEvidence(NativePi)
		} else if !missing && json.Unmarshal(raw, &settings) != nil {
			return readFailedEvidence(NativePi)
		}
	}
	provider := sel.provider
	if provider == "" {
		provider = strings.TrimSpace(settings.DefaultProvider)
	}
	model := piModelLabel(sel.model)
	if model == "" {
		model = strings.TrimSpace(settings.DefaultModel)
	}
	ev, ok := credentialEvidenceWith(NativePi, model, provider)
	if !ok {
		return ev
	}

	// models.json carries the endpoint evidence and the apiKey fallback
	// source. While it cannot be read or parsed, neither can be confirmed:
	// recognition must not conclude — in particular it must not derive a
	// builtin identity from auth.json alone.
	rawM, missingM, failedM := boundedReadFile(filepath.Join(src, "models.json"))
	if failedM {
		return readFailedEvidence(NativePi)
	}
	var providers piModelsConfig
	if !missingM && json.Unmarshal(rawM, &providers) != nil {
		return readFailedEvidence(NativePi)
	}
	prov := providers.Providers[provider]

	// auth.json is the highest-precedence stored source. While it cannot be
	// read or parsed, the lower-precedence sources must not be guessed at.
	authPresent := false
	var auth map[string]piAuthEntry
	if sel.apiKey == "" {
		rawA, missingA, failedA := boundedReadFile(filepath.Join(src, "auth.json"))
		if failedA {
			return readFailedEvidence(NativePi)
		}
		if !missingA {
			authPresent = true
			if json.Unmarshal(rawA, &auth) != nil {
				return readFailedEvidence(NativePi)
			}
		}
	}

	if provider == "" {
		// Nothing selects a provider. The binding is provably unconfigured
		// only when no credential source could apply to an unnamed default:
		// no runtime override, no stored entry, no models.json apiKey, no
		// documented environment key. Anything else stays unknown.
		if sel.apiKey != "" || (authPresent && len(auth) > 0) {
			ev.Reason = protocol.CredentialReasonUnrecognized
			return ev
		}
		for _, p := range providers.Providers {
			if strings.TrimSpace(p.APIKey) != "" {
				ev.Reason = protocol.CredentialReasonUnrecognized
				return ev
			}
		}
		// No provider is selectable, so the launch provisioning maps nothing
		// and the closed allowlist keeps every provider key variable out of
		// the CLI process: the remaining sources are provably absent and the
		// binding is unconfigured. Host environment keys are dormant
		// credentials — they never prove otherwise.
		ev.State = protocol.CredentialStateUnconfigured
		ev.Reason = ""
		return ev
	}

	// Credential evidence in the launch precedence order. The managed
	// provisioning gate (procenv provisionPiEnvLogin) is the presence of
	// auth.json itself, not the presence of the selected provider's entry:
	// only a genuinely absent auth.json gets the documented environment key
	// provisioned into it, so only then does that key outrank the models.json
	// apiKey. With auth.json present the gate stays shut and no environment
	// source applies at all: Pi's own environment-variable fallbacks read the
	// CLI process environment, and the closed allowlist keeps every provider
	// key variable out of it — a host value that is not provisioned is a
	// dormant credential, never a source.
	material := ""
	if sel.apiKey != "" {
		resolved, ok := resolveCredentialTemplate(sel.apiKey)
		if !ok {
			return ev // unknown/unrecognized: the override cannot be confirmed
		}
		material = resolved
	} else if entry, hasEntry := auth[provider]; hasEntry {
		if key := piAuthKeyField(entry); key != "" {
			resolved, ok := resolveCredentialTemplate(key)
			if !ok {
				return ev
			}
			material = resolved
		} else if piAuthIsOAuth(entry) {
			// An OAuth login: tokens are never account identifiers and the
			// entry never falls back to another API key.
			ev.State = protocol.CredentialStateUnknown
			ev.Reason = protocol.CredentialReasonNoAccountEvidence
			return ev
		} else {
			return ev // an entry of an unrecognized shape
		}
	} else if !authPresent && envCredential(provider) {
		// auth.json is absent, so the managed launch provisions one from the
		// provider's documented API-key environment variable before Pi resolves
		// any stored source: under managed provisioning that key is the
		// credential in effect and outranks the models.json apiKey.
		material = envKeyValue(provider)
	} else if key := strings.TrimSpace(prov.APIKey); key != "" {
		resolved, ok := resolveCredentialTemplate(key)
		if !ok {
			return ev
		}
		material = resolved
	}

	if material == "" {
		// Every credential source the selected provider could use is
		// demonstrably absent or empty: provably unconfigured.
		ev.State = protocol.CredentialStateUnconfigured
		ev.Reason = ""
		return ev
	}

	// Endpoint evidence decides the service identity; only a documented
	// builtin provider may claim the builtin kind.
	var service protocol.ServiceIdentity
	if base := strings.TrimSpace(prov.BaseURL); base != "" {
		service = protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: provider, BaseURL: base}
	} else if procenv.PiDocumentedProvider(provider) {
		service = protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: provider}
	} else {
		// A local alias without endpoint evidence: no stable cross-device
		// identity. The known facts stay; no ID is invented.
		ev.State = protocol.CredentialStateUnknown
		ev.Reason = protocol.CredentialReasonServiceUnresolved
		return ev
	}

	if !credentialLabelsReportable(ev.Model, ev.Provider, material, piLocalKeyValues(auth, providers)) {
		return unrecognizedEvidence(ev)
	}
	ev.State = protocol.CredentialStateIdentified
	ev.Service = service
	ev.Subject = protocol.CredentialSubjectAPIKey
	ev.material = material
	return ev
}

// piLocalKeyValues collects the resolvable credential values of the read
// configuration (auth.json key fields and models.json apiKey entries) for
// the reportability filter. Template forms that cannot be resolved
// contribute nothing.
func piLocalKeyValues(auth map[string]piAuthEntry, providers piModelsConfig) []string {
	var keys []string
	for _, entry := range auth {
		if key := piAuthKeyField(entry); key != "" {
			if resolved, ok := resolveCredentialTemplate(key); ok {
				keys = append(keys, resolved)
			}
		}
	}
	for _, p := range providers.Providers {
		if key := strings.TrimSpace(p.APIKey); key != "" {
			if resolved, ok := resolveCredentialTemplate(key); ok {
				keys = append(keys, resolved)
			}
		}
	}
	return keys
}

// credentialTemplateCommand marks Pi's "!command" key template form. Its
// value is only produced by running an arbitrary command, which recognition
// must never do: such a credential stays unknown/unrecognized.
const credentialTemplateCommand = "!command"

// resolveCredentialTemplate resolves Pi's documented key templates exactly
// the way the actual launch resolves them: a whole-value "$VAR" or
// "${VAR}" is read by the CLI from its own process environment, which the
// managed launch composes from the closed allowlisted base environment —
// a variable it does not carry is unset there, whatever the host carries.
// It returns ("", false) for the "!command" form and for a template whose
// variable the managed environment does not carry or carries empty — the
// credential cannot be identified without inventing material, so
// recognition reports unknown/unrecognized instead.
func resolveCredentialTemplate(v string) (string, bool) {
	if strings.HasPrefix(v, credentialTemplateCommand) {
		return "", false
	}
	if !strings.HasPrefix(v, "$") {
		return v, true
	}
	name := strings.TrimPrefix(v, "$")
	if rest, ok := strings.CutPrefix(name, "{"); ok {
		if !strings.HasSuffix(rest, "}") {
			return "", false
		}
		name = strings.TrimSuffix(rest, "}")
	}
	if name == "" {
		return "", false
	}
	return managedEnvValue(name)
}

// claudeEnvConfig is the bounded shape of Claude Code's settings.json env
// block: only the documented credential and endpoint selectors are read.
type claudeEnvConfig struct {
	// apiKeyHelper is inspected only for its presence, exactly the own-login
	// test the launch provisioning applies; its command value is never
	// reported or executed.
	APIKeyHelper json.RawMessage `json:"apiKeyHelper"`
	Env          struct {
		APIKey    string `json:"ANTHROPIC_API_KEY"`
		AuthToken string `json:"ANTHROPIC_AUTH_TOKEN"`
		BaseURL   string `json:"ANTHROPIC_BASE_URL"`
	} `json:"env"`
}

// claudeSettingsHasOwnLogin applies the same own-login test the launch
// provisioning applies to a settings.json apiKeyHelper value: any value
// other than an empty one configures the file's own login.
func claudeSettingsHasOwnLogin(raw json.RawMessage) bool {
	v := string(raw)
	return v != "" && v != "null" && v != `""`
}

// recognizeClaudeCredential recognizes Claude Code's binding through the
// actual managed launch: the closed base environment keeps every
// ANTHROPIC_* variable out of the CLI process, so the credential in effect
// is either the settings.json evidence itself (the env block the CLI
// applies), the launch provisioning's own mapping of the host environment
// into the private state (provisionClaudeEnvLogin: the apiKeyHelper plus
// the api-key file, with the host routing written into the env block — a
// mapping without host routing leaves the source block, including its own
// ANTHROPIC_BASE_URL, intact in the provisioned copy), or
// a file login that governs. The order mirrors provisioning exactly: a
// settings.json that configures its own apiKeyHelper governs (recognition
// never executes the helper, so the binding stays unknown and the env
// block and the host environment are never attributed instead); an OAuth
// .credentials.json governs over any environment mapping; then the host
// environment counts only through the provisioning mapping — ANTHROPIC_API_KEY,
// or the gateway ANTHROPIC_AUTH_TOKEN together with usable ANTHROPIC_BASE_URL
// routing (ClaudeRoutingBaseURL), a token without routing staying unmapped
// (fail closed). When the mapping installs its helper next to a settings
// env block that carries its own key, which one governs is not documented:
// the binding stays unknown unless both carry the same value. A bearer
// token that governs on its own is credential material but never an
// API-key or account subject, so it stays unknown — with the one documented
// exception of Zhipu's official Claude Code setup: a settings env block
// whose sole login is ANTHROPIC_AUTH_TOKEN with ANTHROPIC_BASE_URL exactly
// the confirmed domestic Coding Plan Claude endpoint (BigModelAnthropicURL)
// carries the Zhipu API key, recognized as the API-key subject through the
// existing sink query.
// Claude Code's documented local credential store holds tokens only and
// exposes no stable account identifier, so an OAuth login stays unknown
// with the fixed no-account-evidence reason; when every credential source
// is provably absent the binding is unconfigured.
func recognizeClaudeCredential(sel selector, src string) Evidence {
	ev, _ := credentialEvidenceWith(NativeClaude, sel.model, "")
	raw, missing, failed := boundedReadFile(filepath.Join(src, "settings.json"))
	if failed {
		return readFailedEvidence(NativeClaude)
	}
	var cfg claudeEnvConfig
	if !missing && json.Unmarshal(raw, &cfg) != nil {
		return readFailedEvidence(NativeClaude)
	}
	if claudeSettingsHasOwnLogin(cfg.APIKeyHelper) {
		// The settings file configures its own apiKeyHelper login — exactly
		// the shape the launch provisioning treats as governing. Its output
		// is the live credential, but recognition cannot confirm it without
		// executing the helper, so nothing is attributed: the known facts
		// stay and the env block or process environment never substitute.
		ev.Reason = protocol.CredentialReasonUnrecognized
		return ev
	}
	_, missingC, failedC := boundedReadFile(filepath.Join(src, ".credentials.json"))
	if failedC {
		return readFailedEvidence(NativeClaude)
	} else if !missingC {
		// An OAuth login exists and governs over any environment mapping
		// (provisionClaudeEnvLogin returns before mapping); tokens are never
		// account identifiers and no stable account field is exposed.
		ev.Reason = protocol.CredentialReasonNoAccountEvidence
		return ev
	}
	settingsKey := strings.TrimSpace(cfg.Env.APIKey)
	settingsToken := strings.TrimSpace(cfg.Env.AuthToken)
	settingsBase := strings.TrimSpace(cfg.Env.BaseURL)

	// Mirror the provisioning mapping of the host environment
	// (provisionClaudeEnvLogin): the host values are the input the launch
	// itself reads in this process and writes into the private state — they
	// never reach the CLI process directly.
	hostKey := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))
	hostToken := strings.TrimSpace(os.Getenv("ANTHROPIC_AUTH_TOKEN"))
	base, baseConfigured, baseUsable := procenv.ClaudeRoutingBaseURL()
	mapped, mappedBase := "", ""
	if hostKey != "" || hostToken != "" {
		switch {
		case baseConfigured && !baseUsable:
			// The routing is configured but unusable: the login stays
			// unmapped and nothing is provisioned.
		case hostToken != "" && !baseConfigured:
			// Fail closed exactly as provisioning does: without routing the
			// token would reach the vendor default endpoint.
		default:
			mapped = hostKey
			if hostToken != "" && baseConfigured {
				mapped = hostToken
			}
			if baseUsable {
				mappedBase = base
			}
		}
	}
	localKeys := []string{hostKey, hostToken, settingsKey, settingsToken}
	switch {
	case mapped != "" && settingsKey != "" && mapped != settingsKey:
		// The provisioning-installed helper and the settings env block's own
		// key are two live logins whose precedence the CLI does not
		// document: nothing may be attributed instead.
		ev.Reason = protocol.CredentialReasonUnrecognized
		return ev
	case mapped != "":
		// The provisioned apiKeyHelper is the credential in effect — the
		// provable file injection — with the effective routing carried in
		// the env block (host routing, else the source block's own);
		// a settings bearer token alongside it keeps the binding
		// unknown (undocumented precedence), otherwise it is the sole login.
		if settingsToken != "" {
			ev.Reason = protocol.CredentialReasonUnrecognized
			return ev
		}
		// The endpoint the provisioned launch actually applies: the host
		// routing written by provisioning overrides the block; without host
		// routing the provisioned copy keeps the source settings.json env
		// block intact, so the block's own ANTHROPIC_BASE_URL is the endpoint
		// evidence in effect (envlogin.go writes the routing only when the
		// host carries one). An endpoint no source confirms stays builtin.
		baseURL := mappedBase
		if baseURL == "" {
			baseURL = settingsBase
		}
		service := protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "anthropic"}
		if baseURL != "" {
			service = protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: baseURL}
		}
		if !credentialLabelsReportable(ev.Model, ev.Provider, mapped, localKeys) {
			return unrecognizedEvidence(ev)
		}
		ev.State = protocol.CredentialStateIdentified
		ev.Service = service
		ev.Subject = protocol.CredentialSubjectAPIKey
		ev.material = mapped
		return ev
	case settingsKey != "":
		// The settings env block is the file evidence the CLI itself applies;
		// with nothing mapped the host endpoint value is scrubbed and only
		// the block's own endpoint counts. A bearer token next to the key
		// with a different value is a second live login whose precedence the
		// CLI does not document: nothing may be attributed instead. Equal
		// values are one credential.
		if settingsToken != "" && settingsToken != settingsKey {
			ev.Reason = protocol.CredentialReasonUnrecognized
			return ev
		}
		service := protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "anthropic"}
		if settingsBase != "" {
			service = protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: settingsBase}
		}
		if !credentialLabelsReportable(ev.Model, ev.Provider, settingsKey, localKeys) {
			return unrecognizedEvidence(ev)
		}
		ev.State = protocol.CredentialStateIdentified
		ev.Service = service
		ev.Subject = protocol.CredentialSubjectAPIKey
		ev.material = settingsKey
		return ev
	case settingsToken != "":
		// A bearer token on its own is credential material but is never an
		// API-key or account subject: recognition keeps the facts and stays
		// unknown. The one documented exception is Zhipu's official Claude
		// Code setup (https://docs.bigmodel.cn/cn/coding-plan/tool/claude):
		// the settings env block carries the Zhipu API key as
		// ANTHROPIC_AUTH_TOKEN together with
		// ANTHROPIC_BASE_URL=https://open.bigmodel.cn/api/anthropic, the
		// confirmed domestic Coding Plan Claude endpoint. Only when the
		// settings token is the sole login candidate and the block's own
		// routing is exactly that confirmed endpoint does the token ride as
		// the API-key subject through the existing sink query; any other
		// endpoint — a third-party gateway, a lookalike, the Coding Plan
		// OpenAI URL, or no endpoint evidence at all (the builtin Anthropic
		// default) — keeps the binding unknown, and a generic bearer never
		// becomes an API key.
		base := strings.TrimSuffix(settingsBase, "/")
		if base != BigModelAnthropicURL {
			ev.Reason = protocol.CredentialReasonUnrecognized
			return ev
		}
		if !credentialLabelsReportable(ev.Model, ev.Provider, settingsToken, localKeys) {
			return unrecognizedEvidence(ev)
		}
		ev.State = protocol.CredentialStateIdentified
		ev.Service = protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: settingsBase}
		ev.Subject = protocol.CredentialSubjectAPIKey
		ev.material = settingsToken
		return ev
	}
	ev.State = protocol.CredentialStateUnconfigured
	ev.Reason = ""
	return ev
}
