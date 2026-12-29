package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

// Contract tests for the #1025 wave 1 shared wire and evidence primitives.

func validEnvMissing() *EnvMissing {
	return &EnvMissing{
		Base:          "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Head:          "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		CandidateBase: "cccccccccccccccccccccccccccccccccccccccc",
		Synth:         "dddddddddddddddddddddddddddddddddddddddd",
		SynthTree:     "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		CheckIndex:    2,
		ArgvDigest:    EnvMissingArgvDigest([]string{"go", "test", "./..."}),
		Tool:          "go",
		Version:       "1.22.5",
		Stage:         EnvStageProvision,
		Cause:         "go 1.22.5 (provision stage, command \"go\"): download refused",
		Platform:      RunnerPlatform{GOOS: "linux", GOARCH: "amd64"},
	}
}

func TestEnvMissingValidAcceptsWellFormedReport(t *testing.T) {
	m := validEnvMissing()
	if !m.Valid() {
		t.Fatalf("well-formed report rejected: %+v", m)
	}
}

func TestEnvMissingValidRejectsUnprovedShapes(t *testing.T) {
	cases := map[string]func(m *EnvMissing){
		"bad base":                         func(m *EnvMissing) { m.Base = "zz" },
		"bad synth tree":                   func(m *EnvMissing) { m.SynthTree = "short" },
		"negative check index":             func(m *EnvMissing) { m.CheckIndex = -1 },
		"bad argv digest":                  func(m *EnvMissing) { m.ArgvDigest = "AB" + m.ArgvDigest[2:] },
		"unknown stage":                    func(m *EnvMissing) { m.Stage = "exit-1" },
		"unknown tool":                     func(m *EnvMissing) { m.Tool = "rust" },
		"empty cause":                      func(m *EnvMissing) { m.Cause = "" },
		"multiline cause":                  func(m *EnvMissing) { m.Cause = "a\nb" },
		"control char cause":               func(m *EnvMissing) { m.Cause = "a\x07b" },
		"unknown platform":                 func(m *EnvMissing) { m.Platform = RunnerPlatform{} },
		"bad platform value":               func(m *EnvMissing) { m.Platform = RunnerPlatform{GOOS: "linux x", GOARCH: "amd64"} },
		"unconfigured outside cache stage": func(m *EnvMissing) { m.CacheUnconfigured = true },
		"unconfigured with unknown stage":  func(m *EnvMissing) { m.CacheUnconfigured = true; m.Stage = "exit-1" },
	}
	for name, mutate := range cases {
		m := validEnvMissing()
		mutate(m)
		if m.Valid() {
			t.Errorf("%s: report accepted, want unproved", name)
		}
	}
}

func TestEnvMissingValidAcceptsEmptyVersionAndTool(t *testing.T) {
	m := validEnvMissing()
	m.Tool = ""
	m.Version = ""
	if !m.Valid() {
		t.Errorf("report without family/version rejected; a refusal may precede any version choice")
	}
}

func TestEnvMissingValidAcceptsCacheUnconfiguredProof(t *testing.T) {
	m := validEnvMissing()
	m.Stage = EnvStageCache
	m.CacheUnconfigured = true
	if !m.Valid() {
		t.Fatalf("cache-stage unconfigured proof rejected")
	}
	// The marker is only ever sent at the cache stage; the same JSON key
	// previously carried the observation flag and must not be read back
	// into EnvObservation facts.
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), `"cache_unconfigured":true`) {
		t.Fatalf("wire key lost: %s", b)
	}
}

func TestEnvMissingValidRejectsOverlongCause(t *testing.T) {
	m := validEnvMissing()
	m.Cause = strings.Repeat("a", 513)
	if m.Valid() {
		t.Errorf("over-long cause accepted")
	}
}

func TestEnvMissingArgvDigestChangesWithArgv(t *testing.T) {
	a := EnvMissingArgvDigest([]string{"go", "test", "./..."})
	b := EnvMissingArgvDigest([]string{"go", "test", "./other/..."})
	if a == b {
		t.Fatalf("digests equal for different argv")
	}
	if a != EnvMissingArgvDigest([]string{"go", "test", "./..."}) {
		t.Fatalf("digest not stable for the same argv")
	}
	if len(a) != 64 {
		t.Fatalf("digest length = %d, want 64", len(a))
	}
}

func TestValidEnvStageFixedVocabulary(t *testing.T) {
	for _, s := range []string{"spec", "host-entry", "cache", "release-path", "write-guard", "provision", "validate", "release-entry", "npm"} {
		if !ValidEnvStage(s) {
			t.Errorf("stage %q rejected", s)
		}
	}
	if ValidEnvStage("") || ValidEnvStage("exit-1") {
		t.Errorf("empty or invented stage accepted")
	}
}

func TestEnvObservationValid(t *testing.T) {
	ok := &EnvObservation{
		Platform: RunnerPlatform{GOOS: "darwin", GOARCH: "arm64"},
		Tools: []EnvToolFact{
			{Tool: "go", Version: "1.22.5", Sibling: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Cache: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
			{Tool: "node", Version: "20.12.2"},
		},
	}
	if !ok.Valid() {
		t.Fatalf("well-formed observation rejected")
	}
	bad := map[string]func(o *EnvObservation){
		"unknown platform":   func(o *EnvObservation) { o.Platform = RunnerPlatform{} },
		"duplicate family":   func(o *EnvObservation) { o.Tools[1].Tool = "go" },
		"unknown family":     func(o *EnvObservation) { o.Tools[0].Tool = "rust" },
		"empty family":       func(o *EnvObservation) { o.Tools[0].Tool = "" },
		"non-hex cache":      func(o *EnvObservation) { o.Tools[0].Cache = "not-hex" },
		"non-hex sibling":    func(o *EnvObservation) { o.Tools[0].Sibling = "not-hex" },
		"overlong sibling":   func(o *EnvObservation) { o.Tools[0].Sibling = strings.Repeat("a", 65) },
		"whitespace version": func(o *EnvObservation) { o.Tools[0].Version = "1.22 5" },
		"overlong version":   func(o *EnvObservation) { o.Tools[0].Version = string(make([]byte, 129)) },
	}
	for name, mutate := range bad {
		o := *ok
		o.Tools = append([]EnvToolFact(nil), ok.Tools...)
		mutate(&o)
		if o.Valid() {
			t.Errorf("%s: observation accepted", name)
		}
	}
	empty := &EnvObservation{Platform: RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}}
	if !empty.Valid() {
		t.Errorf("observation without tool facts rejected; absence of facts is a valid state")
	}
	// Cache absence alone must stay valid: unknown is not unconfigured.
	unknown := &EnvObservation{Platform: RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}, Tools: []EnvToolFact{{Tool: "go"}}}
	if !unknown.Valid() {
		t.Errorf("unknown cache state (no token) rejected; absence alone never means unconfigured")
	}
	var nilObs *EnvObservation
	if nilObs.Valid() {
		t.Errorf("nil observation accepted")
	}
}

func TestClaimPollAdditiveJSON(t *testing.T) {
	b, err := json.Marshal(ClaimPoll{EnvObservation: &EnvObservation{Platform: RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(b) != `{"env_observation":{"platform":{"goos":"linux","goarch":"amd64"}}}` {
		t.Fatalf("unexpected wire shape: %s", b)
	}
	var empty ClaimPoll
	if b, _ := json.Marshal(empty); string(b) != "{}" {
		t.Fatalf("empty poll not omitempty: %s", b)
	}
}

func TestResultEnvMissingRoundTrip(t *testing.T) {
	r := Result{Status: "wait", EnvMissing: validEnvMissing()}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back Result
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.EnvMissing == nil || back.EnvMissing.Base != validEnvMissing().Base || back.EnvMissing.CheckIndex != 2 {
		t.Fatalf("env_missing did not round-trip: %+v", back.EnvMissing)
	}
	if strings.Contains(string(b), "claim") {
		t.Fatalf("env_missing carries a claim credential on the wire: %s", b)
	}
	// Legacy results carry no env_missing field and must decode unchanged.
	var legacy Result
	if err := json.Unmarshal([]byte(`{"status":"wait"}`), &legacy); err != nil {
		t.Fatalf("legacy decode: %v", err)
	}
	if legacy.EnvMissing != nil {
		t.Fatalf("legacy result gained env_missing")
	}
}

// --- #1024 wave 1: the task scope of the shared gap fact ---

func validTaskEnvMissing() *EnvMissing {
	return &EnvMissing{
		Scope:    EnvScopeTask,
		Base:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Tool:     "git",
		Stage:    EnvStageGit,
		Cause:    "git: fatal unable to start",
		Platform: RunnerPlatform{GOOS: "linux", GOARCH: "amd64"},
	}
}

func TestTaskEnvMissingPreStartValid(t *testing.T) {
	// A pre-start task gap binds only to the lease baseline; Head may be
	// absent on a first claim, and no check identity is named.
	m := validTaskEnvMissing()
	if !m.Valid() {
		t.Fatalf("well-formed task pre-start report rejected: %+v", m)
	}
	for _, stage := range []string{EnvStageGit, EnvStageCLI, EnvStageSandbox, EnvStageTmpDir} {
		mx := validTaskEnvMissing()
		mx.Stage = stage
		if !mx.Valid() {
			t.Errorf("task stage %q rejected", stage)
		}
	}
	// A running-phase gap carries the claim's saved head and the exact
	// interrupted check, by the same shared digest scheme as the queue.
	run := validTaskEnvMissing()
	run.Stage = EnvStageHostEntry
	run.Head = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	run.CheckIndex = 1
	run.ArgvDigest = EnvMissingArgvDigest([]string{"go", "test", "./..."})
	run.Tool = "go"
	if !run.Valid() {
		t.Fatalf("task running-check report rejected")
	}
}

func TestTaskEnvMissingBindingRules(t *testing.T) {
	cases := map[string]func(m *EnvMissing){
		"queue synthesis binding present": func(m *EnvMissing) { m.Synth = "dddddddddddddddddddddddddddddddddddddddd" },
		"synth tree present":              func(m *EnvMissing) { m.SynthTree = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" },
		"candidate base present":          func(m *EnvMissing) { m.CandidateBase = "cccccccccccccccccccccccccccccccccccccccc" },
		"bad head":                        func(m *EnvMissing) { m.Head = "nothex" },
		"bad base":                        func(m *EnvMissing) { m.Base = "zz" },
		"index without digest":            func(m *EnvMissing) { m.CheckIndex = 3 },
		"negative index":                  func(m *EnvMissing) { m.CheckIndex = -1 },
		"bad digest shape":                func(m *EnvMissing) { m.CheckIndex = 1; m.ArgvDigest = "AB" + strings.Repeat("a", 62) },
		"unknown scope":                   func(m *EnvMissing) { m.Scope = "lane" },
		"unknown stage":                   func(m *EnvMissing) { m.Stage = "exit-1" },
		"argv as tool":                    func(m *EnvMissing) { m.Tool = "git rev-parse" },
		"path as tool":                    func(m *EnvMissing) { m.Tool = "/usr/bin/git" },
		"unconfigured outside cache":      func(m *EnvMissing) { m.CacheUnconfigured = true },
		"empty cause":                     func(m *EnvMissing) { m.Cause = "" },
		"multiline cause":                 func(m *EnvMissing) { m.Cause = "a\nb" },
		"unknown platform":                func(m *EnvMissing) { m.Platform = RunnerPlatform{} },
	}
	for name, mutate := range cases {
		m := validTaskEnvMissing()
		mutate(m)
		if m.Valid() {
			t.Errorf("%s: task report accepted, want unproved", name)
		}
	}
}

func TestQueueScopeRejectsTaskOnlyStages(t *testing.T) {
	for _, stage := range []string{EnvStageGit, EnvStageCLI, EnvStageSandbox, EnvStageTmpDir} {
		m := validEnvMissing()
		m.Stage = stage
		if m.Valid() {
			t.Errorf("queue-scope report accepted task-only stage %q", stage)
		}
	}
}

func TestTaskEnvMissingWireCompat(t *testing.T) {
	// The queue wire keeps its exact shape: no scope field at all.
	q := validEnvMissing()
	b, err := json.Marshal(q)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(b), "scope") {
		t.Fatalf("queue report grew a scope key: %s", b)
	}
	var back EnvMissing
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.Scope != "" || !back.Valid() {
		t.Fatalf("queue round-trip lost the default queue scope: %q", back.Scope)
	}
	// A task report round-trips through the ordinary result transport,
	// still without any claim credential.
	r := Result{Status: "wait", EnvMissing: validTaskEnvMissing()}
	b, err = json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var rb Result
	if err := json.Unmarshal(b, &rb); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if rb.EnvMissing == nil || rb.EnvMissing.Scope != EnvScopeTask || rb.EnvMissing.Stage != EnvStageGit {
		t.Fatalf("task report did not round-trip: %+v", rb.EnvMissing)
	}
	if strings.Contains(string(b), "claim") {
		t.Fatalf("task report carries a claim credential on the wire: %s", b)
	}
}
