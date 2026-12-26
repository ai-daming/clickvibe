package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

func decodeIntakeEvidence(t *testing.T, raw json.RawMessage) intakeapi.IssueEvidence {
	t.Helper()
	var ev intakeapi.IssueEvidence
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatalf("decode evidence: %v (%s)", err, raw)
	}
	return ev
}

func hasEvidenceGap(ev intakeapi.IssueEvidence, scope string) bool {
	for _, g := range ev.Gaps {
		if g.Scope == scope {
			return true
		}
	}
	return false
}

// A closed, merged issue keeps its delivery/test evidence and actual reported
// model visible through the narrow Intake projection, with project scoping
// and no raw config, internal dialogue or secrets.
func TestIntakeIssueEvidenceMergedClosedAndScoped(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, root := setup(t, false)
	pr.Checks = [][]string{{"sh", "-c", "echo ghp_checkSecret123"}}
	s.projects[pr.Name] = pr
	j, r := ready(t, s)
	session := p.RunSession(j.Claim)
	body := runtimeUsageBody(t, []usage.Fact{runtimeFact("req-1", "2026-03-01T02:03:00Z", "zai/glm-5.3", "zai", 20, 4)}, 1, 0)
	runtimeLaunch(t, s, j.Claim, pr.Name, j.Issue.ID, session, "dev", "worker", "inst-a", 1,
		"2026-03-01T02:00:00Z", "2026-03-01T02:04:00Z", body)
	if err := s.Log(ctx, j.Claim, p.Event{ID: "private-team-message", Agent: "dev", Role: "worker",
		Kind: "message", Text: "internal dialogue token=ghp_privateSecret123"}); err != nil {
		t.Fatal(err)
	}
	_ = r
	seedDecision(t, pr, j.Issue.ID, decision{
		Hold: "closed",
		Delivery: &delivery{
			Issue: j.Issue.ID, Pending: "", Summary: "merged summary",
			Evidence: "go test ./... passed; deployment not performed",
			PR:       p.PR{ID: "pr-1", Head: "head-1", Base: j.Base, Merged: true},
			Review: p.Review{
				Decision: "approve", Message: "tests passed", Round: 2, Reviewer: "review",
				Head: "head-1", Base: j.Base, Digest: j.Digest,
				Acceptance: "acceptance met", Evidence: "unit tests passed; no deploy evidence",
				Basis: &p.ReviewBasis{Checks: strings.Repeat("a", 64), Spec: "TOP-SECRET-SPEC-PLAN", Pending: []p.EvidenceItem{}},
			},
		},
	})
	f.mu.Lock()
	f.issues[0].Closed = true
	f.mu.Unlock()
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Outcome != p.OutcomeDelivered || !it.PR.Merged || !it.Issue.Closed {
		t.Fatalf("delivered item: %+v %v", it, err)
	}
	raw, err := s.IntakeIssueEvidence(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatalf("evidence: %v", err)
	}
	ev := decodeIntakeEvidence(t, raw)
	if ev.ConfiguredChecks != 1 {
		t.Fatalf("configured checks = %d, want 1", ev.ConfiguredChecks)
	}
	if ev.Delivery == nil || ev.Delivery.Summary != "merged summary" ||
		ev.Delivery.Review == nil || !strings.Contains(ev.Delivery.Review.Evidence, "unit tests passed") ||
		ev.Delivery.Review.Round != 2 || !ev.Delivery.Review.PendingEvidenceKnown || ev.Delivery.Review.PendingEvidenceItems != 0 {
		t.Fatalf("delivery/test evidence incomplete: %+v", ev.Delivery)
	}
	if ev.Delivery.GatePassed || !ev.Delivery.Review.PendingEvidenceKnown {
		t.Fatalf("gate/pending facts changed: %+v", ev.Delivery)
	}
	if len(ev.Models) != 1 || ev.Models[0].Model != "zai/glm-5.3" || ev.Models[0].Source != p.ModelSourceReported ||
		ev.Models[0].Role != "worker" || ev.Models[0].Agent != "dev" || ev.Models[0].Session != session {
		t.Fatalf("actual reported model missing: %+v", ev.Models)
	}
	for _, scope := range []string{"config.default_model", "deployment"} {
		if !hasEvidenceGap(ev, scope) {
			t.Fatalf("missing explicit %s gap: %+v", scope, ev.Gaps)
		}
	}
	text := string(raw)
	for _, forbidden := range []string{"TOP-SECRET-SPEC-PLAN", "private-team-message", "internal dialogue", "ghp_privateSecret123", "ghp_checkSecret123", "echo ghp_checkSecret123"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("evidence leaked %q: %s", forbidden, text)
		}
	}

	// Unknown project and unknown issue are errors, never empty evidence.
	if _, err := s.IntakeIssueEvidence(ctx, "nope", j.Issue.ID); err == nil {
		t.Fatal("unknown project accepted")
	}
	if _, err := s.IntakeIssueEvidence(ctx, pr.Name, "missing"); err == nil {
		t.Fatal("unknown issue accepted")
	}

	// Same numeric issue ID in another project reads only that project's
	// data: no demo delivery, checks or model facts leak across projects.
	other := p.Project{Name: "beta", Kind: "local", Path: testRepo(t), Base: "main"}
	g := &fixture{issues: []p.Issue{{ID: j.Issue.ID, Title: "beta issue", Body: "beta"}}}
	iso := rehost(t, root, []p.Project{pr, other}, map[string]p.Host{"demo": f, "beta": g})
	betaRaw, err := iso.IntakeIssueEvidence(ctx, "beta", j.Issue.ID)
	if err != nil {
		t.Fatalf("beta evidence: %v", err)
	}
	beta := decodeIntakeEvidence(t, betaRaw)
	if beta.ConfiguredChecks != 0 || beta.Delivery != nil || len(beta.Models) != 0 || !hasEvidenceGap(beta, "delivery") {
		t.Fatalf("cross-project facts leaked: %+v", beta)
	}
	if strings.Contains(string(betaRaw), "merged summary") || strings.Contains(string(betaRaw), "glm-5.3") {
		t.Fatalf("cross-project evidence carried demo facts: %s", betaRaw)
	}
}

// Partial archive failure keeps the delivery facts that are readable and
// reports the unreadable runtime source as a gap; absent facts stay absent
// instead of becoming zero or inferred values.
func TestIntakeIssueEvidencePartialAndAbsentFacts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("partial runtime source", func(t *testing.T) {
		s, _, pr, _ := setup(t, false)
		j, r := ready(t, s)
		session := p.RunSession(j.Claim)
		// Dangling usage original: the journal summary exists but its
		// usage.json cannot be read.
		runtimeLaunch(t, s, j.Claim, pr.Name, j.Issue.ID, session, "dev", "worker", "inst-a", 1,
			"2026-03-01T02:00:00Z", "2026-03-01T02:04:00Z", nil)
		_ = r
		seedDecision(t, pr, j.Issue.ID, decision{
			Hold: "closed",
			Delivery: &delivery{
				Issue: j.Issue.ID, Summary: "summary",
				PR:     p.PR{ID: "pr-1", Head: "head-1", Base: j.Base, Merged: true},
				Review: p.Review{Decision: "approve", Message: "ok", Head: "head-1", Base: j.Base, Digest: j.Digest, Evidence: "unit passed"},
			},
		})
		raw, err := s.IntakeIssueEvidence(ctx, pr.Name, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		ev := decodeIntakeEvidence(t, raw)
		if ev.Delivery == nil || ev.Delivery.Review == nil || ev.Delivery.Review.Evidence != "unit passed" {
			t.Fatalf("readable delivery facts dropped on partial failure: %+v", ev.Delivery)
		}
		if len(ev.Models) != 0 || !hasEvidenceGap(ev, "runtime.model") || !hasEvidenceGap(ev, "config.default_model") {
			t.Fatalf("missing model facts not reported honestly: %+v", ev)
		}
		// There must also be a stated runtime gap from the unreadable
		// usage source, not a silent complete result.
		foundRuntimeGap := false
		for _, g := range ev.Gaps {
			if strings.Contains(g.Scope, "journal") || strings.Contains(g.Scope, "runtime") {
				foundRuntimeGap = true
			}
		}
		if !foundRuntimeGap {
			t.Fatalf("unreadable runtime source produced no gap: %+v", ev.Gaps)
		}
	})

	t.Run("no delivery or runtime records", func(t *testing.T) {
		s, _, pr, _ := setup(t, false)
		raw, err := s.IntakeIssueEvidence(ctx, pr.Name, "opaque")
		if err != nil {
			t.Fatal(err)
		}
		ev := decodeIntakeEvidence(t, raw)
		if ev.Delivery != nil || len(ev.Models) != 0 {
			t.Fatalf("absent records must stay absent: %+v", ev)
		}
		for _, scope := range []string{"delivery", "runtime.model", "config.default_model", "deployment"} {
			if !hasEvidenceGap(ev, scope) {
				t.Fatalf("missing gap %s: %+v", scope, ev.Gaps)
			}
		}
	})
}

// Only actual observations are projected: a live snapshot bound to the
// active run is "snapshot", archived usage facts are "last-reported", and a
// launch summary's configured/CLI model label is never presented as an
// executed model.
func TestIntakeModelObservationsSourceRules(t *testing.T) {
	entries := []usageEntry{{UsageDetail: p.UsageDetail{
		RecordChannel: "team", RecordKey: "sess-live", Agent: "dev", Role: "worker", CLI: "codex",
		Fact: usage.Fact{Model: "reported/model", Provider: "zai", OccurredAt: "2026-03-01T02:03:00Z"},
	}}}
	launches := []launchRef{{sum: p.JournalSummary{
		Session: "sess-live", Member: "dev", Role: "worker", CLI: "codex", Model: "configured/cli-label", Instance: "inst-a",
	}}}
	snapshot := &p.TeamSnapshot{
		Session: "sess-live", Instance: "inst-a",
		Members: []p.MemberSnapshot{
			{ID: "dev", Role: "worker", State: "running", Model: "snapshot/model", Provider: "zai"},
			{ID: "idle", Role: "worker", State: "idle", Model: "idle/model"},
		},
	}
	models, _ := intakeModelObservations(entries, launches, snapshot, "sess-live")
	if len(models) != 2 || models[0].Model != "snapshot/model" || models[0].Source != p.ModelSourceSnapshot ||
		models[1].Model != "reported/model" || models[1].Source != p.ModelSourceReported {
		t.Fatalf("expected snapshot then last-reported only: %+v", models)
	}
	for _, m := range models {
		if m.Model == "configured/cli-label" || m.Model == "idle/model" {
			t.Fatalf("configured label or idle model leaked into actual observations: %+v", models)
		}
	}
	// A snapshot from another session (or none) cannot claim current model.
	models, _ = intakeModelObservations(entries, launches, snapshot, "sess-other")
	if len(models) != 1 || models[0].Source != p.ModelSourceReported {
		t.Fatalf("foreign snapshot must not claim current: %+v", models)
	}
	// With no usage facts, a launch label alone proves no actual model.
	onlyLaunch, _ := intakeModelObservations(nil, launches, nil, "")
	if len(onlyLaunch) != 0 {
		t.Fatalf("configured launch label became an actual model: %+v", onlyLaunch)
	}
}
