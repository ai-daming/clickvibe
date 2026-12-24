//go:build !windows

package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSyncBackCodexOAuthUnwritableHostKeepsOriginal checks the Unix failure
// path of the sync-back: when the host auth.json read and the atomic replace
// cannot succeed, the diagnostic is reported and the genuine host auth stays
// byte-identical. The failure must never corrupt the original.
//
// The fault must be deterministic for every uid, root included: a chmod-based
// read-only directory still lets root write, so CODEX_HOME itself points at
// an ordinary file carrying the genuine host auth document instead of a
// directory. Neither the auth.json read beneath it nor the atomic replace
// under it can then succeed, for root or anyone else.
func TestSyncBackCodexOAuthUnwritableHostKeepsOriginal(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	codexHome := filepath.Join(t.TempDir(), "codex-home")

	t1 := makeTestJWT(t, map[string]any{"exp": now.Add(1 * time.Hour).Unix()})
	t2 := makeTestJWT(t, map[string]any{"exp": now.Add(3 * time.Hour).Unix()})

	// The CODEX_HOME path is an ordinary file that holds the genuine host
	// auth document, so the host auth.json beneath it can never exist.
	writeTestCodexAuth(t, codexHome, map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t1,
			"refresh_token": "rt_v1_12345678",
		},
		"last_refresh": now.Format(time.RFC3339Nano),
	})
	original, err := os.ReadFile(codexHome)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", codexHome)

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
	lockDir := t.TempDir()

	diag := syncBackCodexOAuth([]string{"codex"}, stateDir, lockDir, "")
	if !strings.Contains(diag, "codex oauth sync-back failed") {
		t.Fatalf("expected a sync-back failure diagnostic, got %q", diag)
	}
	if strings.Contains(diag, "\n") || strings.Contains(diag, "rt_v2_12345678") {
		t.Fatalf("diagnostic must stay one redacted line: %q", diag)
	}
	after, err := os.ReadFile(codexHome)
	if err != nil || string(after) != string(original) {
		t.Fatalf("genuine host auth corrupted by failed write-back: %q %v", after, err)
	}
	stateData, err := os.ReadFile(stateAuth)
	if err != nil || !strings.Contains(string(stateData), "rt_v2_12345678") {
		t.Fatalf("failed write-back must not touch the state copy: %q %v", stateData, err)
	}
}
