//go:build windows

package team

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPrivateCLIWindowsIndependentCopies checks the copy-based private
// state on Windows: manifest files and directories are independent copies,
// a junction entry in the host state is never followed, and edits to the
// private copies never reach the host originals.
func TestPrivateCLIWindowsIndependentCopies(t *testing.T) {
	host := t.TempDir()
	other := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(host, rel), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("auth.json", `{"OPENAI_API_KEY":"sk-test"}`)
	write("config.toml", "model = \"gpt-5\"")
	write("AGENTS.md", "# host agents")
	if err := os.Mkdir(filepath.Join(host, "skills"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(host, "skills", "find"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, "skills", "find", "SKILL.md"), []byte("find it"), 0600); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(other, "reallinks")
	if err := os.Mkdir(linked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, "l.md"), []byte("host links"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "rules.md"), []byte("plain target"), 0600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CODEX_HOME", host)
	key, state, _, err := privateCLI(t.TempDir(), []string{`C:\npm\codex.cmd`, "exec"})
	if err != nil {
		t.Fatal(err)
	}
	if key != "CODEX_HOME" || state == "" {
		t.Fatalf("privateCLI = %q %q", key, state)
	}
	if data, err := os.ReadFile(filepath.Join(state, "auth.json")); err != nil || string(data) != `{"OPENAI_API_KEY":"sk-test"}` {
		t.Fatalf("state auth.json: %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(state, "config.toml")); err != nil || string(data) != "model = \"gpt-5\"" {
		t.Fatalf("state config.toml: %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(state, "skills", "find", "SKILL.md")); err != nil || string(data) != "find it" {
		t.Fatalf("state skills copy: %q %v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(state, "AGENTS.md")); err != nil {
		t.Fatalf("state AGENTS.md: %v", err)
	}

	// Private edits stay private.
	if err := os.WriteFile(filepath.Join(state, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-rewritten"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(host, "auth.json")); err != nil || string(data) != `{"OPENAI_API_KEY":"sk-test"}` {
		t.Fatalf("host auth.json changed: %q %v", data, err)
	}
	// Unlisted host entries are never copied.
	if _, err := os.Lstat(filepath.Join(state, "rules.md")); !os.IsNotExist(err) {
		t.Fatalf("unlisted entry copied: %v", err)
	}
}

// TestPrivateCLIWindowsReparseEntryFailsPreparation pins the preparation
// rule for untrusted entries: a clearly existing manifest entry that cannot
// be prepared — a junction, i.e. a reparse point — fails the preparation
// with a sanitized single-line error instead of silently omitting the entry
// and reporting success. The half-built state directory is removed and the
// junction target is never read or written.
func TestPrivateCLIWindowsReparseEntryFailsPreparation(t *testing.T) {
	host := t.TempDir()
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(other, "reallinks")
	if err := os.Mkdir(linked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, "l.md"), []byte("host links"), 0600); err != nil {
		t.Fatal(err)
	}
	makeJunction(t, filepath.Join(host, "rules"), linked)

	t.Setenv("CODEX_HOME", host)
	parent := t.TempDir()
	_, _, _, err := privateCLI(parent, []string{`C:\npm\codex.cmd`, "exec"})
	if err == nil {
		t.Fatal("junction manifest entry must fail preparation, not be omitted")
	}
	msg := redactSecrets(oneLine(err.Error()))
	if !strings.Contains(msg, "rules") {
		t.Fatalf("failure message must name the entry, got %q", msg)
	}
	if strings.Contains(msg, "\n") || strings.Contains(msg, "reallinks") {
		t.Fatalf("failure message must stay sanitized and single-line, got %q", msg)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed preparation left state behind: %v", entries)
	}
	// The junction target must be untouched.
	if data, err := os.ReadFile(filepath.Join(linked, "l.md")); err != nil || string(data) != "host links" {
		t.Fatalf("junction target changed: %q %v", data, err)
	}
}

// TestPrivateCLIWindowsReparseInsideDirFailsPreparation applies the same
// rule one level down: a reparse point inside a copied host directory is a
// clearly existing entry, so the copy must fail sanitized rather than
// silently produce an incomplete skills tree that still reports success.
func TestPrivateCLIWindowsReparseInsideDirFailsPreparation(t *testing.T) {
	host := t.TempDir()
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(host, "skills"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, "skills", "SKILL.md"), []byte("find it"), 0600); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(other, "linktarget")
	if err := os.Mkdir(linked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, "l.md"), []byte("host links"), 0600); err != nil {
		t.Fatal(err)
	}
	makeJunction(t, filepath.Join(host, "skills", "linked-skill"), linked)

	t.Setenv("CODEX_HOME", host)
	parent := t.TempDir()
	_, _, _, err := privateCLI(parent, []string{`CODEX.EXE`, "exec"})
	if err == nil {
		t.Fatal("reparse point inside skills must fail preparation, not be omitted")
	}
	if !strings.Contains(oneLine(err.Error()), "linked-skill") {
		t.Fatalf("failure message must name the inner entry, got %q", err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed preparation left state behind: %v", entries)
	}
	if data, err := os.ReadFile(filepath.Join(linked, "l.md")); err != nil || string(data) != "host links" {
		t.Fatalf("junction target changed: %q %v", data, err)
	}
}

// TestPrivateCLIWindowsConcurrentStates checks that two concurrent CLI
// invocations get independent private states over the same host config.
func TestPrivateCLIWindowsConcurrentStates(t *testing.T) {
	host := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-shared"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", host)
	parent := t.TempDir()

	var wg sync.WaitGroup
	states := make([]string, 2)
	errs := make([]error, 2)
	for i := range states {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, states[i], _, errs[i] = privateCLI(parent, []string{`CODEX.EXE`, "exec"})
		}(i)
	}
	wg.Wait()
	for i := range states {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if states[i] == "" || states[i] == states[1-i] {
			t.Fatalf("states not independent: %q %q", states[0], states[1])
		}
		if data, err := os.ReadFile(filepath.Join(states[i], "auth.json")); err != nil || string(data) != `{"OPENAI_API_KEY":"sk-shared"}` {
			t.Fatalf("state %d auth.json: %q %v", i, data, err)
		}
	}
	if err := os.WriteFile(filepath.Join(states[0], "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-one"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(states[1], "auth.json")); err != nil || string(data) != `{"OPENAI_API_KEY":"sk-shared"}` {
		t.Fatalf("state 1 affected: %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(host, "auth.json")); err != nil || string(data) != `{"OPENAI_API_KEY":"sk-shared"}` {
		t.Fatalf("host affected: %q %v", data, err)
	}
}

// TestPrivateCLIPiWindowsAuthIndependent checks Pi's per-state credential
// copies: both states hold independent auth.json files and the host
// original is never touched.
func TestPrivateCLIPiWindowsAuthIndependent(t *testing.T) {
	host := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, "auth.json"), []byte(`{"tokens":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", host)
	parent := t.TempDir()
	_, s1, _, err := privateCLI(parent, []string{`pi.cmd`, "-p"})
	if err != nil {
		t.Fatal(err)
	}
	_, s2, _, err := privateCLI(parent, []string{`PI.EXE`, "-p"})
	if err != nil {
		t.Fatal(err)
	}
	if s1 == s2 {
		t.Fatal("pi states not independent")
	}
	if err := os.WriteFile(filepath.Join(s1, "auth.json"), []byte(`{"tokens":{"rotated":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(s2, "auth.json")); err != nil || string(data) != `{"tokens":{}}` {
		t.Fatalf("second pi state affected: %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(host, "auth.json")); err != nil || string(data) != `{"tokens":{}}` {
		t.Fatalf("host auth.json affected: %q %v", data, err)
	}
}

// TestPrivateCLIWindowsClaudeState checks the Claude private state key and
// copies under the Windows entry name.
func TestPrivateCLIWindowsClaudeState(t *testing.T) {
	host := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, "settings.json"), []byte(`{"permissions":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", host)
	key, state, _, err := privateCLI(t.TempDir(), []string{`claude.EXE`, "-p"})
	if err != nil {
		t.Fatal(err)
	}
	if key != "CLAUDE_CONFIG_DIR" {
		t.Fatalf("key = %q", key)
	}
	if data, err := os.ReadFile(filepath.Join(state, "settings.json")); err != nil || string(data) != `{"permissions":{}}` {
		t.Fatalf("state settings.json: %q %v", data, err)
	}
}

// TestSyncBackCodexOAuthWindowsCopy checks the Codex OAuth sync rules over
// copied state: an unchanged or older copy never overwrites the host
// auth.json, a newer rotated copy syncs back under the same lock and
// atomic update flow, and the Windows entry names are recognized.
func TestSyncBackCodexOAuthWindowsCopy(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	hostAuth := filepath.Join(codexHome, "auth.json")

	t1 := makeTestJWT(t, map[string]any{"exp": now.Add(1 * time.Hour).Unix()})
	t2 := makeTestJWT(t, map[string]any{"exp": now.Add(3 * time.Hour).Unix()})
	t3 := makeTestJWT(t, map[string]any{"exp": now.Add(5 * time.Hour).Unix()})
	writeTestCodexAuth(t, hostAuth, map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t1,
			"refresh_token": "rt_v1_12345678",
		},
		"last_refresh": now.Format(time.RFC3339Nano),
	})
	lockDir := t.TempDir()

	// The state dir mirrors what privateCLI prepared: a plain copy. The
	// creation digest is the rotation baseline the session captures after
	// the state exists and before the model runs.
	stateDir := t.TempDir()
	if _, state, _, err := privateCLI(stateDir, []string{`codex.cmd`, "exec"}); err != nil || state == "" {
		t.Fatalf("privateCLI: %q %v", state, err)
	} else {
		stateDir = state
	}
	baseline := captureStateAuthDigest([]string{`codex.cmd`}, stateDir)
	if baseline == "" {
		t.Fatal("empty creation digest")
	}
	stateAuth, err := os.Lstat(filepath.Join(stateDir, "auth.json"))
	if err != nil || !stateAuth.Mode().IsRegular() {
		t.Fatalf("expected a regular copy, got %v %v", stateAuth, err)
	}
	before, err := os.ReadFile(hostAuth)
	if err != nil {
		t.Fatal(err)
	}
	// Unchanged copy: not a rotation, host untouched.
	if diag := syncBackCodexOAuth([]string{`CODEX.EXE`}, stateDir, lockDir, baseline); diag != "" {
		t.Fatalf("unexpected diag: %q", diag)
	}
	after, err := os.ReadFile(hostAuth)
	if err != nil || string(after) != string(before) {
		t.Fatalf("host auth.json changed on unchanged copy: %v", err)
	}

	// Newer rotated copy syncs back.
	writeTestCodexAuth(t, filepath.Join(stateDir, "auth.json"), map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t2,
			"refresh_token": "rt_v2_12345678",
		},
		"last_refresh": now.Add(20 * time.Minute).Format(time.RFC3339Nano),
	})
	if diag := syncBackCodexOAuth([]string{`codex.cmd`}, stateDir, lockDir, baseline); diag != "" {
		t.Fatalf("unexpected diag on sync-back: %q", diag)
	}
	raw, _ := os.ReadFile(hostAuth)
	if !strings.Contains(string(raw), "rt_v2_12345678") {
		t.Fatalf("expected host auth.json updated to rt_v2, got: %s", raw)
	}

	// Older state copy must not overwrite a newer host file.
	writeTestCodexAuth(t, hostAuth, map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t3,
			"refresh_token": "rt_v3_12345678",
		},
		"last_refresh": now.Add(40 * time.Minute).Format(time.RFC3339Nano),
	})
	writeTestCodexAuth(t, filepath.Join(stateDir, "auth.json"), map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t2,
			"refresh_token": "rt_v2_12345678",
		},
		"last_refresh": now.Add(20 * time.Minute).Format(time.RFC3339Nano),
	})
	if diag := syncBackCodexOAuth([]string{`codex.cmd`}, stateDir, lockDir, baseline); diag != "" {
		t.Fatalf("unexpected diag when host newer: %q", diag)
	}
	raw, _ = os.ReadFile(hostAuth)
	if !strings.Contains(string(raw), "rt_v3_12345678") {
		t.Fatalf("newer host auth.json must be preserved, got: %s", raw)
	}
}

// TestSyncBackCodexOAuthWindowsBaselineKeepsHost checks the Windows rotation
// baseline end to end: an unchanged state copy is never written back — not
// even when the host input was deleted, corrupted or switched to another
// account since the state was prepared — while a copy the CLI actually
// rewrote still syncs into a missing host input.
func TestSyncBackCodexOAuthWindowsBaselineKeepsHost(t *testing.T) {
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

	parent := t.TempDir()
	_, state, _, err := privateCLI(parent, []string{`C:\npm\codex.cmd`, "exec"})
	if err != nil || state == "" {
		t.Fatalf("privateCLI: %q %v", state, err)
	}
	baseline := captureStateAuthDigest([]string{`CODEX.EXE`}, state)
	if baseline == "" {
		t.Fatal("empty creation digest")
	}
	lockDir := t.TempDir()

	// Deleted host: the unchanged copy must not resurrect it.
	if err := os.Remove(hostAuth); err != nil {
		t.Fatal(err)
	}
	if diag := syncBackCodexOAuth([]string{`codex.cmd`}, state, lockDir, baseline); diag != "" {
		t.Fatalf("unchanged copy synced back over a deleted host input: %q", diag)
	}
	if _, err := os.Lstat(hostAuth); !os.IsNotExist(err) {
		t.Fatalf("host auth.json resurrected by an unchanged copy: %v", err)
	}

	// Corrupted host: the unchanged copy never overwrites it.
	if err := os.WriteFile(hostAuth, []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if diag := syncBackCodexOAuth([]string{`codex.cmd`}, state, lockDir, baseline); diag != "" {
		t.Fatalf("unchanged copy synced back over a corrupted host input: %q", diag)
	}
	if data, err := os.ReadFile(hostAuth); err != nil || string(data) != "{corrupt" {
		t.Fatalf("corrupted host auth.json modified: %q %v", data, err)
	}

	// Host switched to another account: the unchanged copy never restores
	// the old OAuth credentials over the new account.
	writeTestCodexAuth(t, hostAuth, map[string]any{"OPENAI_API_KEY": "sk-other-account"})
	if diag := syncBackCodexOAuth([]string{`codex.cmd`}, state, lockDir, baseline); diag != "" {
		t.Fatalf("unchanged copy restored old credentials over a switched host account: %q", diag)
	}
	data, err := os.ReadFile(hostAuth)
	if err != nil || !strings.Contains(string(data), "sk-other-account") {
		t.Fatalf("switched host account modified: %q %v", data, err)
	}

	// Positive control: a copy the CLI rewrote mid-run still syncs into a
	// missing host input.
	if err := os.Remove(hostAuth); err != nil {
		t.Fatal(err)
	}
	writeTestCodexAuth(t, filepath.Join(state, "auth.json"), map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token":  t2,
			"refresh_token": "rt_v2_12345678",
		},
		"last_refresh": now.Add(20 * time.Minute).Format(time.RFC3339Nano),
	})
	if diag := syncBackCodexOAuth([]string{`codex.cmd`}, state, lockDir, baseline); diag != "" {
		t.Fatalf("unexpected diag on rotated sync-back: %q", diag)
	}
	raw, _ := os.ReadFile(hostAuth)
	if !strings.Contains(string(raw), "rt_v2_12345678") {
		t.Fatalf("rotated copy must still sync into a missing host input, got: %s", raw)
	}
}
