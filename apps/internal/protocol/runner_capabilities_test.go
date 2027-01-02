package protocol

import (
	"encoding/json"
	"testing"
)

func mustParsePlatform(t *testing.T, v string) *RunnerPlatform {
	t.Helper()
	p, ok := ParseRunnerPlatform(v)
	if !ok {
		t.Fatalf("ParseRunnerPlatform(%q) failed", v)
	}
	return &p
}

func TestRunnerCapabilitiesValidate(t *testing.T) {
	valid := RunnerCapabilities{
		Platform: mustParsePlatform(t, "linux/amd64"),
		ModelLogins: []ModelLoginCapability{
			{ID: "zhipu", State: CapabilityReady},
			{ID: "anthropic", State: CapabilityUnavailable}, // confirmed unavailable allows an empty reason
			{ID: "openai", State: CapabilityUnknown, Reason: CapabilityReasonProbeFailed},
		},
		Intake: &IntakeCapability{State: CapabilityReady},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid capabilities rejected: %v", err)
	}

	cases := map[string]RunnerCapabilities{
		"bad platform":         {Platform: &RunnerPlatform{GOOS: "Linux", GOARCH: "amd64"}},
		"empty model login id": {ModelLogins: []ModelLoginCapability{{ID: "", State: CapabilityReady}}},
		"untrusted model id":   {ModelLogins: []ModelLoginCapability{{ID: "glm", State: CapabilityReady}}},
		"uppercase model id":   {ModelLogins: []ModelLoginCapability{{ID: "Zhipu", State: CapabilityReady}}},
		"duplicate model id": {ModelLogins: []ModelLoginCapability{
			{ID: "zhipu", State: CapabilityReady},
			{ID: "zhipu", State: CapabilityReady},
		}},
		"bad state":         {Intake: &IntakeCapability{State: "maybe"}},
		"ready with reason": {Intake: &IntakeCapability{State: CapabilityReady, Reason: CapabilityReasonProbeFailed}},
		"unavailable with reason": {Intake: &IntakeCapability{
			State:  CapabilityUnavailable,
			Reason: CapabilityReasonProbeUnsupported,
		}},
		"unavailable free-text reason": {Intake: &IntakeCapability{
			State:  CapabilityUnavailable,
			Reason: "config at /home/user/.zhipu missing",
		}},
		"unknown without reason": {Intake: &IntakeCapability{
			State: CapabilityUnknown,
		}},
		"unknown free-text reason": {Intake: &IntakeCapability{
			State:  CapabilityUnknown,
			Reason: "probe timed out after 2s on host db1",
		}},
	}
	for name, c := range cases {
		if err := c.Validate(); err == nil {
			t.Errorf("%s: expected error, got nil", name)
		}
	}

	// The two fixed reasons are the only diagnostics an unknown state may
	// carry, and both are accepted.
	for _, reason := range []string{CapabilityReasonProbeFailed, CapabilityReasonProbeUnsupported} {
		c := RunnerCapabilities{Intake: &IntakeCapability{State: CapabilityUnknown, Reason: reason}}
		if err := c.Validate(); err != nil {
			t.Errorf("unknown with reason %q rejected: %v", reason, err)
		}
	}
}

func TestRunnerCapabilitiesUnknownIsAbsent(t *testing.T) {
	// Older Runner wire shape: no capabilities field at all. Everything
	// decodes as unknown, and validation passes.
	var snap RunnerSnapshot
	if err := json.Unmarshal([]byte(`{"id":"r1","capacity":1,"active":0,"version":"x"}`), &snap); err != nil {
		t.Fatalf("legacy snapshot decode: %v", err)
	}
	if snap.Capabilities != nil {
		t.Fatalf("legacy snapshot grew capabilities: %+v", snap.Capabilities)
	}

	// A reported block with no fields stays unknown, never unavailable.
	var c RunnerCapabilities
	if err := json.Unmarshal([]byte(`{}`), &c); err != nil {
		t.Fatalf("empty block decode: %v", err)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("empty block must validate as unknown: %v", err)
	}
	if c.Platform != nil || c.ModelLogins != nil || c.Intake != nil {
		t.Fatalf("empty block carries facts: %+v", c)
	}
}

func TestOnlineCapabilityFactsUnknownVsEmpty(t *testing.T) {
	// nil slice: old Server, view unknown.
	var unknown OnlineCapabilityFacts
	if err := json.Unmarshal([]byte(`{}`), &unknown); err != nil {
		t.Fatalf("unknown decode: %v", err)
	}
	if unknown.Runners != nil {
		t.Fatalf("absent runners must stay nil, got %+v", unknown.Runners)
	}

	// Non-nil empty slice: a successful listing with zero online Runners.
	var empty OnlineCapabilityFacts
	if err := json.Unmarshal([]byte(`{"runners":[]}`), &empty); err != nil {
		t.Fatalf("empty decode: %v", err)
	}
	if empty.Runners == nil || len(empty.Runners) != 0 {
		t.Fatalf("expected non-nil empty runners, got %#v", empty.Runners)
	}

	full := OnlineCapabilityFacts{Runners: []OnlineRunnerCapabilities{
		{ID: "r1", Capabilities: &RunnerCapabilities{Intake: &IntakeCapability{State: CapabilityReady}}},
		{ID: "r2"}, // unreported capabilities stay unknown
	}}
	if err := full.Validate(); err != nil {
		t.Fatalf("valid listing rejected: %v", err)
	}
	if err := (OnlineCapabilityFacts{Runners: []OnlineRunnerCapabilities{
		{ID: "r1"}, {ID: "r1"},
	}}).Validate(); err == nil {
		t.Error("duplicate runner id accepted")
	}
	if err := (OnlineCapabilityFacts{Runners: []OnlineRunnerCapabilities{
		{ID: ""},
	}}).Validate(); err == nil {
		t.Error("empty runner id accepted")
	}
	if err := (OnlineCapabilityFacts{Runners: []OnlineRunnerCapabilities{
		{ID: "r1", Capabilities: &RunnerCapabilities{Intake: &IntakeCapability{State: "maybe"}}},
	}}).Validate(); err == nil {
		t.Error("invalid capability block accepted")
	}
}

func TestCapabilityRequirementValidate(t *testing.T) {
	good := []CapabilityRequirement{
		{Kind: CapabilityKindModelLogin, ID: "zhipu"},
		{Kind: CapabilityKindEntry, ID: "intake"},
	}
	for _, r := range good {
		if err := r.Validate(); err != nil {
			t.Fatalf("%+v rejected: %v", r, err)
		}
	}
	bad := []CapabilityRequirement{
		{Kind: "platform", ID: "linux/amd64"},          // not a capability kind
		{Kind: CapabilityKindModelLogin, ID: ""},       // missing id
		{Kind: CapabilityKindModelLogin, ID: "intake"}, // provider slot, entry value
		{Kind: CapabilityKindEntry, ID: ""},            // missing id
		{Kind: CapabilityKindEntry, ID: "Intake"},
		{Kind: CapabilityKindEntry, ID: "a/b"},
		{Kind: CapabilityKindEntry, ID: "zhipu"}, // entry slot, provider value
	}
	for _, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("%+v accepted", r)
		}
	}
}

func TestWaitFailureCapabilityAdditive(t *testing.T) {
	// Legacy wait result: no capability field.
	var legacy WaitFailure
	if err := json.Unmarshal([]byte(`{"stage":"platform","reason":"timeout"}`), &legacy); err != nil {
		t.Fatalf("legacy decode: %v", err)
	}
	if legacy.Capability != nil {
		t.Fatalf("legacy wait grew capability: %+v", legacy.Capability)
	}

	// New wait result names one missing capability.
	var w WaitFailure
	if err := json.Unmarshal([]byte(
		`{"stage":"model_service","reason":"timeout","capability":{"kind":"model-login","id":"anthropic"}}`,
	), &w); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if w.Capability == nil || w.Capability.Kind != CapabilityKindModelLogin || w.Capability.ID != "anthropic" {
		t.Fatalf("capability round-trip: %+v", w.Capability)
	}
	if err := w.Capability.Validate(); err != nil {
		t.Fatalf("capability validate: %v", err)
	}
}

func TestCapabilityWireRoundTrip(t *testing.T) {
	c := RunnerCapabilities{
		Platform: mustParsePlatform(t, "linux/arm64"),
		ModelLogins: []ModelLoginCapability{
			{ID: "zhipu", State: CapabilityReady},
			{ID: "openai", State: CapabilityUnknown, Reason: CapabilityReasonProbeUnsupported},
		},
		Intake: &IntakeCapability{State: CapabilityUnavailable},
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back RunnerCapabilities
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := back.Validate(); err != nil {
		t.Fatalf("round-trip validate: %v", err)
	}
	if back.Platform == nil || back.Platform.String() != "linux/arm64" {
		t.Fatalf("platform round-trip: %+v", back.Platform)
	}
	if len(back.ModelLogins) != 2 || back.Intake == nil {
		t.Fatalf("round-trip facts: %+v", back)
	}
	// The wire must not grow free-form text anywhere in the block.
	for _, s := range []string{string(b)} {
		if !json.Valid([]byte(s)) {
			t.Fatalf("invalid json: %s", s)
		}
	}
}

func TestEntryCapabilityValidate(t *testing.T) {
	ok := RunnerCapabilities{Entries: []EntryCapability{{ID: "platform-verify", State: CapabilityUnknown, Reason: CapabilityReasonProbeFailed}}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid entry rejected: %v", err)
	}
	bad := []RunnerCapabilities{
		{Entries: []EntryCapability{{ID: "intake", State: CapabilityReady}}}, // intake has its dedicated field
		{Entries: []EntryCapability{{ID: "cvexec", State: CapabilityReady}}}, // untrusted entry id
		{Entries: []EntryCapability{{ID: "", State: CapabilityReady}}},       // missing id
		{Entries: []EntryCapability{{ID: "platform-verify", State: CapabilityReady, Reason: CapabilityReasonProbeFailed}}},
		{Entries: []EntryCapability{
			{ID: "platform-verify", State: CapabilityReady},
			{ID: "platform-verify", State: CapabilityUnavailable},
		}}, // duplicate id
	}
	for i, c := range bad {
		if err := c.Validate(); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
}

func TestCapabilityStateSharedMatcher(t *testing.T) {
	req := func(kind, id string) *CapabilityRequirement { return &CapabilityRequirement{Kind: kind, ID: id} }
	entry := &RunnerCapabilities{
		ModelLogins: []ModelLoginCapability{
			{ID: "openai", State: CapabilityReady},
			{ID: "anthropic", State: CapabilityUnavailable},
			{ID: "zhipu", State: CapabilityUnknown, Reason: CapabilityReasonProbeFailed},
		},
		Intake:  &IntakeCapability{State: CapabilityUnknown, Reason: CapabilityReasonProbeUnsupported},
		Entries: []EntryCapability{{ID: "platform-verify", State: CapabilityReady}},
	}
	cases := []struct {
		cap  *RunnerCapabilities
		req  *CapabilityRequirement
		want string
	}{
		{entry, req(CapabilityKindModelLogin, "openai"), CapabilityReady},
		{entry, req(CapabilityKindModelLogin, "anthropic"), CapabilityUnavailable},
		{entry, req(CapabilityKindModelLogin, "zhipu"), CapabilityUnknown},
		{entry, req(CapabilityKindModelLogin, "openai"), CapabilityReady}, // exact id match only
		{entry, req(CapabilityKindEntry, "intake"), CapabilityUnknown},
		// Retired entry/platform-verify: old reported ready never matches (#1187).
		{entry, req(CapabilityKindEntry, "platform-verify"), CapabilityUnknown},
		{entry, req(CapabilityKindEntry, "nonexistent"), CapabilityUnknown},
		{nil, req(CapabilityKindModelLogin, "openai"), CapabilityUnknown}, // old Runner
		{entry, nil, CapabilityUnknown},                                   // no requirement
		{entry, req(CapabilityKindModelLogin, "nope"), CapabilityUnknown}, // untrusted id
		{entry, req("other", "openai"), CapabilityUnknown},                // invalid kind
		{&RunnerCapabilities{}, req(CapabilityKindModelLogin, "openai"), CapabilityUnknown},
		{&RunnerCapabilities{}, req(CapabilityKindEntry, "intake"), CapabilityUnknown},
	}
	for i, tc := range cases {
		if got := CapabilityState(tc.cap, tc.req); got != tc.want {
			t.Fatalf("case %d: got %q, want %q", i, got, tc.want)
		}
	}
	// A nil Intake on an otherwise present block stays unknown.
	if got := CapabilityState(&RunnerCapabilities{}, req(CapabilityKindEntry, "intake")); got != CapabilityUnknown {
		t.Fatalf("nil intake: %q", got)
	}
}

func TestIsLegacyPlatformVerifyAndRetiredMatching(t *testing.T) {
	var nilReq *CapabilityRequirement
	if nilReq.IsLegacyPlatformVerify() {
		t.Fatal("nil requirement must not read as legacy platform-verify")
	}
	legacy := &CapabilityRequirement{Kind: CapabilityKindEntry, ID: PlatformVerifyEntry}
	if !legacy.IsLegacyPlatformVerify() {
		t.Fatal("entry/platform-verify requirement must read as legacy platform-verify")
	}
	others := []*CapabilityRequirement{
		{Kind: CapabilityKindEntry, ID: "intake"},
		{Kind: CapabilityKindModelLogin, ID: PlatformVerifyEntry}, // kind must match
		{Kind: CapabilityKindEntry, ID: "cvexec"},
	}
	for i, r := range others {
		if r.IsLegacyPlatformVerify() {
			t.Errorf("case %d: %v misread as legacy platform-verify", i, r)
		}
	}
	// Old reported ready/unavailable for the retired entry never matches,
	// while a model-login requirement on the same Runner still matches.
	old := &RunnerCapabilities{
		Entries: []EntryCapability{{ID: PlatformVerifyEntry, State: CapabilityReady}},
	}
	for _, state := range []string{CapabilityReady, CapabilityUnavailable} {
		old.Entries[0].State = state
		if got := CapabilityState(old, legacy); got != CapabilityUnknown {
			t.Fatalf("retired platform-verify with old reported %q matched as %q", state, got)
		}
	}
	if got := CapabilityState(old, &CapabilityRequirement{Kind: CapabilityKindModelLogin, ID: "zhipu"}); got != CapabilityUnknown {
		t.Fatalf("other capability requirement misroute: %q", got)
	}
	intake := &RunnerCapabilities{Intake: &IntakeCapability{State: CapabilityReady}}
	if got := CapabilityState(intake, &CapabilityRequirement{Kind: CapabilityKindEntry, ID: "intake"}); got != CapabilityReady {
		t.Fatalf("intake matching broken: %q", got)
	}
	// Old heartbeat entries carrying the retired id still validate.
	if err := old.Validate(); err != nil {
		t.Fatalf("old heartbeat with retired entry must stay valid: %v", err)
	}
}
