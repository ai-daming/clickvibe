package protocol

// Issue #1195 wave 1 tests: the per-credential quota-observation DTOs and
// their integration into CredentialReport. These pin the state and reason
// vocabularies, the snapshot/window rules (absent vs explicitly zero
// stays distinguishable on the wire), the linkage of an observation to a
// credential the same report identifies, per-ID uniqueness, and the
// wire compatibility of old reports without the field.

import (
	"encoding/json"
	"testing"
	"time"
)

func quotaTestID(t *testing.T, material string) string {
	t.Helper()
	id, err := DeriveCredentialID(credentialTestKey, ServiceIdentity{Kind: ServiceBuiltin, Name: "zhipu"},
		CredentialSubjectAPIKey, material)
	if err != nil {
		t.Fatalf("derive quota test ID: %v", err)
	}
	return id
}

func TestValidCredentialIDShape(t *testing.T) {
	id := quotaTestID(t, "sk-zhipu-demo")
	if !ValidCredentialID(id) {
		t.Fatalf("derived ID %q not accepted by the shape check", id)
	}
	for _, bad := range []string{
		"", "cvv1", CredentialIDPrefix, CredentialIDPrefix + "-", // missing payload
		CredentialIDPrefix + "-" + "zz", // not hex
		CredentialIDPrefix + "-abcd",    // wrong length
		"cv1-" + repeatHex(t),           // wrong version prefix
	} {
		if ValidCredentialID(bad) {
			t.Fatalf("bad credential ID %q accepted", bad)
		}
	}
	uppercase := CredentialIDPrefix + "-" + "ABCD" + id[len(CredentialIDPrefix)+1:]
	if ValidCredentialID(uppercase) {
		t.Fatal("uppercase hex payload accepted")
	}
}

func repeatHex(t *testing.T) string {
	t.Helper()
	return quotaTestID(t, "pad")[len(CredentialIDPrefix)+1:]
}

func quotaSnapshot() *CredentialQuotaSnapshot {
	at := time.Date(2025, 6, 1, 10, 0, 0, 0, time.UTC)
	ratio := 0.42
	reset := time.Date(2025, 6, 1, 15, 0, 0, 0, time.UTC)
	return &CredentialQuotaSnapshot{
		ObservedAt: at,
		Tier:       "pro",
		Windows: []CredentialQuotaWindow{
			{Kind: CredentialQuotaWindowFiveHour, UsedRatio: &ratio, ResetAt: &reset},
			// The vendor sometimes omits the weekly window's numbers: a
			// reset-only weekly window is an incomplete but valid window.
			{Kind: CredentialQuotaWindowWeekly, ResetAt: &reset},
		},
	}
}

func TestCredentialQuotaWindowValidate(t *testing.T) {
	ratio := 0.0 // explicitly zero usage is a fact, distinct from absent
	reset := time.Date(2025, 6, 1, 15, 0, 0, 0, time.UTC)
	good := []CredentialQuotaWindow{
		{Kind: CredentialQuotaWindowFiveHour, UsedRatio: &ratio, ResetAt: &reset},
		{Kind: CredentialQuotaWindowWeekly, UsedRatio: &ratio},
		{Kind: CredentialQuotaWindowWeekly, ResetAt: &reset},
		{Kind: CredentialQuotaWindowFiveHour, UsedRatio: &ratio}, // complete zero window
	}
	for i, w := range good {
		if err := w.Validate(); err != nil {
			t.Fatalf("good window %d rejected: %v", i, err)
		}
	}
	over := 1.5
	good = append(good,
		// A trusted legacy source's monthly TIME_LIMIT window reports under
		// its own kind; it may be as incomplete as any other window.
		CredentialQuotaWindow{Kind: CredentialQuotaWindowMCPMonthly, UsedRatio: &ratio, ResetAt: &reset},
		CredentialQuotaWindow{Kind: CredentialQuotaWindowMCPMonthly, ResetAt: &reset},
	)
	bad := []CredentialQuotaWindow{
		{Kind: "monthly"}, // invented kind
		{Kind: CredentialQuotaWindowFiveHour, UsedRatio: &over},      // out of range
		{Kind: CredentialQuotaWindowFiveHour},                        // no observed fact
		{Kind: CredentialQuotaWindowFiveHour, ResetAt: &time.Time{}}, // zero reset
	}
	for i, w := range bad {
		if err := w.Validate(); err == nil {
			t.Fatalf("bad window %d accepted", i)
		}
	}
}

func TestCredentialQuotaSnapshotValidate(t *testing.T) {
	if err := quotaSnapshot().Validate(); err != nil {
		t.Fatalf("good snapshot rejected: %v", err)
	}
	s := *quotaSnapshot()
	s.ObservedAt = time.Time{}
	if err := s.Validate(); err == nil {
		t.Fatal("zero observed_at accepted")
	}
	s = *quotaSnapshot()
	s.Tier = "GLM Coding <script>"
	if err := s.Validate(); err == nil {
		t.Fatal("raw vendor text accepted as tier")
	}
	// The tier vocabulary is an explicit allowlist, not a shape check: a
	// token that is well-formed but not an allowed label stays off the wire.
	for _, tier := range []string{"lite", "pro", "max"} {
		s = *quotaSnapshot()
		s.Tier = tier
		if err := s.Validate(); err != nil {
			t.Fatalf("allowed tier %q rejected: %v", tier, err)
		}
	}
	for _, tier := range []string{"glm", "team", "enterprise", "GLM Coding <script>", "PRO"} {
		s = *quotaSnapshot()
		s.Tier = tier
		if err := s.Validate(); err == nil {
			t.Fatalf("non-allowed tier %q accepted", tier)
		}
		if ValidCredentialQuotaTier(tier) {
			t.Fatalf("ValidCredentialQuotaTier accepted %q", tier)
		}
	}
	s = *quotaSnapshot()
	s.Windows = append(s.Windows, s.Windows[0])
	if err := s.Validate(); err == nil {
		t.Fatal("duplicated window kind accepted")
	}
	// Empty tier is fine: a tier the evidence does not prove stays absent.
	s = *quotaSnapshot()
	s.Tier = ""
	if err := s.Validate(); err != nil {
		t.Fatalf("tierless snapshot rejected: %v", err)
	}
}

func TestCredentialQuotaObservationValidate(t *testing.T) {
	id := quotaTestID(t, "sk-zhipu-demo")
	attempt := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	good := CredentialQuotaObservation{
		CredentialID: id,
		State:        CredentialQuotaStateFresh,
		LastAttempt:  attempt,
		LastSuccess:  quotaSnapshot(),
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("good observation rejected: %v", err)
	}
	// stale keeps the old value with its times.
	stale := good
	stale.State = CredentialQuotaStateStale
	if err := stale.Validate(); err != nil {
		t.Fatalf("stale observation rejected: %v", err)
	}
	// unavailable keeps one fixed reason and may retain the old success.
	unavail := good
	unavail.State = CredentialQuotaStateUnavailable
	unavail.Reason = CredentialQuotaReasonRateLimited
	if err := unavail.Validate(); err != nil {
		t.Fatalf("unavailable observation rejected: %v", err)
	}
	noSuccess := unavail
	noSuccess.LastSuccess = nil
	if err := noSuccess.Validate(); err != nil {
		t.Fatalf("unavailable without history rejected: %v", err)
	}
	// unknown and not-provided carry neither reason nor snapshot.
	for _, state := range []string{CredentialQuotaStateUnknown, CredentialQuotaStateNotProvided} {
		o := CredentialQuotaObservation{CredentialID: id, State: state}
		if err := o.Validate(); err != nil {
			t.Fatalf("state %s without history rejected: %v", state, err)
		}
		withSuccess := o
		withSuccess.LastAttempt = attempt
		withSuccess.LastSuccess = quotaSnapshot()
		if err := withSuccess.Validate(); err == nil {
			t.Fatalf("state %s with a snapshot accepted", state)
		}
		withReason := o
		withReason.Reason = CredentialQuotaReasonTimeout
		if err := withReason.Validate(); err == nil {
			t.Fatalf("state %s with a reason accepted", state)
		}
	}

	bad := []CredentialQuotaObservation{
		{}, // no ID, no state
		{CredentialID: "not-an-id", State: CredentialQuotaStateUnknown},                         // bad ID shape
		{CredentialID: id, State: "deleted"},                                                    // invented state
		{CredentialID: id, State: CredentialQuotaStateUnknown, Reason: "something blew up"},     // free text
		{CredentialID: id, State: CredentialQuotaStateUnavailable, Reason: "HTTP 500 \"oops\""}, // free text
		{CredentialID: id, State: CredentialQuotaStateUnavailable},                              // reason required
		{CredentialID: id, State: CredentialQuotaStateFresh, LastAttempt: attempt},              // fresh without snapshot
		{CredentialID: id, State: CredentialQuotaStateStale, LastAttempt: attempt},              // stale without snapshot
	}
	for i, o := range bad {
		if err := o.Validate(); err == nil {
			t.Fatalf("bad observation %d accepted", i)
		}
	}
	// A snapshot observed after the last attempt is incoherent.
	o := good
	o.LastSuccess = quotaSnapshot()
	o.LastSuccess.ObservedAt = attempt.Add(time.Hour)
	if err := o.Validate(); err == nil {
		t.Fatal("snapshot observed after the last attempt accepted")
	}
}

func TestCredentialReportValidateQuotaObservations(t *testing.T) {
	id := quotaTestID(t, "sk-zhipu-demo")
	id2 := quotaTestID(t, "sk-zhipu-other")
	usage := CredentialUsage{Scope: CredentialScopeDevice, Role: CredentialRoleLead,
		Candidates: []CredentialCandidate{{Position: 0, CLI: CLIToolClaude,
			Credential: CredentialRef{State: CredentialStateIdentified, Subject: CredentialSubjectAPIKey, ID: id}}}}
	attempt := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	report := CredentialReport{
		Node:   "runner-1",
		Usages: []CredentialUsage{usage},
		QuotaObservations: []CredentialQuotaObservation{{
			CredentialID: id,
			State:        CredentialQuotaStateFresh,
			LastAttempt:  attempt,
			LastSuccess:  quotaSnapshot(),
		}},
	}
	if err := report.Validate(); err != nil {
		t.Fatalf("report with a linked observation rejected: %v", err)
	}
	// The same credential used by two roles stays one observation: the
	// usage list may repeat the ID, the observation set may not.
	twin := usage
	twin.Role = CredentialRoleWorker
	twin.Candidates[0].Position = 0
	report.Usages = append(report.Usages, twin)
	if err := report.Validate(); err != nil {
		t.Fatalf("repeated identified credential across usages rejected: %v", err)
	}
	dup := report
	dup.QuotaObservations = append(dup.QuotaObservations, dup.QuotaObservations[0])
	if err := dup.Validate(); err == nil {
		t.Fatal("duplicated observation accepted")
	}
	unlinked := report
	unlinked.QuotaObservations[0].CredentialID = id2
	if err := unlinked.Validate(); err == nil {
		t.Fatal("observation for an unidentified credential accepted")
	}
	omitted := report
	omitted.QuotaObservations = nil
	if err := omitted.Validate(); err != nil {
		t.Fatalf("report without observations rejected: %v", err)
	}
}

func TestCredentialQuotaWireCompatAndZeroSemantics(t *testing.T) {
	id := quotaTestID(t, "sk-zhipu-demo")
	attempt := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	report := CredentialReport{
		Node: "runner-1",
		Usages: []CredentialUsage{{Scope: CredentialScopeDevice, Role: CredentialRoleLead,
			Candidates: []CredentialCandidate{{Position: 0, CLI: CLIToolClaude,
				Credential: CredentialRef{State: CredentialStateIdentified, Subject: CredentialSubjectAPIKey, ID: id}}}}},
		QuotaObservations: []CredentialQuotaObservation{{
			CredentialID: id,
			State:        CredentialQuotaStateFresh,
			LastAttempt:  attempt,
			LastSuccess:  quotaSnapshot(),
		}},
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var round CredentialReport
	if err := json.Unmarshal(raw, &round); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := round.Validate(); err != nil {
		t.Fatalf("round trip rejected: %v", err)
	}
	if round.QuotaObservations[0].LastSuccess.Windows[0].UsedRatio == nil {
		t.Fatal("used_ratio lost on round trip")
	}
	if *round.QuotaObservations[0].LastSuccess.Windows[0].UsedRatio != 0.42 {
		t.Fatalf("used_ratio %v, want 0.42", *round.QuotaObservations[0].LastSuccess.Windows[0].UsedRatio)
	}
	if round.QuotaObservations[0].LastSuccess.Windows[0].ResetAt == nil {
		t.Fatal("reset_at lost on round trip")
	}

	// Explicit zero used_ratio must survive the wire and stay distinct
	// from an absent ratio.
	zero := 0.0
	obs := CredentialQuotaObservation{
		CredentialID: id,
		State:        CredentialQuotaStateFresh,
		LastAttempt:  attempt,
		LastSuccess: &CredentialQuotaSnapshot{ObservedAt: attempt,
			Windows: []CredentialQuotaWindow{{Kind: CredentialQuotaWindowFiveHour, UsedRatio: &zero}}},
	}
	rpt := CredentialReport{Node: "runner-1",
		Usages: []CredentialUsage{{Scope: CredentialScopeDevice, Role: CredentialRoleLead,
			Candidates: []CredentialCandidate{{Position: 0, CLI: CLIToolClaude,
				Credential: CredentialRef{State: CredentialStateIdentified, Subject: CredentialSubjectAPIKey, ID: id}}}}},
		QuotaObservations: []CredentialQuotaObservation{obs}}
	rawZero, err := json.Marshal(rpt)
	if err != nil {
		t.Fatalf("marshal zero: %v", err)
	}
	if string(rawZero) == "" || !containsField(string(rawZero), `"used_ratio":0`) {
		t.Fatalf("explicit zero used_ratio not serialized as 0: %s", rawZero)
	}
	var back CredentialReport
	if err := json.Unmarshal(rawZero, &back); err != nil {
		t.Fatalf("unmarshal zero: %v", err)
	}
	ratio := back.QuotaObservations[0].LastSuccess.Windows[0].UsedRatio
	if ratio == nil || *ratio != 0 {
		t.Fatalf("explicit zero did not survive: %v", ratio)
	}

	// An old-node report without the field stays valid and unmarshals.
	old := `{"node":"runner-1","usages":[{"scope":"device","role":"lead"}]}`
	var legacy CredentialReport
	if err := json.Unmarshal([]byte(old), &legacy); err != nil {
		t.Fatalf("legacy unmarshal: %v", err)
	}
	if err := legacy.Validate(); err != nil {
		t.Fatalf("legacy report rejected: %v", err)
	}
	if len(legacy.QuotaObservations) != 0 {
		t.Fatalf("legacy report gained observations: %v", legacy.QuotaObservations)
	}
}

func containsField(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
