package credrecog

// Codex recognition (Issue #1193): the service and credential a Codex
// launch actually uses. Codex resolves its service from config.toml
// (`model_provider` plus the `[model_providers.<id>]` table), overridden by
// `--profile` sections and by repeatable `-c key=value` argv overrides; the
// credential comes from auth.json (API key, or the documented stable OAuth
// account identifier), or — through the managed launch's provisioning gate,
// which maps the host OPENAI_API_KEY into a fresh private auth.json only
// when no auth.json exists — from the documented OPENAI_API_KEY environment
// variable for a builtin openai service, or from the environment variable a
// custom provider's `env_key` names, resolved against the actual managed
// environment (closed allowlist; credential variables never propagate).
//
// config.toml is read with a bounded scanner over a strict TOML subset:
// comments, `[section]` headers, dotted `key = value` assignments with
// string, number or boolean scalar values. Anything outside the subset —
// multiline strings, arrays, inline tables, array-of-tables, quoted key
// segments — makes the file unrecognizable, and recognition stays
// read-failed instead of deriving a builtin identity from auth.json alone.
// Keys that could affect the actual service or authentication but are not
// in the recognized set (`model`, `model_provider`, profile service fields,
// and `name`/`base_url`/`env_key`/`wire_api` inside a provider table) also
// keep recognition unknown. Unrelated root-level keys and sections stay
// ignored.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// codexAuthConfig is the bounded shape of Codex's auth.json: the API-key
// credential field and the documented stable account identifier inside
// tokens. Access and refresh tokens are never read.
type codexAuthConfig struct {
	APIKey string `json:"OPENAI_API_KEY"`
	Tokens struct {
		AccountID string `json:"account_id"`
	} `json:"tokens"`
}

// codexTomlProfile is one `[profiles.<name>]` service selection.
type codexTomlProfile struct {
	model         string
	modelProvider string
}

// codexTomlProvider is one `[model_providers.<id>]` service definition. The
// recognized fields are exactly the ones that decide the service identity
// and its credential source.
type codexTomlProvider struct {
	name    string
	baseURL string
	envKey  string
	wireAPI string
}

// codexTomlDoc is the recognized subset of config.toml.
type codexTomlDoc struct {
	model         string
	modelProvider string
	// serviceAffecting marks a root-level configuration key that could
	// change the effective service or its authentication but is outside the
	// recognized set (Codex's documented profile selector and auth/endpoint
	// overrides). Recognition stays unknown instead of attributing a
	// binding the launch may resolve differently.
	serviceAffecting bool
	profiles         map[string]codexTomlProfile
	providers        map[string]codexTomlProvider
}

// readCodexConfig reads and scans the bounded config.toml subset. A missing
// file is a fact (empty document, no failure); any read error or a construct
// outside the recognized subset leaves recognition read-failed.
func readCodexConfig(path string) (codexTomlDoc, bool) {
	var empty codexTomlDoc
	raw, missing, failed := boundedReadFile(path)
	if failed {
		return empty, false
	}
	if missing {
		return codexTomlDoc{profiles: map[string]codexTomlProfile{}, providers: map[string]codexTomlProvider{}}, true
	}
	return scanCodexConfig(raw)
}

// codexBareKey reports whether s is a bare TOML key segment the scanner
// accepts: letters, digits, `_` and `-`. Quoted segments are outside the
// recognized subset.
func codexBareKey(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// codexKeyPath splits a dotted key into bare segments; ok is false for any
// quoted or empty segment.
func codexKeyPath(s string) ([]string, bool) {
	parts := strings.Split(s, ".")
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if !codexBareKey(p) {
			return nil, false
		}
		parts[i] = p
	}
	return parts, true
}

// scanCodexValue scans one TOML scalar value. It returns the string value
// with isString=true, a non-string scalar with isString=false, or ok=false
// when the value is outside the recognized subset (multiline strings,
// arrays, inline tables, dates).
func scanCodexValue(v string) (value string, isString, ok bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", false, false
	}
	switch v[0] {
	case '"', '\'':
		if strings.HasPrefix(v, `"""`) || strings.HasPrefix(v, "'''") {
			return "", false, false
		}
		quote := v[0]
		var b strings.Builder
		for i := 1; i < len(v); i++ {
			c := v[i]
			if quote == '"' && c == '\\' {
				if i+1 >= len(v) {
					return "", false, false
				}
				switch v[i+1] {
				case '"', '\\':
					b.WriteByte(v[i+1])
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				case 'r':
					b.WriteByte('\r')
				case 'b':
					b.WriteByte('\b')
				case 'f':
					b.WriteByte('\f')
				default:
					return "", false, false // \uXXXX and line-ending escapes stay unrecognized
				}
				i++
				continue
			}
			if c == quote {
				rest := strings.TrimSpace(v[i+1:])
				if rest != "" && !strings.HasPrefix(rest, "#") {
					return "", false, false // trailing value material
				}
				return b.String(), true, true
			}
			if c == '\n' {
				return "", false, false
			}
			b.WriteByte(c)
		}
		return "", false, false // unterminated string
	}
	// A bare scalar: number or boolean; anything else is outside the subset.
	if i := strings.IndexByte(v, '#'); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	switch v {
	case "true", "false":
		return "", false, true
	}
	for _, c := range v {
		if c >= '0' && c <= '9' || c == '_' || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E' || c == 'x' || c == 'o' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' {
			continue
		}
		return "", false, false
	}
	return "", false, true
}

// scanCodexConfig parses the recognized TOML subset of config.toml.
func scanCodexConfig(raw []byte) (codexTomlDoc, bool) {
	doc := codexTomlDoc{profiles: map[string]codexTomlProfile{}, providers: map[string]codexTomlProvider{}}
	assigned := map[string]bool{}
	section := []string{}
	sections := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if strings.HasPrefix(line, "[[") {
				return doc, false // array-of-tables is outside the subset
			}
			end := strings.IndexByte(line, ']')
			if end < 0 {
				return doc, false
			}
			if rest := strings.TrimSpace(line[end+1:]); rest != "" && !strings.HasPrefix(rest, "#") {
				return doc, false
			}
			path, ok := codexKeyPath(line[1:end])
			if !ok {
				return doc, false
			}
			key := strings.Join(path, ".")
			if sections[key] {
				return doc, false // redefined table
			}
			sections[key] = true
			section = path
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return doc, false
		}
		keyPath, ok := codexKeyPath(line[:eq])
		if !ok {
			return doc, false
		}
		value, isString, ok := scanCodexValue(line[eq+1:])
		if !ok {
			return doc, false
		}
		path := append(append([]string{}, section...), keyPath...)
		dotted := strings.Join(path, ".")
		if assigned[dotted] {
			return doc, false // duplicate assignment
		}
		assigned[dotted] = true
		if !applyCodexConfigPath(&doc, path, value, isString) {
			return doc, false
		}
	}
	return doc, true
}

// applyCodexConfigPath stores one recognized assignment. Recognized paths
// are exactly the ones that decide the service or its credential source;
// a string-typed value is required for them. Paths under other tables are
// ignored — they cannot affect this recognition's conclusion — except a
// nested path under profiles or model_providers itself, which stays
// unrecognized.
func applyCodexConfigPath(doc *codexTomlDoc, path []string, value string, isString bool) bool {
	if len(path) == 1 {
		switch path[0] {
		case "model":
			if !isString {
				return false
			}
			doc.model = strings.TrimSpace(value)
		case "model_provider":
			if !isString {
				return false
			}
			doc.modelProvider = strings.TrimSpace(value)
		default:
			// A root-level key that could change the effective service or its
			// authentication but is not in the recognized set keeps recognition
			// unknown — the launch may resolve a different binding than the
			// recognized evidence describes. Bounded to Codex's documented
			// auth/endpoint selectors; unrelated keys stay ignored.
			if isString {
				switch path[0] {
				case "profile", "chatgpt_base_url", "preferred_auth_method":
					doc.serviceAffecting = true
				}
			}
			return true
		}
		return true
	}
	if len(path) == 3 && path[0] == "profiles" {
		switch path[2] {
		case "model", "model_provider":
			if !isString {
				return false
			}
			p := doc.profiles[path[1]]
			if path[2] == "model" {
				p.model = strings.TrimSpace(value)
			} else {
				p.modelProvider = strings.TrimSpace(value)
			}
			doc.profiles[path[1]] = p
			return true
		}
		return false
	}
	if len(path) == 3 && path[0] == "model_providers" {
		switch path[2] {
		case "name", "base_url", "env_key", "wire_api":
			if !isString {
				return false
			}
			p := doc.providers[path[1]]
			switch path[2] {
			case "name":
				p.name = strings.TrimSpace(value)
			case "base_url":
				p.baseURL = strings.TrimSpace(value)
			case "env_key":
				p.envKey = strings.TrimSpace(value)
			case "wire_api":
				p.wireAPI = strings.TrimSpace(value)
			}
			doc.providers[path[1]] = p
			return true
		}
		return false
	}
	for _, head := range []string{"profiles", "model_providers"} {
		if len(path) > 1 && path[0] == head {
			return false
		}
	}
	return true
}

// recognizeCodexCredential recognizes Codex's binding: the effective
// service (argv `-c` override > selected profile > config.toml root > the
// builtin openai default) and the credential its source actually holds.
// Without any evidence the binding is unconfigured; a configuration that
// cannot be read or recognized stays read-failed — in particular a valid
// auth.json never derives a builtin openai identity while config.toml is
// unreadable.
func recognizeCodexCredential(sel selector, src string) Evidence {
	doc, ok := readCodexConfig(filepath.Join(src, "config.toml"))
	if !ok {
		return readFailedEvidence(NativeCodex)
	}
	if doc.serviceAffecting {
		// A configuration key outside the recognized set could change the
		// effective service or which credential governs: stay unknown
		// instead of attributing a binding the launch may resolve
		// differently.
		ev, _ := credentialEvidenceWith(NativeCodex, sel.model, "")
		return ev
	}

	// Apply the argv `-c` overrides over the scanned document, in order.
	var cModelProvider, cModel string
	profiles := make(map[string]codexTomlProfile, len(doc.profiles))
	for k, v := range doc.profiles {
		profiles[k] = v
	}
	providers := make(map[string]codexTomlProvider, len(doc.providers))
	for k, v := range doc.providers {
		providers[k] = v
	}
	for _, ov := range sel.overrides {
		if !ov.complete {
			ev, _ := credentialEvidenceWith(NativeCodex, sel.model, "")
			return ev // `-c` without a key=value pair: unrecognizable
		}
		switch {
		case ov.key == "model":
			cModel = ov.value
		case ov.key == "model_provider":
			cModelProvider = ov.value
		case strings.HasPrefix(ov.key, "model_providers."):
			rest, _ := strings.CutPrefix(ov.key, "model_providers.")
			parts := strings.Split(rest, ".")
			if len(parts) != 2 || !codexBareKey(parts[0]) {
				ev, _ := credentialEvidenceWith(NativeCodex, sel.model, "")
				return ev
			}
			p := providers[parts[0]]
			if !codexProviderField(parts[1], &p, ov.value) {
				ev, _ := credentialEvidenceWith(NativeCodex, sel.model, "")
				return ev
			}
			providers[parts[0]] = p
		case strings.HasPrefix(ov.key, "profiles."):
			rest, _ := strings.CutPrefix(ov.key, "profiles.")
			parts := strings.Split(rest, ".")
			if len(parts) != 2 || !codexBareKey(parts[0]) {
				ev, _ := credentialEvidenceWith(NativeCodex, sel.model, "")
				return ev
			}
			p := profiles[parts[0]]
			if !codexProfileField(parts[1], &p, ov.value) {
				ev, _ := credentialEvidenceWith(NativeCodex, sel.model, "")
				return ev
			}
			profiles[parts[0]] = p
		default:
			// An override recognition does not understand may change the
			// actual service or authentication: stay unknown.
			ev, _ := credentialEvidenceWith(NativeCodex, sel.model, "")
			return ev
		}
	}

	model := sel.model
	modelProvider := cModelProvider
	if sel.profile != "" {
		p, has := profiles[sel.profile]
		if !has {
			// The launch would start without the selected profile's
			// configuration: the evidence cannot describe the binding.
			ev, _ := credentialEvidenceWith(NativeCodex, sel.model, "")
			return ev
		}
		if modelProvider == "" {
			modelProvider = p.modelProvider
		}
		if model == "" {
			model = p.model
		}
	}
	if modelProvider == "" {
		modelProvider = doc.modelProvider
	}
	if modelProvider == "" {
		// Codex's documented default provider when nothing selects one.
		modelProvider = "openai"
	}
	if model == "" {
		model = cModel
	}
	if model == "" {
		model = doc.model
	}

	ev, _ := credentialEvidenceWith(NativeCodex, model, "")

	// auth.json is the stored credential source. While it cannot be read or
	// parsed, no conclusion is possible.
	var cfg codexAuthConfig
	rawA, missingA, failedA := boundedReadFile(filepath.Join(src, "auth.json"))
	if failedA {
		return readFailedEvidence(NativeCodex)
	}
	if !missingA && json.Unmarshal(rawA, &cfg) != nil {
		return readFailedEvidence(NativeCodex)
	}
	// The effective service: a provider table entry with endpoint evidence
	// is custom; the builtin default needs no table.
	var service protocol.ServiceIdentity
	prov, hasProv := providers[modelProvider]
	switch {
	case hasProv && strings.TrimSpace(prov.baseURL) != "":
		service = protocol.ServiceIdentity{Kind: protocol.ServiceCustom, Name: modelProvider, BaseURL: strings.TrimSpace(prov.baseURL)}
	case !hasProv && modelProvider == "openai":
		service = protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "openai"}
	}

	// The credential in its source's own order.
	material, subject := "", ""
	if hasProv && service.Kind == protocol.ServiceCustom {
		if envKey := strings.TrimSpace(prov.envKey); envKey != "" {
			// The custom provider's credential is the env_key variable Codex
			// reads from its own process environment. The managed launch
			// composes that environment from the closed allowlist, which
			// never carries a credential entry point, and no provisioner
			// maps a custom env_key into the private state
			// (provisionCodexEnvLogin writes only the builtin OPENAI_API_KEY
			// into auth.json). Resolve against the managed environment:
			// a host value for a name the allowlist does not carry is a
			// dormant credential, never one in effect.
			if v, ok := managedEnvValue(envKey); ok {
				material, subject = v, protocol.CredentialSubjectAPIKey
			}
		}
	} else if service.Kind == protocol.ServiceBuiltin {
		// Endpoint note: the ambient OPENAI_BASE_URL never reaches the managed
		// Codex CLI, so no recognition branch may attribute an endpoint effect
		// to it. The managed launch composes the child environment from the
		// allowlisted base environment only (team execution.go: procBaseEnv →
		// procenv.BaseEnv, which keeps just BaseEntry's allowlist) plus the
		// member additions and the CLICKVIBE_* tool endpoint — procenv's
		// allowlist explicitly excludes the provider prefixes (OPENAI_*,
		// ANTHROPIC_*, CODEX_*), and no provisioner writes a base URL into the
		// private state (provisionCodexEnvLogin maps only OPENAI_API_KEY into
		// auth.json). A base URL therefore exists only inside a config.toml
		// provider table, which the recognized subset above already carries.
		if key := strings.TrimSpace(cfg.APIKey); key != "" {
			material, subject = key, protocol.CredentialSubjectAPIKey
		} else if account := strings.TrimSpace(cfg.Tokens.AccountID); account != "" {
			// The CLI's own stable account identifier: a reliable OAuth
			// identity, unlike any token.
			material, subject = account, protocol.CredentialSubjectOAuthAccount
		} else if missingA {
			// auth.json is absent, so the provisioning gate is open: the launch
			// maps the host OPENAI_API_KEY into the fresh private auth.json
			// (provisionCodexEnvLogin) before Codex reads it — the provable
			// file injection. With auth.json present the gate stays shut and
			// the host value never reaches the CLI process.
			if v := strings.TrimSpace(os.Getenv("OPENAI_API_KEY")); v != "" {
				material, subject = v, protocol.CredentialSubjectAPIKey
			}
		}
	} else {
		// The service identity is unresolved (a provider table entry without
		// endpoint evidence, or an unknown provider). The known facts stay;
		// whether a credential exists is still reported truthfully — through
		// the same managed-environment rule as the builtin branch.
		if key := strings.TrimSpace(cfg.APIKey); key != "" {
			material = key
		} else if account := strings.TrimSpace(cfg.Tokens.AccountID); account != "" {
			material = account
		} else if missingA {
			material = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
		}
	}

	if material == "" {
		// Every credential source is demonstrably absent or empty.
		ev.State = protocol.CredentialStateUnconfigured
		ev.Reason = ""
		return ev
	}
	if service.Kind == "" {
		ev.State = protocol.CredentialStateUnknown
		ev.Reason = protocol.CredentialReasonServiceUnresolved
		return ev
	}
	if !credentialLabelsReportable(ev.Model, ev.Provider, material, []string{cfg.APIKey, cfg.Tokens.AccountID}) {
		return unrecognizedEvidence(ev)
	}
	ev.State = protocol.CredentialStateIdentified
	ev.Service = service
	ev.Subject = subject
	ev.material = material
	return ev
}

// codexProviderField applies one recognized `-c model_providers.<id>.<field>`
// override; an unrecognized field keeps recognition unknown.
func codexProviderField(field string, p *codexTomlProvider, value string) bool {
	switch field {
	case "name":
		p.name = strings.TrimSpace(value)
	case "base_url":
		p.baseURL = strings.TrimSpace(value)
	case "env_key":
		p.envKey = strings.TrimSpace(value)
	case "wire_api":
		p.wireAPI = strings.TrimSpace(value)
	default:
		return false
	}
	return true
}

// codexProfileField applies one recognized `-c profiles.<name>.<field>`
// override; an unrecognized field keeps recognition unknown.
func codexProfileField(field string, p *codexTomlProfile, value string) bool {
	switch field {
	case "model":
		p.model = strings.TrimSpace(value)
	case "model_provider":
		p.modelProvider = strings.TrimSpace(value)
	default:
		return false
	}
	return true
}
