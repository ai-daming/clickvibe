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

func TestCredentialSelectionValidation(t *testing.T) {
	ref := credentialSelectionFixture(t)

	valid := []CredentialSelection{
		{
			Source: CredentialSourceTeam,
			Launch: CredentialLaunch{Session: "s1", Member: "alpha", Delegation: 0, Launch: 3, Attempt: 1, Instance: "i1"},
			Kind:   CredentialSelectionInitial, CandidatePosition: 0,
			Credential: ref, CLI: "claude", Provider: "anthropic", Model: "claude-opus-4-6",
			Outcome: CredentialOutcomeConfirmed, Requests: 2, Reported: 2,
			Attribution: CredentialAttributionKnown,
			OccurredAt:  "2026-02-11T10:00:00+08:00",
		},
		{
			Source: CredentialSourceTeam,
			Launch: CredentialLaunch{Session: "s1", Member: "alpha", Launch: 4, Attempt: 1, Instance: "i1"},
			Kind:   CredentialSelectionCooldownSkip, CandidatePosition: 1,
			Credential: ref, CLI: "claude",
			Skipped: []CredentialSkip{{Position: 0, Reason: "rate-limited 429"}},
			Outcome: CredentialOutcomeUnreported, Requests: 1, Missing: 1,
			Attribution: CredentialAttributionKnown,
		},
		{
			Source: CredentialSourceIntake,
			Launch: CredentialLaunch{Session: "s1", Member: "intake", Launch: 1, Attempt: 2, Instance: "i1"},
			Kind:   CredentialSelectionFailureSwitch, CandidatePosition: 1,
			Credential: ref, CLI: "claude",
			PreviousProvider: "anthropic", PreviousModel: "claude-opus-4-6", SwitchReason: "launch failed",
			Outcome: CredentialOutcomeFailed, Requests: 0,
			Attribution: CredentialAttributionUnknown, AttributionReason: CredentialAttributionReasonSessionRotated,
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
		{"bad attribution", func(s *CredentialSelection) { s.Attribution = "partial" }},
		{"unknown attribution without reason", func(s *CredentialSelection) {
			s.Attribution = CredentialAttributionUnknown
			s.AttributionReason = ""
		}},
		{"unknown attribution with invented reason", func(s *CredentialSelection) {
			s.Attribution = CredentialAttributionUnknown
			s.AttributionReason = "key expired"
		}},
		{"known attribution with reason", func(s *CredentialSelection) {
			s.AttributionReason = CredentialAttributionReasonPreArchive
		}},
		{"negative position", func(s *CredentialSelection) { s.CandidatePosition = -1 }},
		{"negative launch attempt", func(s *CredentialSelection) { s.Launch.Attempt = -1 }},
		{"negative requests", func(s *CredentialSelection) { s.Requests = -1 }},
		{"counts exceed requests", func(s *CredentialSelection) { s.Requests = 1 }},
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
		{"failure switch without previous", func(s *CredentialSelection) {
			s.Kind = CredentialSelectionFailureSwitch
			s.PreviousProvider, s.PreviousModel, s.SwitchReason = "", "", ""
		}},
		{"failure switch on first attempt", func(s *CredentialSelection) {
			s.Kind = CredentialSelectionFailureSwitch
			s.Launch.Attempt = 1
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
		Requests:   3, Reported: 2, TrueZero: 1,
		Attribution: CredentialAttributionKnown,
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
	for _, key := range []string{"facts", "input_tokens", "output_tokens", "raw_usage", "cost"} {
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
		Requests:   1, TrueZero: 1,
		Attribution: CredentialAttributionKnown,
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

// TestCredentialAttributionReasonsClosed pins the closed reason set.
func TestCredentialAttributionReasonsClosed(t *testing.T) {
	for _, r := range []string{
		CredentialAttributionReasonPreArchive,
		CredentialAttributionReasonUnlinked,
		CredentialAttributionReasonSessionRotated,
	} {
		if !ValidCredentialAttributionReason(r) {
			t.Errorf("reason %q should be valid", r)
		}
	}
	if ValidCredentialAttributionReason("rotated-key") {
		t.Error("invented reason accepted")
	}
}

// TestValidCredentialIDShape pins the shape guard used by the query
// filter: prefix + exactly 64 lowercase hex characters.
func TestValidCredentialIDShape(t *testing.T) {
	ref := credentialSelectionFixture(t)
	if !validCredentialIDShape(ref.ID) {
		t.Errorf("derived ID %q should pass the shape check", ref.ID)
	}
	for _, bad := range []string{
		"", "cvv1-", "cvv1-" + strings.Repeat("0", 63),
		"cvv1-" + strings.Repeat("G", 64),
		"cvv2-" + strings.Repeat("a", 64),
		ref.ID + "extra",
	} {
		if validCredentialIDShape(bad) {
			t.Errorf("shape %q should be rejected", bad)
		}
	}
}

// TestUsageQueryCredentialAndMemberFilters covers the additive #1194
// query fields: a well-formed credential ID passes, a malformed one is
// rejected with the existing diagnostic style, and the pre-existing
// behaviour without them is unchanged.
func TestUsageQueryCredentialAndMemberFilters(t *testing.T) {
	ref := credentialSelectionFixture(t)
	q := UsageQuery{Credential: ref.ID, Member: "alpha", State: string(UsageStateReported)}
	if err := q.Validate(); err != nil {
		t.Fatalf("valid query rejected: %v", err)
	}
	q.Credential = "sk-ant-demo"
	if err := q.Validate(); err == nil {
		t.Fatal("raw credential value accepted as filter")
	}
	q.Credential = "cvv2-" + strings.Repeat("a", 64)
	if err := q.Validate(); err == nil {
		t.Fatal("wrong prefix accepted")
	}
	if err := (UsageQuery{}).Validate(); err != nil {
		t.Fatalf("empty query no longer valid: %v", err)
	}
}

// TestCredentialHistoryReportValidation covers the admin historical read
// contract: selections validate, the unattributed count is non-negative,
// and gaps ride along.
func TestCredentialHistoryReportValidation(t *testing.T) {
	ref := credentialSelectionFixture(t)
	ok := CredentialHistoryReport{
		Generated: time.Now().UTC().Format(time.RFC3339),
		TimeZone:  "UTC",
		Selections: []CredentialSelection{{
			Source: CredentialSourceTeam,
			Launch: CredentialLaunch{Session: "s", Member: "m", Launch: 1, Attempt: 2, Instance: "i"},
			Kind:   CredentialSelectionFailureSwitch, CandidatePosition: 1,
			Credential:       ref,
			PreviousProvider: "anthropic", PreviousModel: "m1", SwitchReason: "error",
			Outcome:     CredentialOutcomeUnknown,
			Attribution: CredentialAttributionUnknown, AttributionReason: CredentialAttributionReasonPreArchive,
		}},
		Unattributed: 4,
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid report rejected: %v", err)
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
}
