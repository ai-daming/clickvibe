package team

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockJSONResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewBufferString(body)),
	}
}

func makeTestJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr, err := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	pay, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(hdr) + "." +
		base64.RawURLEncoding.EncodeToString(pay) + ".sig"
}

func writeTestCodexAuth(t *testing.T, path string, doc map[string]any) {
	t.Helper()
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareCodexOAuthSkipsFreshAndAPIKey(t *testing.T) {
	var hits atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		return mockJSONResponse(http.StatusOK, `{}`), nil
	})}

	origClient := codexAuthHTTPClient
	origNow := codexAuthNow
	t.Cleanup(func() {
		codexAuthHTTPClient = origClient
		codexAuthNow = origNow
	})
	codexAuthHTTPClient = client
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	codexAuthNow = func() time.Time { return now }

	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)

	// 1. Fresh JWT (expires in 45m > 10m lead): must skip refresh.
	freshJWT := makeTestJWT(t, map[string]any{"exp": now.Add(45 * time.Minute).Unix(), "client_id": "cid-1"})
	writeTestCodexAuth(t, filepath.Join(codexHome, "auth.json"), map[string]any{
		"auth_mode":      "chatgpt",
		"OPENAI_API_KEY": nil,
		"tokens": map[string]any{
			"access_token":  freshJWT,
			"refresh_token": "rt_old_secret_12345678",
			"oauth_provenance": map[string]any{
				"issuer":    "https://auth.example.test",
				"client_id": "cid-1",
			},
		},
		"last_refresh": now.Add(-10 * time.Minute).Format(time.RFC3339Nano),
	})

	if diag := prepareCodexOAuth(context.Background(), []string{"/usr/local/bin/codex", "exec"}, t.TempDir()); diag != "" {
		t.Fatalf("expected no diagnostic for fresh token, got %q", diag)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 oauth hits for fresh token, got %d", hits.Load())
	}

	// 2. OPENAI_API_KEY mode even with expired JWT: must skip refresh.
	expiredJWT := makeTestJWT(t, map[string]any{"exp": now.Add(-5 * time.Minute).Unix()})
	writeTestCodexAuth(t, filepath.Join(codexHome, "auth.json"), map[string]any{
		"auth_mode":      "apikey",
		"OPENAI_API_KEY": "sk-test-static-key",
		"tokens": map[string]any{
			"access_token":  expiredJWT,
			"refresh_token": "rt_ignored_12345678",
			"oauth_provenance": map[string]any{
				"issuer": "https://auth.example.test",
			},
		},
	})
	if diag := prepareCodexOAuth(context.Background(), []string{"codex", "exec"}, t.TempDir()); diag != "" {
		t.Fatalf("expected no diagnostic for API key mode, got %q", diag)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 oauth hits for API key mode, got %d", hits.Load())
	}

	// 3. Non-codex CLI: must skip refresh.
	if diag := prepareCodexOAuth(context.Background(), []string{"claude", "-p"}, t.TempDir()); diag != "" {
		t.Fatalf("expected no diagnostic for non-codex CLI, got %q", diag)
	}
}

func TestPrepareCodexOAuthConcurrentRefreshOnceAndPreservesFields(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	newJWT := makeTestJWT(t, map[string]any{"exp": now.Add(2 * time.Hour).Unix(), "client_id": "cid-1"})

	var hits atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://auth.example.test/oauth/token" || r.Method != http.MethodPost {
			return mockJSONResponse(http.StatusNotFound, `{}`), nil
		}
		if err := r.ParseForm(); err != nil {
			return mockJSONResponse(http.StatusBadRequest, `{}`), nil
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt_old_secret_12345678" || r.Form.Get("client_id") != "cid-1" {
			return mockJSONResponse(http.StatusBadRequest, `{}`), nil
		}
		hits.Add(1)
		// Slight delay to force concurrent callers to contend on flock.
		time.Sleep(50 * time.Millisecond)
		payload, _ := json.Marshal(map[string]any{
			"access_token":  newJWT,
			"id_token":      "id_new_token_98765432",
			"refresh_token": "rt_new_secret_87654321",
		})
		return mockJSONResponse(http.StatusOK, string(payload)), nil
	})}

	origClient := codexAuthHTTPClient
	origNow := codexAuthNow
	t.Cleanup(func() {
		codexAuthHTTPClient = origClient
		codexAuthNow = origNow
	})
	codexAuthHTTPClient = client
	codexAuthNow = func() time.Time { return now }

	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	authPath := filepath.Join(codexHome, "auth.json")

	expiringJWT := makeTestJWT(t, map[string]any{"exp": now.Add(5 * time.Minute).Unix(), "client_id": "cid-1"})
	writeTestCodexAuth(t, authPath, map[string]any{
		"auth_mode":      "chatgpt",
		"OPENAI_API_KEY": nil,
		"custom_keep":    "preserve-me",
		"tokens": map[string]any{
			"access_token":   expiringJWT,
			"id_token":       "id_old_token_12345678",
			"refresh_token":  "rt_old_secret_12345678",
			"account_id":     "acct-123",
			"login_owner_id": "owner-456",
			"oauth_provenance": map[string]any{
				"issuer":    "https://auth.example.test",
				"client_id": "cid-1",
			},
		},
		"last_refresh": now.Add(-3 * time.Hour).Format(time.RFC3339Nano),
	})
	beforePerms := testAuthPermissions(t, authPath)

	lockDir := t.TempDir()
	const workers = 6
	var wg sync.WaitGroup
	diags := make([]string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			diags[idx] = prepareCodexOAuth(context.Background(), []string{"codex", "exec"}, lockDir)
		}(i)
	}
	wg.Wait()

	for i, d := range diags {
		if d != "" {
			t.Fatalf("worker %d unexpected diagnostic: %q", i, d)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 OAuth refresh across %d concurrent callers, got %d", workers, got)
	}

	if afterPerms := testAuthPermissions(t, authPath); afterPerms != beforePerms {
		t.Fatalf("expected auth.json permissions unchanged after refresh: before %s, after %s", beforePerms, afterPerms)
	}
	raw, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatal(err)
	}
	var updated map[string]any
	if err := json.Unmarshal(raw, &updated); err != nil {
		t.Fatal(err)
	}
	if updated["custom_keep"] != "preserve-me" {
		t.Fatalf("expected custom_keep preserved, got %v", updated["custom_keep"])
	}
	toks := updated["tokens"].(map[string]any)
	if toks["access_token"] != newJWT || toks["refresh_token"] != "rt_new_secret_87654321" || toks["id_token"] != "id_new_token_98765432" {
		t.Fatalf("tokens not updated properly: %+v", toks)
	}
	if toks["account_id"] != "acct-123" || toks["login_owner_id"] != "owner-456" {
		t.Fatalf("existing token metadata lost: %+v", toks)
	}
}

func TestPrepareCodexOAuthFailurePreservesHostFileAndRedactsSecrets(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	secretRT := "rt_super_secret_token_value_999"

	cases := []struct {
		name      string
		transport roundTripFunc
		wantSub   string
	}{
		{
			name: "http 401 echoing secret",
			transport: func(r *http.Request) (*http.Response, error) {
				return mockJSONResponse(http.StatusUnauthorized, `{"error":"invalid_grant","error_description":"refresh token `+secretRT+` was already used"}`), nil
			},
			wantSub: "HTTP 401",
		},
		{
			name: "malformed json",
			transport: func(r *http.Request) (*http.Response, error) {
				return mockJSONResponse(http.StatusOK, `not-json`), nil
			},
			wantSub: "missing access_token",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origClient := codexAuthHTTPClient
			origNow := codexAuthNow
			t.Cleanup(func() {
				codexAuthHTTPClient = origClient
				codexAuthNow = origNow
			})
			codexAuthHTTPClient = &http.Client{Transport: tc.transport}
			codexAuthNow = func() time.Time { return now }

			codexHome := t.TempDir()
			t.Setenv("CODEX_HOME", codexHome)
			authPath := filepath.Join(codexHome, "auth.json")

			expiredJWT := makeTestJWT(t, map[string]any{"exp": now.Add(-1 * time.Minute).Unix()})
			writeTestCodexAuth(t, authPath, map[string]any{
				"auth_mode":      "chatgpt",
				"OPENAI_API_KEY": nil,
				"tokens": map[string]any{
					"access_token":  expiredJWT,
					"refresh_token": secretRT,
					"oauth_provenance": map[string]any{
						"issuer":    "https://auth.example.test",
						"client_id": "cid-1",
					},
				},
			})
			before, err := os.ReadFile(authPath)
			if err != nil {
				t.Fatal(err)
			}

			diag := prepareCodexOAuth(context.Background(), []string{"codex", "exec"}, t.TempDir())
			if !strings.Contains(diag, tc.wantSub) {
				t.Fatalf("expected diagnostic containing %q, got %q", tc.wantSub, diag)
			}
			if strings.Contains(diag, secretRT) {
				t.Fatalf("diagnostic leaked refresh token: %q", diag)
			}
			after, err := os.ReadFile(authPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Fatalf("host auth.json was modified on refresh failure")
			}
		})
	}
}

func TestSyncBackCodexOAuth(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	hostAuth := filepath.Join(codexHome, "auth.json")

	t1JWT := makeTestJWT(t, map[string]any{"exp": now.Add(1 * time.Hour).Unix()})
	t2JWT := makeTestJWT(t, map[string]any{"exp": now.Add(3 * time.Hour).Unix()})
	t3JWT := makeTestJWT(t, map[string]any{"exp": now.Add(5 * time.Hour).Unix()})

	writeTestCodexAuth(t, hostAuth, map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t1JWT,
			"refresh_token": "rt_v1_12345678",
		},
		"last_refresh": now.Format(time.RFC3339Nano),
	})

	// 1. Unchanged link must not touch host auth.json.
	stateDir := t.TempDir()
	stateLink := filepath.Join(stateDir, "auth.json")
	testArtifactLink(t, hostAuth, stateLink)
	if linkInfo, err := os.Lstat(stateLink); err != nil {
		t.Fatal(err)
	} else if linkInfo.Mode().IsRegular() {
		t.Fatalf("expected non-regular link at %s", stateLink)
	}
	beforeHost, err := os.ReadFile(hostAuth)
	if err != nil {
		t.Fatal(err)
	}
	if diag := syncBackCodexOAuth([]string{"codex"}, stateDir, t.TempDir(), ""); diag != "" {
		t.Fatalf("unexpected diag for symlink: %q", diag)
	}
	afterHost, err := os.ReadFile(hostAuth)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeHost, afterHost) {
		t.Fatalf("host auth.json changed after sync-back over a link")
	}

	// 2. Replacing symlink with a newer regular file syncs back to host.
	_ = os.Remove(filepath.Join(stateDir, "auth.json"))
	writeTestCodexAuth(t, filepath.Join(stateDir, "auth.json"), map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t2JWT,
			"refresh_token": "rt_v2_12345678",
		},
		"last_refresh": now.Add(20 * time.Minute).Format(time.RFC3339Nano),
	})
	if diag := syncBackCodexOAuth([]string{"codex"}, stateDir, t.TempDir(), ""); diag != "" {
		t.Fatalf("unexpected diag on sync-back: %q", diag)
	}
	raw, _ := os.ReadFile(hostAuth)
	if !strings.Contains(string(raw), "rt_v2_12345678") {
		t.Fatalf("expected host auth.json updated to rt_v2, got: %s", raw)
	}

	// 3. Host already newer (t3): older state file (t2) must NOT overwrite host.
	writeTestCodexAuth(t, hostAuth, map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t3JWT,
			"refresh_token": "rt_v3_12345678",
		},
		"last_refresh": now.Add(40 * time.Minute).Format(time.RFC3339Nano),
	})
	if diag := syncBackCodexOAuth([]string{"codex"}, stateDir, t.TempDir(), ""); diag != "" {
		t.Fatalf("unexpected diag when host newer: %q", diag)
	}
	raw, _ = os.ReadFile(hostAuth)
	if !strings.Contains(string(raw), "rt_v3_12345678") {
		t.Fatalf("expected newer host auth.json preserved, got: %s", raw)
	}

	// 4. Malformed state auth.json must NOT overwrite host.
	if err := os.WriteFile(filepath.Join(stateDir, "auth.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = syncBackCodexOAuth([]string{"codex"}, stateDir, t.TempDir(), "")
	raw, _ = os.ReadFile(hostAuth)
	if !strings.Contains(string(raw), "rt_v3_12345678") {
		t.Fatalf("malformed state auth.json corrupted host file: %s", raw)
	}
}

// TestSyncBackCodexOAuthUnchangedDigestSkipsHost pins the rotation baseline:
// state auth.json content that is unchanged since the private state was
// created is never synced back, even when the host input has since been
// deleted, corrupted or switched to another account and the untouched copy
// would otherwise look newer than nothing. On Windows the state entry is a
// plain copy, so only this baseline tells an untouched copy from a copy the
// CLI rewrote mid-run; the baseline is captured after the state is created
// and before the model runs.
func TestSyncBackCodexOAuthUnchangedDigestSkipsHost(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	hostAuth := filepath.Join(codexHome, "auth.json")

	t1 := makeTestJWT(t, map[string]any{"exp": now.Add(1 * time.Hour).Unix()})
	t2 := makeTestJWT(t, map[string]any{"exp": now.Add(3 * time.Hour).Unix()})
	writeTestCodexAuth(t, hostAuth, map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t1,
			"refresh_token": "rt_v1_12345678",
		},
		"last_refresh": now.Format(time.RFC3339Nano),
	})
	created, err := os.ReadFile(hostAuth)
	if err != nil {
		t.Fatal(err)
	}
	baseline := stateAuthDigest(created)

	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stateDir, "auth.json"), created, 0o600); err != nil {
		t.Fatal(err)
	}
	lockDir := t.TempDir()

	// Host deleted meanwhile: the unchanged copy must not resurrect it.
	if err := os.Remove(hostAuth); err != nil {
		t.Fatal(err)
	}
	if diag := syncBackCodexOAuth([]string{"codex"}, stateDir, lockDir, baseline); diag != "" {
		t.Fatalf("unchanged copy synced back over a deleted host input: %q", diag)
	}
	if _, err := os.Lstat(hostAuth); !os.IsNotExist(err) {
		t.Fatalf("host auth.json resurrected by an unchanged copy: %v", err)
	}

	// Host corrupted meanwhile: the unchanged copy never overwrites it.
	if err := os.WriteFile(hostAuth, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if diag := syncBackCodexOAuth([]string{"codex"}, stateDir, lockDir, baseline); diag != "" {
		t.Fatalf("unchanged copy synced back over a corrupted host input: %q", diag)
	}
	if data, err := os.ReadFile(hostAuth); err != nil || string(data) != "{corrupt" {
		t.Fatalf("corrupted host auth.json modified: %q %v", data, err)
	}

	// Host switched to an API-key account meanwhile: the unchanged copy
	// never restores the old OAuth credentials over the new account.
	writeTestCodexAuth(t, hostAuth, map[string]any{"OPENAI_API_KEY": "sk-other-account"})
	if diag := syncBackCodexOAuth([]string{"codex"}, stateDir, lockDir, baseline); diag != "" {
		t.Fatalf("unchanged copy restored old credentials over a switched host account: %q", diag)
	}
	data, err := os.ReadFile(hostAuth)
	if err != nil || !strings.Contains(string(data), "sk-other-account") {
		t.Fatalf("switched host account modified: %q %v", data, err)
	}

	// Positive control: a copy the CLI actually rewrote (content differs
	// from the creation digest) still syncs into a missing host input.
	if err := os.Remove(hostAuth); err != nil {
		t.Fatal(err)
	}
	writeTestCodexAuth(t, filepath.Join(stateDir, "auth.json"), map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t2,
			"refresh_token": "rt_v2_12345678",
		},
		"last_refresh": now.Add(20 * time.Minute).Format(time.RFC3339Nano),
	})
	if diag := syncBackCodexOAuth([]string{"codex"}, stateDir, lockDir, baseline); diag != "" {
		t.Fatalf("unexpected diag on rotated sync-back: %q", diag)
	}
	raw, _ := os.ReadFile(hostAuth)
	if !strings.Contains(string(raw), "rt_v2_12345678") {
		t.Fatalf("rotated copy must still sync into a missing host input, got: %s", raw)
	}
}

// TestSyncBackCodexOAuthWriteFailureKeepsHost pins the failure path: when the
// write-back cannot replace the host auth.json, it reports a redacted
// single-line diagnostic and leaves the original untouched — no partial
// writes, no temp-file leftovers, and the state copy unchanged.
func TestSyncBackCodexOAuthWriteFailureKeepsHost(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	hostAuth := filepath.Join(codexHome, "auth.json")

	t1 := makeTestJWT(t, map[string]any{"exp": now.Add(1 * time.Hour).Unix()})
	t2 := makeTestJWT(t, map[string]any{"exp": now.Add(3 * time.Hour).Unix()})
	writeTestCodexAuth(t, hostAuth, map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t1,
			"refresh_token": "rt_v1_12345678",
		},
		"last_refresh": now.Format(time.RFC3339Nano),
	})

	stateDir := t.TempDir()
	stateAuth := filepath.Join(stateDir, "auth.json")
	writeTestCodexAuth(t, stateAuth, map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t2,
			"refresh_token": "rt_v2_12345678",
		},
		"last_refresh": now.Add(20 * time.Minute).Format(time.RFC3339Nano),
	})

	// The host auth.json path is a directory, so the atomic replace must
	// fail on every supported platform.
	if err := os.Remove(hostAuth); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(hostAuth, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostAuth, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	diag := syncBackCodexOAuth([]string{"codex"}, stateDir, t.TempDir(), "")
	if !strings.Contains(diag, "codex oauth sync-back failed") {
		t.Fatalf("expected a sync-back failure diagnostic, got %q", diag)
	}
	if strings.Contains(diag, "\n") || strings.Contains(diag, "rt_v2_12345678") {
		t.Fatalf("diagnostic must stay one redacted line: %q", diag)
	}
	if info, err := os.Lstat(hostAuth); err != nil || !info.IsDir() {
		t.Fatalf("host original not preserved: %v %v", info, err)
	}
	if data, err := os.ReadFile(filepath.Join(hostAuth, "keep")); err != nil || string(data) != "x" {
		t.Fatalf("host original content changed: %q %v", data, err)
	}
	entries, err := os.ReadDir(codexHome)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".auth.json.tmp-") {
			t.Fatalf("temp file left behind after failed write-back: %s", e.Name())
		}
	}
	stateData, err := os.ReadFile(stateAuth)
	if err != nil || !strings.Contains(string(stateData), "rt_v2_12345678") {
		t.Fatalf("failed write-back must not touch the state copy: %q %v", stateData, err)
	}
}

func TestCodexAuthFailureNotePreservesTailOverLongPromptEcho(t *testing.T) {
	hugePrompt := strings.Repeat("Organize the systematic rework: state the trigger reason. ", 200)
	stderr := hugePrompt + "\n2026-12-22T09:00:31Z ERROR codex_login::auth::manager: Failed to refresh token Unauthorized\nERROR: Your access token could not be refreshed because your refresh token was already used. Please log out and sign in again.\n"

	note := codexAuthFailureNote([]string{"/home/daming/.local/clickvibe/bin/codex", "exec"}, stderr)
	if !strings.Contains(note, "refresh token was already used") || !strings.Contains(note, "codex login") {
		t.Fatalf("expected clear codex auth failure note, got %q", note)
	}
	if len(note) > 200 {
		t.Fatalf("expected concise note, got len=%d: %q", len(note), note)
	}
	if other := codexAuthFailureNote([]string{"claude", "-p"}, stderr); other != "" {
		t.Fatalf("non-codex CLI should not match codex auth note: %q", other)
	}
}
