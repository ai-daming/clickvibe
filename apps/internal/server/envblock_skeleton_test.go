package server

import (
	"encoding/json"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #1027 seam contract: the additive EnvBlock projection keeps every
// item without environment facts byte-for-byte unchanged, and the wire
// shape round-trips the bounded redacted facts only.
func TestEnvBlockSkeletonContract(t *testing.T) {
	it := p.Item{Project: "proj"}
	if strings.Contains(itemJSON(t, it), "env_block") {
		t.Fatal("nil EnvBlock must not change the item JSON")
	}
	b := &p.EnvBlock{
		Stage: p.EnvBlockStageClaim, Kind: p.EnvBlockMissing,
		Detail:      "bounded cause",
		Recoverable: true,
		Reverify: &p.EnvReverifyOffer{
			Action: p.ActionEnvReverify, ExpectedStatus: "blocked",
			ExpectedWaitID: "w1", VerifyRequestID: "vr1",
		},
	}
	it.EnvBlock = b
	raw := itemJSON(t, it)
	for _, want := range []string{
		`"env_block"`, `"stage":"claim"`, `"kind":"missing"`,
		`"action":"env_reverify"`, `"verify_request_id":"vr1"`,
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("env_block JSON must carry %s, got %s", want, raw)
		}
	}
	if p.ActionEnvReverify != "env_reverify" {
		t.Fatalf("action name must stay %q, got %q", "env_reverify", p.ActionEnvReverify)
	}
}

func itemJSON(t *testing.T, it p.Item) string {
	t.Helper()
	b, err := json.Marshal(it)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}
