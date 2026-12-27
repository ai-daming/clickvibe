package dialog

import "testing"

func TestSupportsNativeSession(t *testing.T) {
	if (&Request{}).SupportsNativeSession() {
		t.Fatal("empty capabilities must not support native session")
	}
	q := Request{Capabilities: []string{CapabilityNativeSession}}
	if !q.SupportsNativeSession() {
		t.Fatal("declared capability must be recognized")
	}
	// Additive: an unrelated capability does not grant this one.
	q2 := Request{Capabilities: []string{CapabilityProposalScope}}
	if q2.SupportsNativeSession() {
		t.Fatal("unrelated capability must not grant native session")
	}
}

func TestSessionIdentityValid(t *testing.T) {
	for name, bad := range map[string]SessionIdentity{
		"no cli":        {},
		"no session id": {CLI: "claude"},
		"unknown cli":   {CLI: "other", SessionID: "s"},
		"long rebuilt":  {CLI: "pi", SessionID: "s", Rebuilt: string(make([]rune, 201))},
	} {
		if err := bad.Valid(); err == nil {
			t.Fatalf("%s: want error, got nil", name)
		}
	}
	good := SessionIdentity{CLI: "codex", SessionID: "thread-1", CwdKey: "p1"}
	if err := good.Valid(); err != nil {
		t.Fatalf("good identity: %v", err)
	}
	if good.IsRebuilt() {
		t.Fatal("live identity must not report rebuilt")
	}
	rebuilt := SessionIdentity{CLI: "pi", SessionID: "s2", Rebuilt: "状态目录丢失"}
	if !rebuilt.IsRebuilt() {
		t.Fatal("rebuilt marker lost")
	}
	if err := rebuilt.Valid(); err != nil {
		t.Fatalf("rebuilt identity: %v", err)
	}
}

func TestRoundSessionPlanValid(t *testing.T) {
	if err := (RoundSessionPlan{}).Valid(); err == nil {
		t.Fatal("zero plan must be invalid: transport is explicit, never inferred")
	}
	if err := (RoundSessionPlan{Transport: HistoryTransportNative}).Valid(); err == nil {
		t.Fatal("native transport without identity must be invalid")
	}
	prompt := RoundSessionPlan{Transport: HistoryTransportPrompt}
	if err := prompt.Valid(); err != nil {
		t.Fatalf("prompt plan without identity: %v", err)
	}
	native := RoundSessionPlan{Transport: HistoryTransportNative, Identity: &SessionIdentity{CLI: "claude", SessionID: "u"}}
	if err := native.Valid(); err != nil {
		t.Fatalf("native plan: %v", err)
	}
}

func TestMessageMainDiscussion(t *testing.T) {
	for role, want := range map[string]bool{
		"user":      true,
		"assistant": true,
		"server":    false,
		"lead":      false,
		"":          false,
	} {
		if got := (Message{Role: role}).MainDiscussion(); got != want {
			t.Fatalf("role %q: got %v, want %v", role, got, want)
		}
	}
}
