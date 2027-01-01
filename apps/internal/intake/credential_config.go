package intake

// Issue #1193: local, read-only recognition of the Intake's actual startup
// model configuration and its credential. The recognition happens where the
// credential lives; only the redacted conclusion (protocol.CredentialUsage)
// is ever reported. Nothing here launches a model, sends a request or
// changes any business selection.
//
// Evidence rules, all conservative:
//
//   - Known facts come from the actual startup argv (the configured model
//     command is what actually launches) plus the same controlled CLI state
//     source the launches use (privateCLIStateNamesFor / privateCLISourceDir),
//     read with bounded reads. A value the evidence does not prove stays
//     empty (unknown), never guessed.
//   - A credential is identified only with explicit evidence: an API-key
//     field under the selected provider, or the CLI's own stable OAuth
//     account identifier. Access and refresh tokens are never account
//     identifiers. Files that are absent prove the binding has no
//     credential of its own (unconfigured); files that exist but cannot be
//     read or parsed leave recognition unknown (read-failed).
//   - The service identity follows the shared contract: a custom provider
//     endpoint canonicalizes into the identity; without endpoint evidence a
//     Pi provider is identified by its exact configured name as the
//     canonical builtin name — a local alias is never invented, so an
//     unresolvable service keeps the known facts and reports unknown
//     (service-unresolved).
//   - The subject material (the key itself) is local derivation input only.
//     It never enters any report, log or error, and this module holds no
//     serialization of it.

import (
	"encoding/json"
	"os"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// maxCredentialConfigBytes bounds every configuration read: a bigger file
// is not parseable evidence, it is an anomaly and stays read-failed.
const maxCredentialConfigBytes = 1 << 20 // 1 MiB

// credentialEvidence is the local recognition result. SubjectMaterial is
// the credential value itself (the API key or the stable account
// identifier) and exists only in memory as the derivation input; it is
// never logged, serialized or reported. State is one of the
// protocol.CredentialState* values.
type credentialEvidence struct {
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

// intakeSelector is the launch selector parsed from the actual startup argv:
// which model and which Pi provider the launch explicitly selects. Both are
// unknown when the argv names neither.
type intakeSelector struct {
	model    string
	provider string
}

// parseIntakeSelector parses the trusted startup argv before any `--`
// positional separator. `-m`/`--model` select the model and Pi's
// `--provider` selects the provider, in both split and `=` forms. Codex
// options start after its `exec` subcommand. Nothing is invented: a flag
// without a value selects nothing.
func parseIntakeSelector(cli string, argv []string) intakeSelector {
	start := 1
	if cli == intakeNativeCodex {
		start = 2 // "codex exec ..."
	}
	var sel intakeSelector
	readValue := func(flag, arg string, i *int) string {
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
	for i := start; i < len(argv); i++ {
		if argv[i] == "--" {
			break
		}
		if v := readValue("--model", argv[i], &i); v != "" {
			sel.model = v
			continue
		}
		if v := readValue("-m", argv[i], &i); v != "" {
			sel.model = v
			continue
		}
		if cli == intakeNativePi {
			if v := readValue("--provider", argv[i], &i); v != "" {
				sel.provider = v
			}
		}
	}
	return sel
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

// recognizeIntakeCredential recognizes the Intake's actual startup model
// configuration and its credential from the configured launch argv and the
// controlled CLI state source. It is read-only and never launches anything.
func recognizeIntakeCredential(argv []string) credentialEvidence {
	cli := nativeCLIFor(argv)
	if cli == "" {
		return credentialEvidence{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnsupported}
	}
	sel := parseIntakeSelector(cli, argv)
	names, ok := privateCLIStateNamesFor(cli)
	if !ok {
		return credentialEvidence{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnsupported}
	}
	src, err := privateCLISourceDir(cli, names)
	if err != nil {
		// The controlled configuration source could not be resolved: no
		// recognition ran.
		return credentialEvidence{CLI: cli, State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonReadFailed}
	}
	switch cli {
	case intakeNativePi:
		return recognizePiCredential(sel, src)
	case intakeNativeCodex:
		return recognizeCodexCredential(sel, src)
	case intakeNativeClaude:
		return recognizeClaudeCredential(sel, src)
	}
	return credentialEvidence{CLI: cli, State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonUnsupported}
}

// credentialEvidenceWith fills the CLI/model facts shared by every CLI and
// applies the fixed provider-label shape: a configured provider whose label
// does not pass the wire shape stays unknown rather than being transformed.
func credentialEvidenceWith(cli, model, provider string) (credentialEvidence, bool) {
	ev := credentialEvidence{CLI: cli, Model: model, State: protocol.CredentialStateUnknown}
	if provider != "" {
		if !protocol.ValidCredentialProvider(provider) {
			return ev, false
		}
		ev.Provider = provider
	}
	return ev, true
}

// recognizePiCredential recognizes the Pi binding: the selector provider
// (launch argv, else the documented settings.json default) and the model
// (launch argv, else defaultModel). Credential evidence is the selected
// provider's auth.json entry, else its models.json apiKey. A models.json
// baseUrl turns the provider into a custom service with endpoint evidence;
// without one the exact configured provider name is the canonical builtin
// name — never a transformed alias.
func recognizePiCredential(sel intakeSelector, src string) credentialEvidence {
	ev, ok := credentialEvidenceWith(intakeNativePi, sel.model, sel.provider)
	if !ok {
		ev.State = protocol.CredentialStateUnknown
		ev.Reason = protocol.CredentialReasonUnrecognized
		return ev
	}
	provider := sel.provider
	model := sel.model
	// Bounded reads of the controlled source. Read failures leave the
	// facts known and recognition read-failed; an absent file is a fact.
	var settings piSettings
	if raw, missing, failed := boundedReadFile(src + "/settings.json"); failed {
		ev.Reason = protocol.CredentialReasonReadFailed
		return ev
	} else if !missing && json.Unmarshal(raw, &settings) != nil {
		ev.Reason = protocol.CredentialReasonReadFailed
		return ev
	}
	if provider == "" {
		provider = strings.TrimSpace(settings.DefaultProvider)
	}
	if model == "" {
		model = strings.TrimSpace(settings.DefaultModel)
	}
	ev.Model = model
	if provider == "" {
		// Nothing selects a provider: the binding provably has no
		// credential of its own.
		ev.State = protocol.CredentialStateUnconfigured
		return ev
	}
	if !protocol.ValidCredentialProvider(provider) {
		// The label shape cannot cross the wire; keep the facts, mark the
		// rest unknown. The provider label stays unset, never transformed.
		ev.Provider = ""
		ev.State = protocol.CredentialStateUnknown
		ev.Reason = protocol.CredentialReasonUnrecognized
		return ev
	}
	ev.Provider = provider

	var providers piModelsConfig
	modelsFailed := false
	if raw, missing, failed := boundedReadFile(src + "/models.json"); failed {
		modelsFailed = true
	} else if !missing && json.Unmarshal(raw, &providers) != nil {
		modelsFailed = true
	}
	prov := providers.Providers[provider]

	// Endpoint evidence first: it decides the service identity.
	service := protocol.ServiceIdentity{}
	if strings.TrimSpace(prov.BaseURL) != "" {
		service = protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: provider, BaseURL: strings.TrimSpace(prov.BaseURL)}
	} else {
		service = protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: provider}
	}

	// Credential evidence: auth.json entry for the provider, else the
	// models.json apiKey.
	authFailed := false
	var auth map[string]piAuthEntry
	if raw, missing, failed := boundedReadFile(src + "/auth.json"); failed {
		authFailed = true
	} else if !missing {
		if json.Unmarshal(raw, &auth) != nil {
			authFailed = true
		}
	}
	entry, hasEntry := auth[provider]
	if key, ok := credentialKeyMaterial(entry, prov.APIKey); ok && key != "" {
		ev.State = protocol.CredentialStateIdentified
		ev.Service = service
		ev.Subject = protocol.CredentialSubjectAPIKey
		ev.material = key
		return ev
	}
	if authFailed || modelsFailed {
		// A configuration file that should hold the credential exists but
		// could not be read or parsed: recognition could not conclude.
		ev.State = protocol.CredentialStateUnknown
		ev.Reason = protocol.CredentialReasonReadFailed
		return ev
	}
	if !hasEntry && strings.TrimSpace(prov.APIKey) == "" {
		// No credential entry exists for the selected provider anywhere:
		// provably unconfigured.
		ev.State = protocol.CredentialStateUnconfigured
		return ev
	}
	// A credential of an unrecognized shape exists (OAuth tokens, an entry
	// without a documented key field, a "!command" template that must never
	// be executed, or a template variable that is not set): keep the facts,
	// stay unknown.
	ev.State = protocol.CredentialStateUnknown
	ev.Reason = protocol.CredentialReasonUnrecognized
	return ev
}

// credentialKeyMaterial picks the API key evidence: the auth.json entry's
// documented key field first, then the models.json provider apiKey. Empty
// fields are not evidence. The second return is false when the value is a
// credential template that recognition must not evaluate.
func credentialKeyMaterial(entry piAuthEntry, fallback string) (string, bool) {
	for _, v := range []string{entry.Key, entry.APIKey, entry.AccKey} {
		if v != "" {
			return resolveCredentialTemplate(strings.TrimSpace(v))
		}
	}
	return resolveCredentialTemplate(strings.TrimSpace(fallback))
}

// credentialTemplateCommand marks Pi's "!command" key template form. Its
// value is only produced by running an arbitrary command, which recognition
// must never do: such a credential stays unknown/unrecognized.
const credentialTemplateCommand = "!command"

// resolveCredentialTemplate resolves Pi's documented key templates exactly
// the way the actual launch resolves them: a whole-value "$VAR" or
// "${VAR}" reads the local environment; anything else is verbatim. It
// returns ("", false) for the "!command" form and for a template whose
// variable is unset or empty — the credential cannot be identified without
// inventing material, so recognition reports unknown/unrecognized instead.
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
	value, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(value) == "" {
		return "", false
	}
	return strings.TrimSpace(value), true
}

// codexAuthConfig is the bounded shape of Codex's auth.json: the API-key
// credential field and the documented stable account identifier inside
// tokens. Access and refresh tokens are never read.
type codexAuthConfig struct {
	APIKey string `json:"OPENAI_API_KEY"`
	Tokens struct {
		AccountID string `json:"account_id"`
	} `json:"tokens"`
}

// recognizeCodexCredential recognizes Codex's binding: the API-key field of
// auth.json (builtin openai service), else the documented stable account
// identifier of an OAuth login. Without any evidence the binding is
// unconfigured; an unreadable auth.json stays read-failed.
func recognizeCodexCredential(sel intakeSelector, src string) credentialEvidence {
	ev, _ := credentialEvidenceWith(intakeNativeCodex, sel.model, "")
	var cfg codexAuthConfig
	raw, missing, failed := boundedReadFile(src + "/auth.json")
	switch {
	case failed:
		ev.State = protocol.CredentialStateUnknown
		ev.Reason = protocol.CredentialReasonReadFailed
		return ev
	case missing:
		ev.State = protocol.CredentialStateUnconfigured
		return ev
	case json.Unmarshal(raw, &cfg) != nil:
		ev.State = protocol.CredentialStateUnknown
		ev.Reason = protocol.CredentialReasonReadFailed
		return ev
	}
	if key := strings.TrimSpace(cfg.APIKey); key != "" {
		ev.State = protocol.CredentialStateIdentified
		ev.Service = protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "openai"}
		ev.Subject = protocol.CredentialSubjectAPIKey
		ev.material = key
		return ev
	}
	if account := strings.TrimSpace(cfg.Tokens.AccountID); account != "" {
		// The CLI's own stable account identifier: a reliable OAuth
		// identity, unlike any token.
		ev.State = protocol.CredentialStateIdentified
		ev.Service = protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "openai"}
		ev.Subject = protocol.CredentialSubjectOAuthAccount
		ev.material = account
		return ev
	}
	ev.State = protocol.CredentialStateUnconfigured
	return ev
}

// claudeEnvConfig is the bounded shape of Claude Code's settings.json env
// block: only the documented credential and endpoint selectors are read.
type claudeEnvConfig struct {
	Env struct {
		APIKey  string `json:"ANTHROPIC_API_KEY"`
		BaseURL string `json:"ANTHROPIC_BASE_URL"`
	} `json:"env"`
}

// recognizeClaudeCredential recognizes Claude Code's binding: an explicit
// API key in settings.json env (builtin anthropic, or a custom service when
// the env also names the endpoint), else an OAuth login. Claude Code's
// documented local credential store holds tokens only and exposes no stable
// account identifier, so an OAuth login stays unknown with the fixed
// no-account-evidence reason; an absent credential store is unconfigured.
func recognizeClaudeCredential(sel intakeSelector, src string) credentialEvidence {
	ev, _ := credentialEvidenceWith(intakeNativeClaude, sel.model, "")
	var cfg claudeEnvConfig
	raw, missing, failed := boundedReadFile(src + "/settings.json")
	switch {
	case failed:
		ev.State = protocol.CredentialStateUnknown
		ev.Reason = protocol.CredentialReasonReadFailed
		return ev
	case !missing:
		if json.Unmarshal(raw, &cfg) != nil {
			ev.State = protocol.CredentialStateUnknown
			ev.Reason = protocol.CredentialReasonReadFailed
			return ev
		}
	}
	if key := strings.TrimSpace(cfg.Env.APIKey); key != "" {
		ev.State = protocol.CredentialStateIdentified
		ev.Service = protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "anthropic"}
		if base := strings.TrimSpace(cfg.Env.BaseURL); base != "" {
			ev.Service = protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: "anthropic", BaseURL: base}
		}
		ev.Subject = protocol.CredentialSubjectAPIKey
		ev.material = key
		return ev
	}
	if _, missing, failed := boundedReadFile(src + "/.credentials.json"); failed {
		ev.State = protocol.CredentialStateUnknown
		ev.Reason = protocol.CredentialReasonReadFailed
		return ev
	} else if !missing {
		// An OAuth login exists; tokens are never account identifiers and
		// no stable account field is exposed.
		ev.State = protocol.CredentialStateUnknown
		ev.Reason = protocol.CredentialReasonNoAccountEvidence
		return ev
	}
	ev.State = protocol.CredentialStateUnconfigured
	return ev
}
