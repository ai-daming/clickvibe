package node

// Issue #1079: shared bounded reads, bounded status-query capture and
// credential screening used by every per-CLI metadata probe
// (capabilities_cli_metadata_{claude,codex,pi}.go). Everything here is
// passive and bounded; nothing produced here holds raw output as a
// reportable value, only as screening material for known credentials.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ---------------------------------------------------------------------------
// bounded status queries

// statusQueryResult is the bounded outcome of one read-only CLI status
// query: its captured stdout/stderr (capped, for keyword/JSON judging only),
// the process outcome, and the query bound's own error (non-nil when the
// bound elapsed or the process could not be started — never a CLI answer).
// Raw output never leaves the probe process.
type statusQueryResult struct {
	stdout, stderr                 string
	stdoutOverflow, stderrOverflow bool
	err, attemptErr                error
}

// runStatusQuery runs one documented read-only CLI status query with the
// metadata query bound and WaitDelay, inheriting this process's
// environment (the CLI's own credential resolution). The executable and
// arguments are the trusted probed executable and fixed flag names/values.
func runStatusQuery(ctx context.Context, executable string, args ...string) statusQueryResult {
	ctx, cancel := context.WithTimeout(ctx, cliMetaQueryBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.WaitDelay = cliMetaQueryDelay
	stdout, stderr := &boundedWriter{max: cliMetaMaxStream}, &boundedWriter{max: cliMetaMaxStream}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Env = nil // inherit this process's environment: the CLI's own credential resolution
	err := cmd.Run()
	return statusQueryResult{
		stdout: stdout.buf.String(), stderr: stderr.buf.String(),
		stdoutOverflow: stdout.overflow, stderrOverflow: stderr.overflow,
		err: err, attemptErr: ctx.Err(),
	}
}

// ---------------------------------------------------------------------------
// known credential values

// credentialFieldNames are the JSON field names that hold credential
// material in the CLIs' documented local schemas (Pi auth.json/models.json
// apiKey/headers, Codex auth.json tokens, Claude settings env
// credentials). Their values are collected only to be screened out of
// any model candidate and are never otherwise used or reported.
var credentialFieldNames = map[string]bool{
	"apikey": true, "api_key": true, "key": true, "token": true, "access_token": true,
	"refresh_token": true, "id_token": true, "access": true, "refresh": true,
	"client_secret": true, "secret": true, "password": true, "authorization": true,
	"credential": true, "credentials": true, "bearer": true,
}

// jsonCredentialValues collects the string values held by
// credential-named fields anywhere in one bounded regular JSON document.
// Only values (never keys or paths) of credential-named fields are
// returned, for the vetting screen only.
func jsonCredentialValues(ctx context.Context, path string) []string {
	raw, ok := readBoundedBytes(ctx, path)
	if !ok {
		return nil
	}
	return credentialValuesInJSON(raw)
}

// credentialValuesInJSON collects credential-named string values from a
// JSON document's decoded tree.
func credentialValuesInJSON(raw []byte) []string {
	var doc any
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	var out []string
	collectCredentialValues(doc, &out)
	return out
}

// collectCredentialValues walks a decoded JSON tree collecting non-empty
// string values under credential-named keys (case-insensitive); maps
// under `headers` / `env` hold credentials in their values even when
// the inner key is not itself credential-named.
func collectCredentialValues(v any, out *[]string) {
	switch t := v.(type) {
	case map[string]any:
		for key, val := range t {
			lk := strings.ToLower(key)
			if s, ok := val.(string); ok {
				if credentialFieldNames[lk] || isCredentialName(key) {
					if trimmed := strings.TrimSpace(s); trimmed != "" {
						*out = append(*out, trimmed)
					}
				}
				continue
			}
			if lk == "headers" || lk == "env" {
				if m, ok := val.(map[string]any); ok {
					for _, hv := range m {
						if s, ok := hv.(string); ok {
							if trimmed := strings.TrimSpace(s); trimmed != "" {
								*out = append(*out, trimmed)
							}
						}
					}
					continue
				}
			}
			collectCredentialValues(val, out)
		}
	case []any:
		for _, el := range t {
			collectCredentialValues(el, out)
		}
	}
}

// isCredentialName reports whether an environment/field name looks like
// it holds a credential (API key, token, secret, password, credential).
func isCredentialName(key string) bool {
	up := strings.ToUpper(key)
	for _, frag := range []string{"API_KEY", "APIKEY", "AUTH_TOKEN", "ACCESS_TOKEN", "OAUTH_TOKEN", "REFRESH_TOKEN", "ID_TOKEN", "SECRET", "PASSWORD", "CREDENTIAL", "TOKEN"} {
		if strings.Contains(up, frag) {
			return true
		}
	}
	return false
}

// envCredentialValues returns the non-empty values of credential-named
// process environment variables. These are known credential values: they
// are never reported and screen any equal model candidate.
func envCredentialValues() []string {
	var out []string
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || value == "" {
			continue
		}
		if isCredentialName(key) {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

// envCredentialTokens collects the non-empty values of the process
// environment variables named by keys (a CLI's own documented credential
// variables).
func envCredentialTokens(keys []string) []string {
	var out []string
	for _, key := range keys {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// envAnySet reports whether any of the named process environment
// variables is non-empty.
func envAnySet(keys []string) bool {
	for _, key := range keys {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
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

// vetModelID appends id to acc if it passes the wire's logical model
// validation, is not a known credential value and is not already
// present. tokens are the known credential values (environment and
// same-document credential fields) that must never be reported.
func vetModelID(acc []string, id string, tokens []string) []string {
	id = strings.TrimSpace(id)
	if !p.ValidModelName(id) || looksLikeSecret(id) || isKnownCredential(id, tokens) || containsModel(acc, id) {
		return acc
	}
	if len(acc) >= cliMetaMaxModels {
		return acc
	}
	return append(acc, id)
}

// isKnownCredential reports whether candidate equals (or, for a longer
// known credential, contains) an actual known credential value.
func isKnownCredential(candidate string, tokens []string) bool {
	for _, token := range tokens {
		if token == "" {
			continue
		}
		if candidate == token {
			return true
		}
		if len(token) >= 8 && strings.Contains(candidate, token) {
			return true
		}
	}
	return false
}

// dedupeModelsWithTokens vets and dedupes a raw candidate list against
// the known credential values.
func dedupeModelsWithTokens(ids []string, tokens []string) []string {
	var out []string
	for _, id := range ids {
		out = vetModelID(out, id, tokens)
	}
	return out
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
