package node

// Probe tests against fixture identity files only. Mock boundary (recorded
// for review): no real CLI is launched, no network is touched, no credential
// is real — the fixtures are synthetic auth documents shaped like the ones
// the codex/claude CLIs write, and every fixture lives under t.TempDir
// reached through the same environment overrides the launch path honors
// (CODEX_HOME / CLAUDE_CONFIG_DIR). Availability conclusions are the exact
// production observers (OAuth token expiry semantics), so what is proven
// here is the observation logic and its degradation, not a real logged-in
// account.

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func jwtWithExp(t *testing.T, exp int64) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d,"sub":"fixture"}`, exp)))
	return header + "." + payload + ".c2ln"
}

func TestProbeCapabilitiesReportsIdentityStates(t *testing.T) {
	codexDir := t.TempDir()
	claudeDir := t.TempDir()
	t.Setenv("CODEX_HOME", codexDir)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	now := time.Now()

	// openai/anthropic fixture matrix: valid OAuth, expired OAuth,
	// API-key-only (key existence is not login), and malformed.
	fixtures := []struct {
		path  string
		body  string
		state string
	}{
		{filepath.Join(codexDir, "auth.json"),
			fmt.Sprintf(`{"tokens":{"access_token":%q,"refresh_token":"r"}}`, jwtWithExp(t, now.Add(time.Hour).Unix())),
			p.CapabilityReady},
		{filepath.Join(claudeDir, ".credentials.json"),
			fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"a","expiresAt":%d}}`, now.Add(time.Hour).UnixMilli()),
			p.CapabilityReady},
	}
	for _, f := range fixtures {
		if err := os.WriteFile(f.path, []byte(f.body), 0o600); err != nil {
			t.Fatalf("fixture %s: %v", f.path, err)
		}
	}

	caps := probeCapabilities(context.Background())
	if caps.Validate() != nil {
		t.Fatalf("probe produced an invalid block: %v", caps.Validate())
	}
	if caps.Platform == nil {
		t.Fatal("probe omitted its own platform")
	}
	if len(caps.ModelLogins) != 2 {
		t.Fatalf("expected openai and anthropic observations, got %+v", caps.ModelLogins)
	}
	states := map[string]string{}
	for _, m := range caps.ModelLogins {
		states[m.ID] = m.State
	}
	if states["openai"] != p.CapabilityReady || states["anthropic"] != p.CapabilityReady {
		t.Fatalf("expected both OAuth fixtures ready, got %+v", states)
	}
	if _, ok := states["zhipu"]; ok {
		t.Fatal("zhipu has no observer in this build and must stay absent (unknown)")
	}
	if caps.Intake == nil || caps.Intake.State != p.CapabilityUnknown || caps.Intake.Reason != p.CapabilityReasonProbeUnsupported {
		t.Fatalf("intake must stay unknown/probe-unsupported, got %+v", caps.Intake)
	}

	// Expired OAuth tokens are a confirmed unavailable — not ready, not
	// unknown, and carrying no reason (concluded observation).
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"),
		[]byte(fmt.Sprintf(`{"tokens":{"access_token":%q}}`, jwtWithExp(t, now.Add(-time.Hour).Unix()))), 0o600); err != nil {
		t.Fatal(err)
	}
	caps = probeCapabilities(context.Background())
	for _, m := range caps.ModelLogins {
		if m.ID == "openai" && m.State != p.CapabilityUnavailable {
			t.Fatalf("expired OAuth must report unavailable, got %+v", m)
		}
		if m.ID == "openai" && m.Reason != "" {
			t.Fatalf("unavailable carries no reason, got %q", m.Reason)
		}
	}

	// API-key-only and malformed documents: key existence is not login and
	// a malformed document cannot conclude — both stay unknown/probe-failed.
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-fixture"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	caps = probeCapabilities(context.Background())
	for _, m := range caps.ModelLogins {
		if m.State != p.CapabilityUnknown || m.Reason != p.CapabilityReasonProbeFailed {
			t.Fatalf("%s: expected unknown/probe-failed, got %+v", m.ID, m)
		}
	}

	// Missing identity files degrade the same way.
	os.Remove(filepath.Join(codexDir, "auth.json"))
	os.Remove(filepath.Join(claudeDir, ".credentials.json"))
	caps = probeCapabilities(context.Background())
	for _, m := range caps.ModelLogins {
		if m.State != p.CapabilityUnknown || m.Reason != p.CapabilityReasonProbeFailed {
			t.Fatalf("missing %s identity: expected unknown/probe-failed, got %+v", m.ID, m)
		}
	}
}

func TestProbeCapabilitiesBoundedTimeout(t *testing.T) {
	// A context that is already exhausted degrades every observation to
	// unknown/probe-failed without blocking and without guessing.
	codexDir := t.TempDir()
	t.Setenv("CODEX_HOME", codexDir)
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"),
		[]byte(fmt.Sprintf(`{"tokens":{"access_token":%q}}`, jwtWithExp(t, time.Now().Add(time.Hour).Unix()))), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	caps := probeCapabilities(ctx)
	if err := caps.Validate(); err != nil {
		t.Fatalf("degraded block must stay valid: %v", err)
	}
	for _, m := range caps.ModelLogins {
		if m.State != p.CapabilityUnknown || m.Reason != p.CapabilityReasonProbeFailed {
			t.Fatalf("timed-out probe must stay unknown/probe-failed, got %+v", m)
		}
	}
}
