package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

// fullCLIBlock is a representative valid #1079 block exercising every new
// shape: all three CLIs with distinct availability/auth/sandbox states,
// a two-level model catalog, and both custom path classes correlating by
// Kind + Index.
func fullCLIBlock(t *testing.T) RunnerCapabilities {
	t.Helper()
	return RunnerCapabilities{
		Platform: mustParsePlatform(t, "darwin/arm64"),
		CLITools: []CLIToolObservation{
			{
				Name:    CLIToolClaude,
				State:   ObservationAvailable,
				Version: "1.0.36",
				Auth:    &CLIToolAuth{State: AuthConfigured},
				Sandbox: &SandboxObservation{State: ObservationAvailable},
			},
			{
				Name:   CLIToolCodex,
				State:  ObservationUnavailable,
				Reason: CLIReasonSandboxRefused,
				Auth:   &CLIToolAuth{State: AuthMissing},
				// Host has the binary; the Mac sandbox refuses it (#1024).
				Sandbox: &SandboxObservation{State: ObservationUnavailable, Reason: CLIReasonSandboxRefused},
			},
			{
				Name:    CLIToolPi,
				State:   ObservationUnknown,
				Reason:  CapabilityReasonProbeFailed,
				Version: "0.4.1",
				Auth:    &CLIToolAuth{State: AuthUnknown, Reason: CapabilityReasonProbeFailed},
			},
		},
		ModelCatalog: []CLIModels{
			{CLI: CLIToolClaude, Models: []string{"sonnet", "claude-sonnet-4-20250514"}},
			{CLI: CLIToolCodex, Models: []string{"gpt-5-codex"}},
			// Namespaced Pi/OpenRouter-style model id: '/' is a logical
			// separator, not a path.
			{CLI: CLIToolPi, Models: []string{"anthropic/claude-sonnet-4"}},
		},
		CustomPaths: []PathObservation{
			{
				Kind: PathKindToolchain, Index: 0, State: ObservationAvailable,
				Tools: []PathTool{{Name: "java", Version: "21.0.2"}, {Name: "javac", Version: "21.0.2"}},
			},
			{Kind: PathKindToolchain, Index: 1, State: ObservationUnavailable, Reason: CLIReasonPathInvalid},
			{Kind: PathKindCLI, Index: 0, State: ObservationAvailable, Tools: []PathTool{{Name: "codex", Version: "0.50.0"}}},
			{Kind: PathKindCLI, Index: 1, State: ObservationUnknown, Reason: CapabilityReasonProbeFailed},
		},
	}
}

func TestCLIObservationValidateAcceptsFullBlock(t *testing.T) {
	c := fullCLIBlock(t)
	if err := c.Validate(); err != nil {
		t.Fatalf("valid #1079 block rejected: %v", err)
	}
}

// TestObservationStatesUseAvailableNotReady pins the literal vocabulary:
// the new observations speak `available`, never the #1064 `ready`, while
// the #1064 fields keep `ready`.
func TestObservationStatesUseAvailableNotReady(t *testing.T) {
	if ObservationAvailable != "available" || ObservationUnavailable != "unavailable" || ObservationUnknown != "unknown" {
		t.Fatalf("observation state vocabulary drifted: %q %q %q",
			ObservationAvailable, ObservationUnavailable, ObservationUnknown)
	}
	if !ValidObservationState(ObservationAvailable) || ValidObservationState(CapabilityReady) {
		t.Fatal("observation state validation accepts ready or misses available")
	}

	ready := CapabilityReady
	cases := map[string]RunnerCapabilities{
		"cli state ready": {CLITools: []CLIToolObservation{{Name: CLIToolPi, State: ready}}},
		"sandbox state ready": {CLITools: []CLIToolObservation{{
			Name: CLIToolPi, State: ObservationAvailable, Sandbox: &SandboxObservation{State: ready},
		}}},
		"path state ready": {CustomPaths: []PathObservation{{Kind: PathKindCLI, Index: 0, State: ready}}},
		"cli state maybe":  {CLITools: []CLIToolObservation{{Name: CLIToolPi, State: "maybe"}}},
	}
	for name, c := range cases {
		if err := c.Validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// `available` is the valid new-observation value, shared with nothing
	// from the #1064 enum.
	if err := (RunnerCapabilities{CLITools: []CLIToolObservation{{Name: CLIToolPi, State: "available"}}}).Validate(); err != nil {
		t.Errorf("cli state available rejected: %v", err)
	}

	// The existing #1064 fields keep `ready` untouched.
	legacy := RunnerCapabilities{
		ModelLogins: []ModelLoginCapability{{ID: "zhipu", State: CapabilityReady}},
		Intake:      &IntakeCapability{State: CapabilityReady},
	}
	if err := legacy.Validate(); err != nil {
		t.Fatalf("#1064 ready rejected: %v", err)
	}
}

func TestCLIObservationReasonContract(t *testing.T) {
	cli := func(state, reason string) RunnerCapabilities {
		return RunnerCapabilities{CLITools: []CLIToolObservation{{Name: CLIToolPi, State: state, Reason: reason}}}
	}
	sandbox := func(state, reason string) RunnerCapabilities {
		return RunnerCapabilities{CLITools: []CLIToolObservation{{
			Name: CLIToolPi, State: ObservationAvailable, Sandbox: &SandboxObservation{State: state, Reason: reason},
		}}}
	}
	path := func(state, reason string) RunnerCapabilities {
		return RunnerCapabilities{CustomPaths: []PathObservation{{Kind: PathKindCLI, Index: 0, State: state, Reason: reason}}}
	}

	// Every fixed unavailable reason is accepted on unavailable, and no
	// other string is — in particular an empty reason is refused, because
	// the acceptance requires a sanitized single-line cause.
	for _, reason := range CLIProbeReasons() {
		if ValidCLIUnavailableReason(reason) {
			for _, c := range []RunnerCapabilities{cli(ObservationUnavailable, reason), sandbox(ObservationUnavailable, reason), path(ObservationUnavailable, reason)} {
				if err := c.Validate(); err != nil {
					t.Errorf("unavailable with fixed reason %q rejected: %v", reason, err)
				}
			}
		}
	}
	for _, bad := range []string{"", "CLI missing at /home/u/.local/bin/codex", "permission denied", "Ready"} {
		for name, c := range map[string]RunnerCapabilities{
			"cli":     cli(ObservationUnavailable, bad),
			"sandbox": sandbox(ObservationUnavailable, bad),
			"path":    path(ObservationUnavailable, bad),
		} {
			if err := c.Validate(); err == nil {
				t.Errorf("%s unavailable with non-fixed reason %q accepted", name, bad)
			}
		}
	}

	// Unknown accepts only the two #1064 unknown reasons (never an
	// unavailable one and never free text).
	for _, reason := range []string{CapabilityReasonProbeFailed, CapabilityReasonProbeUnsupported} {
		for _, c := range []RunnerCapabilities{cli(ObservationUnknown, reason), sandbox(ObservationUnknown, reason), path(ObservationUnknown, reason)} {
			if err := c.Validate(); err != nil {
				t.Errorf("unknown with fixed reason %q rejected: %v", reason, err)
			}
		}
	}
	for _, bad := range []string{"", CLIReasonNotFound, CLIReasonSandboxRefused, "probe failed on host"} {
		for name, c := range map[string]RunnerCapabilities{
			"cli":     cli(ObservationUnknown, bad),
			"sandbox": sandbox(ObservationUnknown, bad),
			"path":    path(ObservationUnknown, bad),
		} {
			if err := c.Validate(); err == nil {
				t.Errorf("%s unknown with non-fixed reason %q accepted", name, bad)
			}
		}
	}

	// Available carries no reason.
	for name, c := range map[string]RunnerCapabilities{
		"cli":     cli(ObservationAvailable, CLIReasonNotFound),
		"sandbox": sandbox(ObservationAvailable, CapabilityReasonProbeFailed),
		"path":    path(ObservationAvailable, CLIReasonTimeout),
	} {
		if err := c.Validate(); err == nil {
			t.Errorf("%s available with a reason accepted", name)
		}
	}
}

func TestCLIToolAuthContract(t *testing.T) {
	withAuth := func(a *CLIToolAuth) RunnerCapabilities {
		return RunnerCapabilities{CLITools: []CLIToolObservation{{Name: CLIToolClaude, State: ObservationAvailable, Auth: a}}}
	}
	for _, ok := range []*CLIToolAuth{
		nil,
		{State: AuthConfigured},
		{State: AuthMissing},
		{State: AuthUnknown, Reason: CapabilityReasonProbeFailed},
		{State: AuthUnknown, Reason: CapabilityReasonProbeUnsupported},
	} {
		if err := withAuth(ok).Validate(); err != nil {
			t.Errorf("auth %+v rejected: %v", ok, err)
		}
	}
	// Auth states are distinct from availability: `available` and `ready`
	// are not auth states.
	for _, bad := range []*CLIToolAuth{
		{State: ObservationAvailable},
		{State: CapabilityReady},
		{State: AuthConfigured, Reason: CapabilityReasonProbeFailed},
		{State: AuthMissing, Reason: CapabilityReasonProbeFailed},
		{State: AuthUnknown},
		{State: AuthUnknown, Reason: CLIReasonNotFound},
		{State: AuthUnknown, Reason: "not logged in"},
	} {
		if err := withAuth(bad).Validate(); err == nil {
			t.Errorf("auth %+v accepted", bad)
		}
	}
}

func TestCLIToolObservationIdentityAndText(t *testing.T) {
	tool := func(name, version string) RunnerCapabilities {
		return RunnerCapabilities{CLITools: []CLIToolObservation{{Name: name, State: ObservationUnknown, Reason: CapabilityReasonProbeFailed, Version: version}}}
	}
	for _, name := range []string{CLIToolClaude, CLIToolCodex, CLIToolPi} {
		if err := tool(name, "1.2.3").Validate(); err != nil {
			t.Errorf("trusted CLI %q rejected: %v", name, err)
		}
	}
	for _, bad := range []string{"", "gemini", "Claude", "claude-code", "codex/codex"} {
		if err := tool(bad, "").Validate(); err == nil {
			t.Errorf("untrusted CLI name %q accepted", bad)
		}
	}
	// Version is logical text: no path separators, tilde anchors, control
	// characters or line breaks, and bounded.
	for _, bad := range []string{
		"/usr/local/bin/claude", "~/bin/codex", `C:\tools\pi.exe`, "1.0\n2.0", "1.0\x002", strings.Repeat("9", 65),
	} {
		if err := tool(CLIToolClaude, bad).Validate(); err == nil {
			t.Errorf("invalid version %q accepted", bad)
		}
	}
	for _, ok := range []string{"1.0.36 (Claude Code)", "0.50.0", "2025.08.1"} {
		if err := tool(CLIToolClaude, ok).Validate(); err != nil {
			t.Errorf("valid version %q rejected: %v", ok, err)
		}
	}

	dup := RunnerCapabilities{CLITools: []CLIToolObservation{
		{Name: CLIToolPi, State: ObservationUnknown, Reason: CapabilityReasonProbeFailed},
		{Name: CLIToolPi, State: ObservationUnavailable, Reason: CLIReasonTimeout},
	}}
	if err := dup.Validate(); err == nil {
		t.Error("duplicate CLI observation accepted")
	}
}

func TestCLIModelsCatalog(t *testing.T) {
	catalog := func(cli string, models ...string) RunnerCapabilities {
		return RunnerCapabilities{ModelCatalog: []CLIModels{{CLI: cli, Models: models}}}
	}
	// A namespaced model id keeps '/' segments but refuses absolute paths,
	// tilde paths, dot traversal and backslashes.
	good := [][]string{
		nil,
		{"sonnet"},
		{"gpt-5-codex", "claude-sonnet-4-20250514"},
		{"anthropic/claude-sonnet-4"},
		{"anthropic/claude-sonnet-4", "qwen2.5-coder:7b"},
	}
	for _, models := range good {
		for _, cli := range []string{CLIToolClaude, CLIToolCodex, CLIToolPi} {
			if err := catalog(cli, models...).Validate(); err != nil {
				t.Errorf("%s models %q rejected: %v", cli, models, err)
			}
		}
	}
	for _, bad := range []string{
		"",
		"/usr/local/models/foo",     // absolute path
		"~/models/sonnet",           // tilde path
		"anthropic//claude",         // empty segment
		"/anthropic/claude",         // leading slash (absolute)
		"anthropic/claude/",         // trailing slash
		"anthropic/../claude",       // traversal
		"./claude",                  // dot segment
		"..",                        // traversal
		`anthropic\claude-sonnet-4`, // backslash
		"sonnet\nopus",              // line break
		strings.Repeat("m", 129),    // over bound
	} {
		if err := catalog(CLIToolPi, bad).Validate(); err == nil {
			t.Errorf("invalid model name %q accepted", bad)
		}
	}
	if err := catalog("gemini", "x").Validate(); err == nil {
		t.Error("untrusted catalog CLI accepted")
	}
	if err := catalog(CLIToolPi, "sonnet", "sonnet").Validate(); err == nil {
		t.Error("duplicate model accepted")
	}
	dupCatalog := RunnerCapabilities{ModelCatalog: []CLIModels{
		{CLI: CLIToolPi, Models: []string{"a"}}, {CLI: CLIToolPi},
	}}
	if err := dupCatalog.Validate(); err == nil {
		t.Error("duplicate catalog entry accepted")
	}
}

func TestCustomPathObservation(t *testing.T) {
	obs := func(o PathObservation) RunnerCapabilities {
		return RunnerCapabilities{CustomPaths: []PathObservation{o}}
	}
	good := []PathObservation{
		{Kind: PathKindToolchain, Index: 0, State: ObservationAvailable, Tools: []PathTool{{Name: "java", Version: "21.0.2"}}},
		{Kind: PathKindToolchain, Index: 1, State: ObservationUnavailable, Reason: CLIReasonPathInvalid},
		{Kind: PathKindCLI, Index: 0, State: ObservationUnknown, Reason: CapabilityReasonProbeUnsupported},
		{Kind: PathKindCLI, Index: 3, State: ObservationAvailable},
	}
	for _, o := range good {
		if err := obs(o).Validate(); err != nil {
			t.Errorf("valid path observation %+v rejected: %v", o, err)
		}
	}
	bad := []PathObservation{
		{Kind: "path", Index: 0, State: ObservationAvailable},
		{Kind: "", Index: 0, State: ObservationAvailable},
		{Kind: PathKindCLI, Index: -1, State: ObservationAvailable},
		{Kind: PathKindCLI, Index: 0, State: ObservationUnavailable}, // missing fixed reason
		{Kind: PathKindCLI, Index: 0, State: ObservationAvailable, Reason: CLIReasonTimeout},
		{Kind: PathKindCLI, Index: 0, State: ObservationAvailable, Tools: []PathTool{{Name: "/usr/bin/java"}}},
		{Kind: PathKindCLI, Index: 0, State: ObservationAvailable, Tools: []PathTool{{Name: "java", Version: "~/jdk"}}},
		{Kind: PathKindCLI, Index: 0, State: ObservationAvailable, Tools: []PathTool{{Name: "java"}, {Name: "java"}}},
	}
	for _, o := range bad {
		if err := obs(o).Validate(); err == nil {
			t.Errorf("invalid path observation %+v accepted", o)
		}
	}
	// Correlation key is Kind + Index: same index in different kinds is
	// fine, same kind + same index is a duplicate.
	if err := (RunnerCapabilities{CustomPaths: []PathObservation{
		{Kind: PathKindToolchain, Index: 0, State: ObservationAvailable},
		{Kind: PathKindCLI, Index: 0, State: ObservationAvailable},
	}}).Validate(); err != nil {
		t.Errorf("same index across kinds rejected: %v", err)
	}
	if err := (RunnerCapabilities{CustomPaths: []PathObservation{
		{Kind: PathKindCLI, Index: 1, State: ObservationAvailable},
		{Kind: PathKindCLI, Index: 1, State: ObservationUnavailable, Reason: CLIReasonTimeout},
	}}).Validate(); err == nil {
		t.Error("duplicate kind+index accepted")
	}
}

// TestCLICapabilitiesWireCompatibility pins the additive wire contract:
// an older Runner's block has none of the new keys, a zero block omits
// them, and a full block round-trips through JSON unchanged.
func TestCLICapabilitiesWireCompatibility(t *testing.T) {
	// Legacy block: no new keys present, decodes and validates.
	var legacy RunnerCapabilities
	if err := json.Unmarshal([]byte(`{"model_logins":[{"id":"zhipu","state":"ready"}],"intake":{"state":"ready"}}`), &legacy); err != nil {
		t.Fatalf("legacy block decode: %v", err)
	}
	if err := legacy.Validate(); err != nil {
		t.Fatalf("legacy block rejected: %v", err)
	}
	if legacy.CLITools != nil || legacy.ModelCatalog != nil || legacy.CustomPaths != nil {
		t.Fatalf("legacy block grew #1079 fields: %+v", legacy)
	}

	// A zero block never emits the new keys.
	raw, err := json.Marshal(RunnerCapabilities{})
	if err != nil {
		t.Fatalf("marshal zero: %v", err)
	}
	for _, key := range []string{"cli_tools", "model_catalog", "custom_paths"} {
		if strings.Contains(string(raw), key) {
			t.Errorf("zero block emits %q: %s", key, raw)
		}
	}

	// Full block round-trips, and the keys are the agreed wire names.
	c := fullCLIBlock(t)
	raw, err = json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal full: %v", err)
	}
	for _, key := range []string{`"cli_tools"`, `"model_catalog"`, `"custom_paths"`, `"auth"`, `"sandbox"`, `"tools"`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("full block omits %s: %s", key, raw)
		}
	}
	var back RunnerCapabilities
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("decode round-trip: %v", err)
	}
	if err := back.Validate(); err != nil {
		t.Fatalf("round-tripped block rejected: %v", err)
	}
	if len(back.CLITools) != 3 || len(back.ModelCatalog) != 3 || len(back.CustomPaths) != 4 {
		t.Fatalf("round-trip lost entries: %+v", back)
	}
	// An omitted catalog entry's models vs an explicitly present empty
	// entry are distinguishable: a present entry decodes with a nil slice.
	var empty RunnerCapabilities
	if err := json.Unmarshal([]byte(`{"model_catalog":[{"cli":"pi"}]}`), &empty); err != nil {
		t.Fatalf("empty catalog decode: %v", err)
	}
	if len(empty.ModelCatalog) != 1 || empty.ModelCatalog[0].CLI != CLIToolPi || empty.ModelCatalog[0].Models != nil {
		t.Fatalf("present-empty catalog entry lost: %+v", empty.ModelCatalog)
	}
	if err := empty.Validate(); err != nil {
		t.Fatalf("present-empty catalog entry rejected: %v", err)
	}
}

// TestCLIProbeReasonsExhaustive pins the fixed enumerations: every reason
// CLIProbeReasons names is either an unknown reason or an unavailable
// reason (never both, never neither), and every unavailable reason is
// distinct.
func TestCLIProbeReasonsExhaustive(t *testing.T) {
	seen := make(map[string]bool)
	for _, r := range CLIProbeReasons() {
		if seen[r] {
			t.Errorf("reason %q listed twice", r)
		}
		seen[r] = true
		if ValidCapabilityReason(r) == ValidCLIUnavailableReason(r) {
			t.Errorf("reason %q must be exactly one of unknown/unavailable", r)
		}
	}
	for _, r := range []string{CapabilityReasonProbeFailed, CapabilityReasonProbeUnsupported} {
		if !seen[r] {
			t.Errorf("unknown reason %q missing from CLIProbeReasons", r)
		}
	}
}
