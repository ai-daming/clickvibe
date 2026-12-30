package server

// Issue #1079 Server-side coverage of the additive AI CLI, model catalog and
// custom path blocks riding the existing #1064 capability heartbeat registry.
// The fixture is a literal RunnerSnapshot payload (exactly what a Runner
// would post); nothing here executes a Runner CLI probe or a sandbox.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// cli1079Block builds one full #1079 Additive block: three CLI tools with
// distinct states, a two-level model catalog and both custom path classes.
func cli1079Block(t *testing.T) *p.RunnerCapabilities {
	t.Helper()
	return &p.RunnerCapabilities{
		Platform: capPlatform(t, "darwin/arm64"),
		ModelLogins: []p.ModelLoginCapability{
			{ID: "openai", State: p.CapabilityReady},
		},
		CLITools: []p.CLIToolObservation{
			{
				Name:    p.CLIToolClaude,
				State:   p.ObservationAvailable,
				Version: "2.1.0",
				Auth:    &p.CLIToolAuth{State: p.AuthConfigured},
				Sandbox: &p.SandboxObservation{State: p.ObservationAvailable},
			},
			{
				Name:    p.CLIToolCodex,
				State:   p.ObservationUnavailable,
				Reason:  p.CLIReasonSandboxRefused,
				Version: "0.50.0",
				Auth:    &p.CLIToolAuth{State: p.AuthMissing},
				Sandbox: &p.SandboxObservation{State: p.ObservationUnavailable, Reason: p.CLIReasonSandboxRefused},
			},
			{
				Name:    p.CLIToolPi,
				State:   p.ObservationUnknown,
				Reason:  p.CapabilityReasonProbeFailed,
				Version: "0.4.1",
				Auth:    &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeFailed},
			},
		},
		ModelCatalog: []p.CLIModels{
			{CLI: p.CLIToolClaude, Models: []string{"sonnet", "claude-sonnet-4-20250514"}},
			{CLI: p.CLIToolCodex, Models: []string{"gpt-5-codex"}},
			// Explicitly present, empty model list reads as "no models".
			{CLI: p.CLIToolPi},
		},
		CustomPaths: []p.PathObservation{
			{
				Kind: p.PathKindToolchain, Index: 0, State: p.ObservationAvailable,
				Tools: []p.PathTool{{Name: "java", Version: "21.0.2"}, {Name: "javac", Version: "21.0.2"}},
			},
			{Kind: p.PathKindToolchain, Index: 1, State: p.ObservationUnavailable, Reason: p.CLIReasonPathInvalid},
			{Kind: p.PathKindCLI, Index: 0, State: p.ObservationAvailable, Tools: []p.PathTool{{Name: "codex", Version: "0.50.0"}}},
			{Kind: p.PathKindCLI, Index: 1, State: p.ObservationUnknown, Reason: p.CapabilityReasonProbeFailed},
		},
	}
}

// TestCLICapabilityFieldsRoundTripHTTPHeartbeatStatusAndFacts1079 proves the
// new #1079 fields travel through the real existing entry points: the
// heartbeat-capabilities HTTP route stores them in the one heartbeat
// registry, GET /api/status projects the online Runner's block, and the
// authenticated runner-capabilities query returns the identical block to a
// claiming Team. The payload is a literal Runner snapshot, not probe output.
func TestCLICapabilityFieldsRoundTripHTTPHeartbeatStatusAndFacts1079(t *testing.T) {
	t.Parallel()
	_, _, _, clock, h := capTestServer(t)
	a := nodeID("cli1079-roundtrip")
	want := cli1079Block(t)
	capHeartbeat(t, h, a, want)

	v, raw := capStatusJSON(t, h)
	if len(v.Runners) != 1 || !v.Runners[0].Online || v.Runners[0].Capabilities == nil {
		t.Fatalf("online capability missing after #1079 report: %+v", v.Runners)
	}
	got := v.Runners[0].Capabilities
	for _, key := range []string{`"cli_tools"`, `"model_catalog"`, `"custom_paths"`, `"auth"`, `"sandbox"`, `"tools"`} {
		if !strings.Contains(raw, key) {
			t.Errorf("status response lost %s: %s", key, raw)
		}
	}
	assertCLI1079Block(t, got, want)
	// A present catalog entry with no models survives the status projection
	// as a present entry (not dropped and not turned into "unknown").
	for _, m := range got.ModelCatalog {
		if m.CLI == p.CLIToolPi && len(m.Models) != 0 {
			t.Fatalf("present-empty pi catalog gained models: %+v", m)
		}
	}

	// Claiming Team reads the identical online facts through the existing
	// runner-capabilities route.
	code, j := capClaimHTTP(t, h, "cli1079-claim", a, "darwin/arm64")
	if code != http.StatusOK || j.Claim == "" {
		t.Fatalf("claim: %d %+v", code, j)
	}
	w, facts := capFactsHTTP(t, h, j.Claim)
	if w.Code != http.StatusOK || len(facts.Runners) != 1 || facts.Runners[0].Capabilities == nil {
		t.Fatalf("facts: %d %+v %s", w.Code, facts, w.Body.String())
	}
	if err := facts.Validate(); err != nil {
		t.Fatalf("facts validate: %v", err)
	}
	assertCLI1079Block(t, facts.Runners[0].Capabilities, want)

	// The new fields never leak into the offline view alongside the #1064
	// capability block, and the online facts view empties.
	clock.Add(runnerOfflineAfter)
	if _, body := capStatusJSON(t, h); strings.Contains(body, "cli_tools") || strings.Contains(body, "model_catalog") || strings.Contains(body, "custom_paths") {
		t.Fatalf("offline stale #1079 capability leaked into status: %s", body)
	}
	w, facts = capFactsHTTP(t, h, j.Claim)
	if w.Code != http.StatusOK || len(facts.Runners) != 0 || !strings.Contains(w.Body.String(), `"runners":[]`) {
		t.Fatalf("offline facts must be a confirmed empty list: %d %s", w.Code, w.Body.String())
	}
}

func assertCLI1079Block(t *testing.T, got, want *p.RunnerCapabilities) {
	t.Helper()
	if got == nil || want == nil {
		t.Fatalf("capabilities nil: got=%v want=%v", got, want)
	}
	gb, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	wb, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if string(gb) != string(wb) {
		t.Fatalf("capability block drifted through the registry:\n got: %s\nwant: %s", gb, wb)
	}
}

// TestCLICapabilitiesLegacyPayloadCompatibility1079 pins that an old Runner
// payload (no #1079 keys at all) still beats, stores and projects on both
// the capability route and the plain legacy route, and that the old block
// never gains the new fields. A legacy same-process beat without
// capabilities keeps the last reported #1079 block until the existing carry
// TTL expires.
func TestCLICapabilitiesLegacyPayloadCompatibility1079(t *testing.T) {
	t.Parallel()
	_, _, _, clock, h := capTestServer(t)

	// Old capability heartbeat payload: only #1064 keys.
	old := nodeID("cli1079-old")
	oldBody := `{"id":"` + old + `","capacity":1,"active":0,"version":"dev","started_at":"` + startedAt + `","capabilities":{"platform":{"goos":"linux","goarch":"amd64"},"model_logins":[{"id":"zhipu","state":"ready"}]}}`
	r := httptest.NewRequest("POST", execPath+"heartbeat-capabilities", strings.NewReader(oldBody))
	r.Header.Set("Authorization", "Bearer exec-secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("old capability heartbeat: %d %s", w.Code, w.Body.String())
	}
	v, raw := capStatusJSON(t, h)
	if len(v.Runners) != 1 || v.Runners[0].Capabilities == nil {
		t.Fatalf("old capability report lost: %s", raw)
	}
	oc := v.Runners[0].Capabilities
	if oc.CLITools != nil || oc.ModelCatalog != nil || oc.CustomPaths != nil {
		t.Fatalf("old payload grew #1079 fields: %+v", oc)
	}
	for _, key := range []string{"cli_tools", "model_catalog", "custom_paths"} {
		if strings.Contains(raw, key) {
			t.Fatalf("old payload emitted %q: %s", key, raw)
		}
	}
	if len(oc.ModelLogins) != 1 || oc.ModelLogins[0].State != p.CapabilityReady {
		t.Fatalf("old model login lost: %+v", oc.ModelLogins)
	}

	// A plain (pre-#1064) legacy heartbeat still beats and stores its record.
	legacy := nodeID("cli1079-legacy")
	if w := heartbeatPost(h, "exec-secret", snapJSON(legacy, "dev", 1, 0)); w.Code != http.StatusOK {
		t.Fatalf("legacy heartbeat: %d %s", w.Code, w.Body.String())
	}
	v, raw = capStatusJSON(t, h)
	if len(v.Runners) != 2 {
		t.Fatalf("legacy heartbeat not stored: %s", raw)
	}
	for _, rv := range v.Runners {
		if rv.ID == legacy && rv.Capabilities != nil {
			t.Fatalf("legacy payload gained capabilities: %+v", rv.Capabilities)
		}
	}

	// The plain legacy route also accepts a full #1079 block and stores it:
	// the credential scan covers it there too (see the rejection test).
	newID := nodeID("cli1079-legacyblock")
	want := cli1079Block(t)
	if w := capHeartbeatJSON(t, h, "heartbeat", newID, startedAt, want); w.Code != http.StatusOK {
		t.Fatalf("legacy route with #1079 block: %d %s", w.Code, w.Body.String())
	}
	v, _ = capStatusJSON(t, h)
	found := false
	for _, rv := range v.Runners {
		if rv.ID == newID {
			found = true
			assertCLI1079Block(t, rv.Capabilities, want)
		}
	}
	if !found {
		t.Fatal("legacy-route #1079 report missing from status")
	}

	// A later legacy beat (no capability block) from the same process keeps
	// the last real #1079 report until the existing carry TTL, then clears.
	if w := heartbeatPost(h, "exec-secret", snapJSON(newID, "dev", 1, 0)); w.Code != http.StatusOK {
		t.Fatalf("legacy carry beat: %d %s", w.Code, w.Body.String())
	}
	v, _ = capStatusJSON(t, h)
	for _, rv := range v.Runners {
		if rv.ID == newID {
			assertCLI1079Block(t, rv.Capabilities, want)
		}
	}
	clock.Add(capabilityCarryTTL + time.Second)
	if w := heartbeatPost(h, "exec-secret", snapJSON(newID, "dev", 1, 0)); w.Code != http.StatusOK {
		t.Fatalf("legacy expiry beat: %d %s", w.Code, w.Body.String())
	}
	v, _ = capStatusJSON(t, h)
	for _, rv := range v.Runners {
		if rv.ID == newID && rv.Capabilities != nil {
			t.Fatalf("expired #1079 carry stayed current: %+v", rv.Capabilities)
		}
	}
}

// TestCLICapabilitiesCredentialRejection1079 proves the existing fixed-token
// credential scan now covers every #1079 freely-formatted string field on
// both heartbeat routes: the Runner's shared token and the admin password
// embedded in a CLI version, a model name, a path tool name/version are
// refused with 422 and the credential is never echoed. The scan is also
// exercised directly for the fixed-token positions and for the no-false-
// positive rule a short credential appearing inside a fixed token needs.
func TestCLICapabilitiesCredentialRejection1079(t *testing.T) {
	t.Parallel()
	_, _, _, _, h := capTestServer(t)
	a := nodeID("cli1079-cred")

	// Each HTTP case embeds the credential verbatim inside one free-form
	// #1079 value that still passes structural validation.
	cases := map[string]func(cred string) *p.RunnerCapabilities{
		"cli-version": func(cred string) *p.RunnerCapabilities {
			return &p.RunnerCapabilities{CLITools: []p.CLIToolObservation{{
				Name: p.CLIToolClaude, State: p.ObservationAvailable, Version: "1.0-" + cred,
			}}}
		},
		"model-name": func(cred string) *p.RunnerCapabilities {
			return &p.RunnerCapabilities{ModelCatalog: []p.CLIModels{{
				CLI: p.CLIToolPi, Models: []string{"models/" + cred},
			}}}
		},
		"path-tool-name": func(cred string) *p.RunnerCapabilities {
			return &p.RunnerCapabilities{CustomPaths: []p.PathObservation{{
				Kind: p.PathKindToolchain, Index: 0, State: p.ObservationAvailable,
				Tools: []p.PathTool{{Name: "java-" + cred}},
			}}}
		},
		"path-tool-version": func(cred string) *p.RunnerCapabilities {
			return &p.RunnerCapabilities{CustomPaths: []p.PathObservation{{
				Kind: p.PathKindCLI, Index: 0, State: p.ObservationAvailable,
				Tools: []p.PathTool{{Name: "codex", Version: "v" + cred}},
			}}}
		},
	}
	for name, makeCaps := range cases {
		for _, cred := range []string{"exec-secret", "pass"} {
			body, err := json.Marshal(p.RunnerSnapshot{
				ID: a, Version: "dev", Capacity: 1, StartedAt: mustTime(t, startedAt),
				Capabilities: makeCaps(cred),
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"heartbeat-capabilities", "heartbeat"} {
				r := httptest.NewRequest("POST", execPath+path, strings.NewReader(string(body)))
				r.Header.Set("Authorization", "Bearer exec-secret")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != http.StatusUnprocessableEntity {
					t.Errorf("%s/%s: credential-bearing #1079 report accepted: %d %s", name, path, w.Code, w.Body.String())
				}
				if strings.Contains(w.Body.String(), cred) || strings.Contains(w.Body.String(), "cli_tools") {
					t.Errorf("%s/%s: credential or payload echoed: %s", name, path, w.Body.String())
				}
			}
		}
	}

	// Nothing above was stored: status shows no Runner for this id.
	if v, raw := capStatusJSON(t, h); len(v.Runners) != 0 {
		t.Fatalf("credential-bearing report was stored: %s", raw)
	}

	// Fixed-token positions use exact equality: a credential that happens to
	// equal a fixed value is refused, while a short credential that merely
	// appears inside one is not a leak.
	secretCaps := &p.RunnerCapabilities{CLITools: []p.CLIToolObservation{{
		Name: p.CLIToolPi, State: p.ObservationAvailable,
	}}}
	if !capabilitiesCarryCredential(secretCaps, p.ObservationAvailable) {
		t.Fatal("credential identical to a fixed enum value escaped the scan")
	}
	if capabilitiesCarryCredential(secretCaps, "a") {
		t.Fatal("short credential inside a fixed token was reported as a leak")
	}
	if capabilitiesCarryCredential(cli1079Block(t), "exec-secret") || capabilitiesCarryCredential(cli1079Block(t), "pass") {
		t.Fatal("clean #1079 block flagged as credential-bearing")
	}
	// Every free-form position (version, model name, tool name/version) is
	// scanned by substring, even inside otherwise valid logical text.
	for name, caps := range map[string]*p.RunnerCapabilities{
		"cli version":       cases["cli-version"]("tok"),
		"model name":        cases["model-name"]("tok"),
		"path tool name":    cases["path-tool-name"]("tok"),
		"path tool version": cases["path-tool-version"]("tok"),
	} {
		if !capabilitiesCarryCredential(caps, "tok") {
			t.Errorf("free-form %s position escaped the credential scan", name)
		}
	}
}

// TestCLICapabilitiesValidationRejectsMalformed1079 proves malformed #1079
// blocks are refused on both existing routes with a bounded 422 and never
// stored. It rides the same HTTP entry points as the #1064 rejection matrix.
func TestCLICapabilitiesValidationRejectsMalformed1079(t *testing.T) {
	t.Parallel()
	_, _, _, _, h := capTestServer(t)
	a := nodeID("cli1079-bad")
	bad := []string{
		`{"cli_tools":[{"name":"gemini","state":"available"}]}`,
		`{"cli_tools":[{"name":"pi","state":"ready"}]}`,
		`{"cli_tools":[{"name":"pi","state":"unavailable"}]}`,
		`{"cli_tools":[{"name":"pi","state":"unavailable","reason":"not-found at /home/u/.local/bin/pi"}]}`,
		`{"cli_tools":[{"name":"pi","state":"available","version":"/usr/local/bin/pi"}]}`,
		`{"cli_tools":[{"name":"pi","state":"available","auth":{"state":"available"}}]}`,
		`{"cli_tools":[{"name":"pi","state":"available","sandbox":{"state":"unknown"}}]}`,
		`{"cli_tools":[{"name":"pi","state":"available"},{"name":"pi","state":"unknown","reason":"probe-failed"}]}`,
		`{"model_catalog":[{"cli":"pi","models":["~/models/x"]}]}`,
		`{"model_catalog":[{"cli":"pi","models":["a","a"]}]}`,
		`{"custom_paths":[{"kind":"path","index":0,"state":"available"}]}`,
		`{"custom_paths":[{"kind":"cli","index":-1,"state":"available"}]}`,
		`{"custom_paths":[{"kind":"cli","index":0,"state":"available","tools":[{"name":"/usr/bin/codex"}]}]}`,
		`{"custom_paths":[{"kind":"cli","index":0,"state":"available"},{"kind":"cli","index":0,"state":"unknown","reason":"probe-failed"}]}`,
	}
	for _, block := range bad {
		body := `{"id":"` + a + `","capacity":1,"active":0,"version":"dev","started_at":"` + startedAt + `","capabilities":` + block + `}`
		for _, path := range []string{"heartbeat-capabilities", "heartbeat"} {
			r := httptest.NewRequest("POST", execPath+path, strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer exec-secret")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s: malformed #1079 block accepted (%s): %d %s", path, block, w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "cli_tools") || strings.Contains(w.Body.String(), "/home/u") {
				t.Errorf("%s: malformed payload echoed: %s", path, w.Body.String())
			}
		}
	}
	if v, raw := capStatusJSON(t, h); len(v.Runners) != 0 {
		t.Fatalf("malformed #1079 report was stored: %s", raw)
	}
}

// TestCloneRunnerCapabilitiesDeepCopiesNested1079 proves the registry clone
// shares no nested memory with the reporter's snapshot: mutating every
// nested slice and sub-observation pointer after cloning leaves the stored
// block untouched, while nil and present-empty slices keep their wire
// distinction.
func TestCloneRunnerCapabilitiesDeepCopiesNested1079(t *testing.T) {
	t.Parallel()
	src := cli1079Block(t)
	clone := cloneRunnerCapabilities(src)
	assertCLI1079Block(t, clone, src)

	// Mutate every nested field of the source.
	src.Platform.GOOS = "windows"
	src.CLITools[0].State = "tampered"
	src.CLITools[0].Auth.State = p.AuthMissing
	src.CLITools[0].Sandbox.State = p.ObservationUnavailable
	src.ModelCatalog[0].Models[0] = "tampered"
	src.CustomPaths[0].Tools[0].Name = "tampered"
	for _, key := range []struct {
		name string
		ok   bool
	}{
		{"platform", clone.Platform.GOOS == "darwin"},
		{"cli state", clone.CLITools[0].State == p.ObservationAvailable},
		{"cli auth", clone.CLITools[0].Auth.State == p.AuthConfigured},
		{"cli sandbox", clone.CLITools[0].Sandbox.State == p.ObservationAvailable},
		{"model", clone.ModelCatalog[0].Models[0] == "sonnet"},
		{"path tool", clone.CustomPaths[0].Tools[0].Name == "java"},
	} {
		if !key.ok {
			t.Errorf("clone shares memory with the reporter's snapshot: %s mutated", key.name)
		}
	}
	if err := clone.Validate(); err != nil {
		t.Fatalf("clone after source mutation is invalid: %v", err)
	}

	// nil stays nil and an explicitly present empty slice stays non-nil
	// empty after the clone, matching how the #1064 slices are handled; the
	// wire form of nil and present-empty is identical (both omitempty).
	empty := &p.RunnerCapabilities{
		CLITools:     []p.CLIToolObservation{},
		ModelCatalog: []p.CLIModels{{CLI: p.CLIToolPi, Models: []string{}}},
		CustomPaths:  []p.PathObservation{},
	}
	ec := cloneRunnerCapabilities(empty)
	if ec.CLITools == nil || ec.CustomPaths == nil {
		t.Fatalf("present-empty top-level list turned nil: %+v", ec)
	}
	if ec.ModelCatalog[0].Models == nil {
		t.Fatalf("present-empty catalog models turned nil: %+v", ec.ModelCatalog[0])
	}
	if got := cloneRunnerCapabilities(&p.RunnerCapabilities{}); got.CLITools != nil || got.ModelCatalog != nil || got.CustomPaths != nil {
		t.Fatalf("nil lists gained emptiness: %+v", got)
	}
	if n := cloneRunnerCapabilities(nil); n != nil {
		t.Fatalf("nil block cloned to %+v", n)
	}
}
