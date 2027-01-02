package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// credentialSelectionFixture derives one real CredentialRef through the
// #1193 primitives so the selection records carry a well-formed ID.
func credentialSelectionFixture(t *testing.T) CredentialRef {
	t.Helper()
	key := DeriveCredentialIDKey([]byte("server-private-material"))
	id, err := DeriveCredentialID(key, ServiceIdentity{Kind: ServiceBuiltin, Name: "anthropic", BaseURL: "https://api.anthropic.com"}, CredentialSubjectAPIKey, "sk-ant-demo")
	if err != nil {
		t.Fatalf("derive credential ID: %v", err)
	}
	return CredentialRef{State: CredentialStateIdentified, Subject: CredentialSubjectAPIKey, ID: id}
}

// intp lifts a literal into the Requests pointer so a proven zero stays
// distinguishable from absent evidence.
func intp(n int) *int { return &n }

func TestCredentialSelectionValidation(t *testing.T) {
	ref := credentialSelectionFixture(t)

	valid := []CredentialSelection{
		{
			Source: CredentialSourceTeam,
			Launch: CredentialLaunch{Session: "s1", Member: "alpha", Delegation: 0, Launch: 3, Attempt: 1, Instance: "i1"},
			Kind:   CredentialSelectionInitial, CandidatePosition: 0,
			Credential: ref, CLI: "claude", Provider: "anthropic", Model: "claude-opus-4-6",
			Outcome: CredentialOutcomeConfirmed, Requests: intp(2), Reported: 2,
			OccurredAt: "2026-02-11T10:00:00+08:00",
		},
		{
			// The proven request anchors of one launch, cited verbatim as the
			// existing usage.Fact.Key() identities (#1194).
			Source: CredentialSourceTeam,
			Launch: CredentialLaunch{Session: "s1", Member: "alpha", Launch: 6, Attempt: 1, Instance: "i1"},
			Kind:   CredentialSelectionInitial, CandidatePosition: 0,
			Credential: ref, CLI: "pi", Provider: "zai", Model: "glm-5",
			Outcome: CredentialOutcomeConfirmed, Requests: intp(2), Reported: 2,
			RequestKeys: []string{"pi\x1fsess\x1freq:r1", "pi\x1fsess\x1freq:r2"},
		},
		{
			Source: CredentialSourceTeam,
			Launch: CredentialLaunch{Session: "s1", Member: "alpha", Launch: 4, Attempt: 1, Instance: "i1"},
			Kind:   CredentialSelectionCooldownSkip, CandidatePosition: 1,
			Credential: ref, CLI: "claude",
			Skipped: []CredentialSkip{{Position: 0, Reason: "rate-limited 429"}},
			Outcome: CredentialOutcomeUnreported, Requests: intp(1), Missing: 1,
		},
		{
			// The previous attempt failed but left no explicit model tag:
			// the switch is still provable through the attempt ordinal and
			// the recorded bounded cause.
			Source: CredentialSourceIntake,
			Launch: CredentialLaunch{Session: "s1", Member: "intake", Launch: 1, Attempt: 2, Instance: "i1"},
			Kind:   CredentialSelectionFailureSwitch, CandidatePosition: 1,
			Credential: ref, CLI: "claude",
			SwitchReason: "launch failed",
			Outcome:      CredentialOutcomeFailed, Requests: intp(0),
		},
		{
			Source: CredentialSourceTeam,
			Launch: CredentialLaunch{Session: "s1", Member: "alpha", Delegation: 2, Launch: 5, Attempt: 3, Instance: "i2"},
			Kind:   CredentialSelectionFailureSwitch, CandidatePosition: 2,
			Credential: ref, CLI: "claude",
			PreviousProvider: "anthropic", PreviousModel: "claude-opus-4-6", SwitchReason: "launch failed",
			Outcome: CredentialOutcomeUnknown,
		},
	}
	for i, s := range valid {
		if err := s.Validate(); err != nil {
			t.Fatalf("valid[%d] (%s): %v", i, s.Kind, err)
		}
	}

	invalid := []struct {
		name string
		mut  func(*CredentialSelection)
	}{
		{"bad source", func(s *CredentialSelection) { s.Source = "runner" }},
		{"bad kind", func(s *CredentialSelection) { s.Kind = "retry" }},
		{"bad outcome", func(s *CredentialSelection) { s.Outcome = "success" }},
		{"negative position", func(s *CredentialSelection) { s.CandidatePosition = -1 }},
		{"negative launch attempt", func(s *CredentialSelection) { s.Launch.Attempt = -1 }},
		{"negative requests", func(s *CredentialSelection) { s.Requests = intp(-1) }},
		{"counts exceed requests", func(s *CredentialSelection) { s.Requests = intp(1); s.Reported = 2 }},
		{"counts without a launch total", func(s *CredentialSelection) { s.Requests = nil; s.Reported = 1 }},
		{"untrusted cli", func(s *CredentialSelection) { s.CLI = "../claude" }},
		{"bad provider", func(s *CredentialSelection) { s.Provider = "Anthropic!" }},
		{"bad model", func(s *CredentialSelection) { s.Model = "not a model id!" }},
		{"bad occurred_at", func(s *CredentialSelection) { s.OccurredAt = "2026-02-11 10:00:00" }},
		{"bad credential", func(s *CredentialSelection) {
			s.Credential = CredentialRef{State: CredentialStateUnknown, Reason: "nope"}
		}},
		{"initial with skipped", func(s *CredentialSelection) {
			s.Kind = CredentialSelectionInitial
			s.Skipped = []CredentialSkip{{Position: 0}}
		}},
		{"initial with previous", func(s *CredentialSelection) {
			s.Kind = CredentialSelectionInitial
			s.PreviousModel = "m"
		}},
		{"initial after earlier attempts", func(s *CredentialSelection) {
			s.Kind = CredentialSelectionInitial
			s.Launch.Attempt = 2
		}},
		{"cooldown skip without skipped", func(s *CredentialSelection) {
			s.Kind = CredentialSelectionCooldownSkip
			s.Skipped = nil
		}},
		{"cooldown skip with previous", func(s *CredentialSelection) {
			s.Kind = CredentialSelectionCooldownSkip
			s.PreviousProvider = "anthropic"
		}},
		{"cooldown skip after earlier attempts", func(s *CredentialSelection) {
			s.Kind = CredentialSelectionCooldownSkip
			s.Launch.Attempt = 2
		}},
		{"skip position not lower", func(s *CredentialSelection) {
			s.Kind = CredentialSelectionCooldownSkip
			s.Skipped = []CredentialSkip{{Position: s.CandidatePosition}}
		}},
		{"skip position negative", func(s *CredentialSelection) {
			s.Kind = CredentialSelectionCooldownSkip
			s.Skipped = []CredentialSkip{{Position: -1}}
		}},
		{"failure switch without any citation", func(s *CredentialSelection) {
			s.Kind = CredentialSelectionFailureSwitch
			s.PreviousProvider, s.PreviousModel, s.SwitchReason = "", "", ""
		}},
		{"failure switch on first attempt", func(s *CredentialSelection) {
			s.Kind = CredentialSelectionFailureSwitch
			s.Launch.Attempt = 1
		}},
		{"empty request key", func(s *CredentialSelection) {
			s.RequestKeys = []string{"", "k"}
		}},
		{"duplicate request keys", func(s *CredentialSelection) {
			s.RequestKeys = []string{"k", "k"}
		}},
		{"request keys exceed the launch total", func(s *CredentialSelection) {
			s.Requests, s.Reported = intp(1), 0
			s.RequestKeys = []string{"k1", "k2"}
		}},
		{"request keys without a launch total", func(s *CredentialSelection) {
			s.Requests, s.Reported = nil, 0
			s.RequestKeys = []string{"k"}
		}},
	}
	for _, c := range invalid {
		base := valid[0]
		s := base
		s.Kind = CredentialSelectionCooldownSkip
		s.CandidatePosition = 1
		s.Launch.Attempt = 1
		s.Skipped = []CredentialSkip{{Position: 0}}
		c.mut(&s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s: expected validation error, got nil", c.name)
		}
	}
}

// TestCredentialLaunchReusePinsAlias pins that the selection's launch
// identity IS the existing JournalUsageLaunch — no parallel struct: the
// alias holds, and the wire shape stays identical to the #645 record.
func TestCredentialLaunchReusePinsAlias(t *testing.T) {
	var l JournalUsageLaunch = CredentialLaunch{Session: "s", Member: "m", Delegation: 1, Launch: 2, Attempt: 1, Instance: "i"}
	raw, err := json.Marshal(l)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back JournalUsageLaunch
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back != (JournalUsageLaunch{Session: "s", Member: "m", Delegation: 1, Launch: 2, Attempt: 1, Instance: "i"}) {
		t.Fatalf("launch identity did not round-trip: %+v", back)
	}
}

// TestCredentialSelectionOutcomeTotalsNotMerged pins the invariant that
// launch totals stay on the selection record and per-request facts stay
// usage.Fact rows: the selection JSON never gains a fact-shaped field,
// and UsageDetail never gains a totals-shaped one.
func TestCredentialSelectionOutcomeTotalsNotMerged(t *testing.T) {
	ref := credentialSelectionFixture(t)
	s := CredentialSelection{
		Source: CredentialSourceTeam,
		Launch: CredentialLaunch{Session: "s", Member: "m", Launch: 1, Attempt: 1, Instance: "i"},
		Kind:   CredentialSelectionInitial, CandidatePosition: 0,
		Credential: ref,
		Outcome:    CredentialOutcomeConfirmed,
		Requests:   intp(3), Reported: 2, TrueZero: 1,
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var probe map[string]any
	if err := json.Unmarshal(raw, &probe); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"facts", "input_tokens", "output_tokens", "raw_usage", "cost", "attribution"} {
		if _, ok := probe[key]; ok {
			t.Errorf("selection JSON carries per-request field %q", key)
		}
	}
	for _, key := range []string{"requests", "reported", "missing"} {
		if _, ok := probe["fact_"+key]; ok {
			t.Errorf("selection JSON leaks totals into fact-shaped field %q", key)
		}
	}
}

// TestCredentialSelectionRequestsNoEvidenceVsProvenZero pins that a nil
// Requests (no recorded launch total) and a present zero (proven) stay
// distinguishable on the wire.
func TestCredentialSelectionRequestsNoEvidenceVsProvenZero(t *testing.T) {
	ref := credentialSelectionFixture(t)
	base := CredentialSelection{
		Source: CredentialSourceTeam,
		Launch: CredentialLaunch{Session: "s", Member: "m", Launch: 1, Attempt: 1, Instance: "i"},
		Kind:   CredentialSelectionInitial, CandidatePosition: 0,
		Credential: ref,
		Outcome:    CredentialOutcomeUnknown,
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), `"requests"`) {
		t.Errorf("absent launch total was fabricated on the wire: %s", raw)
	}
	var back CredentialSelection
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.Requests != nil {
		t.Fatalf("nil total did not survive as nil: %+v", back.Requests)
	}

	proven := base
	proven.Requests = intp(0)
	proven.Outcome = CredentialOutcomeFailed
	raw, err = json.Marshal(proven)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"requests":0`) {
		t.Errorf("proven zero was omitted from the wire: %s", raw)
	}
}

// TestCredentialSelectionJSONShape checks the wire shape: counts of zero
// stay absent (missing stays a count, never fabricated), and an explicit
// zero recorded value survives.
func TestCredentialSelectionJSONShape(t *testing.T) {
	ref := credentialSelectionFixture(t)
	s := CredentialSelection{
		Source: CredentialSourceTeam,
		Launch: CredentialLaunch{Session: "s", Member: "m", Launch: 2, Attempt: 1, Instance: "i"},
		Kind:   CredentialSelectionCooldownSkip, CandidatePosition: 2,
		Credential: ref,
		Skipped:    []CredentialSkip{{Position: 0, Reason: "cooldown"}, {Position: 1}},
		Outcome:    CredentialOutcomeConfirmed,
		Requests:   intp(1), TrueZero: 1,
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back CredentialSelection
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.TrueZero != 1 || back.Reported != 0 || back.Missing != 0 {
		t.Fatalf("true zero count did not survive: %+v", back)
	}
	if !strings.Contains(string(raw), `"candidate_position":2`) {
		t.Errorf("candidate_position not on the wire: %s", raw)
	}
	if strings.Contains(string(raw), `"reported":0`) || strings.Contains(string(raw), `"missing":0`) {
		t.Errorf("absent totals were fabricated as zeros: %s", raw)
	}
}

// TestCredentialAttributionSidecarPerRequest pins the per-request
// attribution contract: one launch can carry requests that are proven and
// requests that are unknown, each labelled on its own detail, with the
// closed reason set; the launch-level record carries none of it.
func TestCredentialAttributionSidecarPerRequest(t *testing.T) {
	if err := ValidateCredentialAttribution(CredentialAttributionKnown, ""); err != nil {
		t.Fatalf("known without reason rejected: %v", err)
	}
	for _, reason := range []string{
		CredentialAttributionReasonPreArchive,
		CredentialAttributionReasonUnlinked,
		CredentialAttributionReasonSessionRotated,
	} {
		if err := ValidateCredentialAttribution(CredentialAttributionUnknown, reason); err != nil {
			t.Fatalf("unknown with reason %q rejected: %v", reason, err)
		}
	}
	if err := ValidateCredentialAttribution(CredentialAttributionUnknown, "key expired"); err == nil {
		t.Fatal("invented reason accepted")
	}
	if err := ValidateCredentialAttribution(CredentialAttributionKnown, CredentialAttributionReasonPreArchive); err == nil {
		t.Fatal("known attribution with reason accepted")
	}
	if err := ValidateCredentialAttribution("", CredentialAttributionReasonUnlinked); err == nil {
		t.Fatal("reason without a state accepted")
	}
	if err := ValidateCredentialAttribution("partial", ""); err == nil {
		t.Fatal("invented state accepted")
	}
	// No sidecar at all stays valid: surfaces without the admin fields
	// are unchanged.
	if err := ValidateCredentialAttribution("", ""); err != nil {
		t.Fatalf("empty sidecar rejected: %v", err)
	}
}

// TestUsageReportAttributionSidecarValidation covers the additive admin
// sidecar on the EXISTING UsageReport: selections validate, per-request
// citations must carry an attribution state, the unattributed count is
// non-negative, and a report with none of the new fields stays valid.
func TestUsageReportAttributionSidecarValidation(t *testing.T) {
	ref := credentialSelectionFixture(t)
	selection := CredentialSelection{
		Source: CredentialSourceTeam,
		ID:     "team/s1/usage/launch-5/attempt-2/selection.json",
		Launch: CredentialLaunch{Session: "s", Member: "m", Launch: 5, Attempt: 2, Instance: "i"},
		Kind:   CredentialSelectionFailureSwitch, CandidatePosition: 1,
		Credential:       ref,
		PreviousProvider: "anthropic", PreviousModel: "m1", SwitchReason: "error",
		Outcome: CredentialOutcomeUnknown,
		// Outer locator so the selection stays joinable on its own.
		Project: "p", Issue: "12", Device: "d1", RecordChannel: "team", RecordKey: "s",
	}
	ok := UsageReport{
		Generated:  time.Now().UTC().Format(time.RFC3339),
		TimeZone:   "UTC",
		Selections: []CredentialSelection{selection},
		Details: []UsageDetail{
			{RecordKey: "s", CredentialSelection: selection.ID, CredentialAttribution: CredentialAttributionKnown},
			{RecordKey: "s", CredentialSelection: selection.ID, CredentialAttribution: CredentialAttributionUnknown, CredentialAttributionReason: CredentialAttributionReasonSessionRotated},
			{RecordKey: "s"},
		},
		Unattributed: 4,
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid report rejected: %v", err)
	}
	if !strings.Contains(selection.ID, CredentialSelectionName) {
		t.Fatalf("selection ID should cite the named sidecar %q: %q", CredentialSelectionName, selection.ID)
	}
	bad := ok
	bad.Unattributed = -1
	if err := bad.Validate(); err == nil {
		t.Fatal("negative unattributed accepted")
	}
	bad = ok
	bad.Selections[0].Kind = "guessed"
	if err := bad.Validate(); err == nil {
		t.Fatal("invalid selection accepted inside report")
	}
	bad = ok
	bad.Details[0].CredentialAttribution = ""
	if err := bad.Validate(); err == nil {
		t.Fatal("selection citation without an attribution state accepted")
	}
	bad = ok
	bad.Details[0].CredentialAttributionReason = CredentialAttributionReasonUnlinked
	if err := bad.Validate(); err == nil {
		t.Fatal("known attribution with reason accepted inside report")
	}
	bare := UsageReport{Generated: time.Now().UTC().Format(time.RFC3339), TimeZone: "UTC"}
	if err := bare.Validate(); err != nil {
		t.Fatalf("report without the sidecar no longer valid: %v", err)
	}
}
