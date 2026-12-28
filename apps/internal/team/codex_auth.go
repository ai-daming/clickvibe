package team

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultCodexOAuthIssuer = "https://auth.openai.com"
	codexOAuthRefreshLead   = 10 * time.Minute
	codexOAuthFallbackAge   = 6 * time.Hour
	codexOAuthHTTPTimeout   = 20 * time.Second
	codexAuthMaxBytes       = 1 << 20 // 1 MiB safety cap for auth.json
)

// Package-level hooks for deterministic unit testing.
var (
	codexAuthNow         = time.Now
	codexAuthRefreshLead = codexOAuthRefreshLead
	codexAuthHTTPClient  = &http.Client{
		Timeout: codexOAuthHTTPTimeout,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
		},
	}
)

func isCodexCLI(argv []string) bool {
	return nativeCLIFor(argv) == nativeCLICodex
}

func codexHostDir() (string, error) {
	src := os.Getenv("CODEX_HOME")
	if src == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		src = filepath.Join(home, ".codex")
	}
	if !filepath.IsAbs(src) {
		return "", fmt.Errorf("CODEX_HOME must be absolute")
	}
	return src, nil
}

type codexAuthDoc struct {
	raw          map[string]any
	tokens       map[string]any
	apiKey       string
	accessToken  string
	idToken      string
	refreshToken string
	issuer       string
	clientID     string
	lastRefresh  time.Time
	hasLastRef   bool
	accessExp    time.Time
	hasAccessExp bool
}

func parseCodexAuthDoc(data []byte) (*codexAuthDoc, error) {
	if len(data) == 0 || len(data) > codexAuthMaxBytes {
		return nil, errors.New("invalid auth.json size")
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return nil, errors.New("malformed auth.json")
	}
	doc := &codexAuthDoc{raw: raw}
	if s, ok := raw["OPENAI_API_KEY"].(string); ok {
		doc.apiKey = strings.TrimSpace(s)
	}
	if lr, ok := raw["last_refresh"].(string); ok && strings.TrimSpace(lr) != "" {
		if ts, err := parseRFC3339Flexible(lr); err == nil {
			doc.lastRefresh = ts
			doc.hasLastRef = true
		}
	}
	if tokMap, ok := raw["tokens"].(map[string]any); ok && tokMap != nil {
		doc.tokens = tokMap
		if s, ok := tokMap["access_token"].(string); ok {
			doc.accessToken = strings.TrimSpace(s)
		}
		if s, ok := tokMap["id_token"].(string); ok {
			doc.idToken = strings.TrimSpace(s)
		}
		if s, ok := tokMap["refresh_token"].(string); ok {
			doc.refreshToken = strings.TrimSpace(s)
		}
		if prov, ok := tokMap["oauth_provenance"].(map[string]any); ok && prov != nil {
			if s, ok := prov["issuer"].(string); ok {
				doc.issuer = strings.TrimSpace(s)
			}
			if s, ok := prov["client_id"].(string); ok {
				doc.clientID = strings.TrimSpace(s)
			}
		}
	}
	if doc.accessToken != "" {
		if claims, err := decodeJWTPayload(doc.accessToken); err == nil {
			if exp, ok := jwtNumericTime(claims["exp"]); ok {
				doc.accessExp = exp
				doc.hasAccessExp = true
			}
			if doc.clientID == "" {
				if cid, ok := claims["client_id"].(string); ok {
					doc.clientID = strings.TrimSpace(cid)
				}
			}
			if doc.issuer == "" {
				if iss, ok := claims["iss"].(string); ok {
					doc.issuer = strings.TrimSpace(iss)
				}
			}
		}
	}
	return doc, nil
}

func (d *codexAuthDoc) isOAuth() bool {
	return d != nil && d.apiKey == "" && d.refreshToken != ""
}

func (d *codexAuthDoc) needsRefresh(now time.Time) bool {
	if !d.isOAuth() {
		return false
	}
	if d.accessToken == "" {
		return true
	}
	if d.hasAccessExp {
		return !now.Add(codexAuthRefreshLead).Before(d.accessExp)
	}
	if d.hasLastRef {
		return now.Sub(d.lastRefresh) >= codexOAuthFallbackAge
	}
	return false
}

func (d *codexAuthDoc) isNewerThan(other *codexAuthDoc) bool {
	if d == nil || !d.isOAuth() || d.accessToken == "" {
		return false
	}
	if other == nil {
		return true
	}
	if d.hasLastRef && other.hasLastRef {
		if d.lastRefresh.After(other.lastRefresh) {
			return true
		}
		if other.lastRefresh.After(d.lastRefresh) {
			return false
		}
	} else if d.hasLastRef && !other.hasLastRef {
		return true
	}
	if d.hasAccessExp && other.hasAccessExp {
		if d.accessExp.After(other.accessExp) {
			return true
		}
		if other.accessExp.After(d.accessExp) {
			return false
		}
	} else if d.hasAccessExp && !other.hasAccessExp {
		return true
	}
	return false
}

func parseRFC3339Flexible(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts, nil
	}
	return time.Parse(time.RFC3339, s)
}

func decodeJWTPayload(tok string) (map[string]any, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[1] == "" {
		return nil, errors.New("not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		// Fall back to padded URL encoding if present.
		raw, err = base64.URLEncoding.DecodeString(parts[1])
		if err != nil {
			return nil, err
		}
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, err
	}
	return claims, nil
}

func jwtNumericTime(v any) (time.Time, bool) {
	switch n := v.(type) {
	case float64:
		if n > 0 {
			return time.Unix(int64(n), 0).UTC(), true
		}
	case json.Number:
		if i, err := n.Int64(); err == nil && i > 0 {
			return time.Unix(i, 0).UTC(), true
		}
	}
	return time.Time{}, false
}

func withCodexAuthLock(codexDir, fallbackLockDir string, fn func() error) error {
	lockPath := filepath.Join(codexDir, ".clickvibe-auth.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil && fallbackLockDir != "" {
		lockPath = filepath.Join(fallbackLockDir, ".clickvibe-codex-auth.lock")
		f, err = os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	}
	if err != nil {
		return fn()
	}
	defer f.Close()
	if err := lockStateFile(f); err != nil {
		return fn()
	}
	defer unlockStateFile(f)
	return fn()
}

func writeAuthFileAtomic(path string, data []byte) error {
	return writePrivateFileAtomic(path, ".auth.json.tmp-*", data)
}

func writePrivateFileAtomic(path, pattern string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// prepareCodexOAuth checks host ~/.codex/auth.json before launching a sandboxed
// codex CLI. When using OAuth (no OPENAI_API_KEY) and the access token is
// expired or nearing expiry, it refreshes serially under an inter-process flock
// and atomically updates the host auth.json so sandboxed read-only runs neither
// race nor lose rotated refresh tokens.
//
// It returns a redacted single-line diagnostic only when a refresh was needed
// and failed; host auth.json is never modified on failure.
func prepareCodexOAuth(ctx context.Context, argv []string, fallbackLockDir string) string {
	if !isCodexCLI(argv) {
		return ""
	}
	codexDir, err := codexHostDir()
	if err != nil {
		return ""
	}
	authPath := filepath.Join(codexDir, "auth.json")
	data, err := os.ReadFile(authPath)
	if err != nil {
		return ""
	}
	doc, err := parseCodexAuthDoc(data)
	if err != nil || !doc.needsRefresh(codexAuthNow()) {
		return ""
	}

	var diag string
	_ = withCodexAuthLock(codexDir, fallbackLockDir, func() error {
		// Re-read after acquiring the lock: another concurrent Runner/Team may
		// have already refreshed auth.json while we waited.
		freshData, err := os.ReadFile(authPath)
		if err != nil {
			return err
		}
		freshDoc, err := parseCodexAuthDoc(freshData)
		if err != nil || !freshDoc.needsRefresh(codexAuthNow()) {
			return nil
		}
		updated, err := refreshCodexOAuthDoc(ctx, freshDoc, codexAuthNow())
		if err != nil {
			diag = "codex oauth pre-refresh failed: " + redactCodexAuthError(err.Error(), freshDoc)
			return err
		}
		if err := writeAuthFileAtomic(authPath, updated); err != nil {
			diag = "codex oauth pre-refresh write failed: " + redactSecrets(oneLine(err.Error()))
			return err
		}
		return nil
	})
	return diag
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

func refreshCodexOAuthDoc(ctx context.Context, doc *codexAuthDoc, now time.Time) ([]byte, error) {
	issuer := strings.TrimRight(doc.issuer, "/")
	if issuer == "" {
		issuer = defaultCodexOAuthIssuer
	}
	tokenURL := issuer + "/oauth/token"

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", doc.refreshToken)
	if doc.clientID != "" {
		form.Set("client_id", doc.clientID)
	}

	reqCtx := ctx
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := codexAuthHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}

	var tr oauthTokenResponse
	_ = json.Unmarshal(body, &tr)
	if resp.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(tr.Error)
		if tr.ErrorDesc != "" {
			if detail != "" {
				detail += ": " + tr.ErrorDesc
			} else {
				detail = tr.ErrorDesc
			}
		}
		if detail == "" {
			detail = strings.TrimSpace(oneLine(string(body)))
		}
		if detail == "" {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, detail)
	}
	if strings.TrimSpace(tr.AccessToken) == "" {
		return nil, errors.New("oauth response missing access_token")
	}

	// Update in place on the parsed map to preserve all existing fields.
	if doc.tokens == nil {
		doc.tokens = map[string]any{}
		doc.raw["tokens"] = doc.tokens
	}
	doc.tokens["access_token"] = strings.TrimSpace(tr.AccessToken)
	if strings.TrimSpace(tr.IDToken) != "" {
		doc.tokens["id_token"] = strings.TrimSpace(tr.IDToken)
	}
	if strings.TrimSpace(tr.RefreshToken) != "" {
		doc.tokens["refresh_token"] = strings.TrimSpace(tr.RefreshToken)
	}
	doc.raw["last_refresh"] = now.UTC().Format(time.RFC3339Nano)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc.raw); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// stateAuthDigest is the content digest used as the rotation baseline of a
// freshly prepared private state auth.json.
func stateAuthDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// readPrivateStateAuth reads a private state auth.json without following a
// final reparse point and within the auth.json size cap. The private state
// directory is written by the CLI process, so its content is untrusted.
func readPrivateStateAuth(path string) ([]byte, error) {
	f, err := openReadNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, codexAuthMaxBytes+1))
}

// syncBackCodexOAuth checks whether a sandboxed codex run replaced the
// temporary stateDir/auth.json symlink with a regular file (indicating codex
// rotated its OAuth tokens mid-session). If the new file is valid and newer
// than the host auth.json, it atomically syncs it back under the shared flock
// before the temporary directory is removed.
//
// createdDigest is the content digest of the state auth.json as installed by
// privateCLI, captured before the model ran ("" when the platform cannot
// capture one). Only state content that changed during the run is considered
// a rotation: an untouched copy never syncs back, no matter what happened to
// the host input meanwhile. On Unix the symlink check below already reports
// the untouched case, so the digest only gates the Windows copies.
func syncBackCodexOAuth(argv []string, stateDir, fallbackLockDir, createdDigest string) string {
	if stateDir == "" || !isCodexCLI(argv) {
		return ""
	}
	stateAuth := filepath.Join(stateDir, "auth.json")
	info, err := os.Lstat(stateAuth)
	if err != nil {
		return ""
	}
	// If it is still a symlink (normal case when no in-sandbox write occurred),
	// nothing was rotated inside stateDir.
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return ""
	}
	stateData, err := readPrivateStateAuth(stateAuth)
	if err != nil {
		return ""
	}
	// An unchanged state copy says nothing was rotated in this run, even
	// when the host input has since been deleted, corrupted or switched to
	// another account: writing it back would resurrect stale credentials.
	if createdDigest != "" && stateAuthDigest(stateData) == createdDigest {
		return ""
	}
	stateDoc, err := parseCodexAuthDoc(stateData)
	if err != nil || !stateDoc.isOAuth() || stateDoc.accessToken == "" {
		return ""
	}

	codexDir, err := codexHostDir()
	if err != nil {
		return ""
	}
	hostAuth := filepath.Join(codexDir, "auth.json")

	var diag string
	_ = withCodexAuthLock(codexDir, fallbackLockDir, func() error {
		var hostDoc *codexAuthDoc
		if hostData, err := os.ReadFile(hostAuth); err == nil {
			if parsed, perr := parseCodexAuthDoc(hostData); perr == nil {
				hostDoc = parsed
			}
		}
		if !stateDoc.isNewerThan(hostDoc) {
			return nil
		}
		if err := writeAuthFileAtomic(hostAuth, stateData); err != nil {
			diag = "codex oauth sync-back failed: " + redactSecrets(oneLine(err.Error()))
			return err
		}
		return nil
	})
	return diag
}

func redactCodexAuthError(msg string, doc *codexAuthDoc) string {
	if doc != nil {
		for _, secret := range []string{doc.accessToken, doc.refreshToken, doc.idToken, doc.apiKey} {
			if len(secret) >= 8 {
				msg = strings.ReplaceAll(msg, secret, "[redacted]")
			}
		}
	}
	msg = redactSecrets(oneLine(msg))
	if len(msg) > 240 {
		msg = msg[:240] + "…"
	}
	return msg
}

// codexAuthFailureNote extracts a concise, high-signal diagnosis when codex
// fails due to an expired/reused OAuth refresh token, so huge prompt echoes on
// stderr do not bury the actual cause behind upstream truncation.
func codexAuthFailureNote(rawArgv []string, causeSource string) string {
	if !isCodexCLI(rawArgv) {
		return ""
	}
	low := strings.ToLower(causeSource)
	switch {
	case strings.Contains(low, "refresh token was already used"):
		return "codex oauth refresh failed: refresh token was already used; please re-run `codex login` on the host"
	case strings.Contains(low, "failed to refresh token") && strings.Contains(low, "unauthorized"):
		return "codex oauth refresh failed: unauthorized; please re-run `codex login` on the host"
	default:
		return ""
	}
}
