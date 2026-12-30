package team

import (
	"context"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// frozenBase returns the three canonical identities the snapshot contract
// requires, without frozen models (each role keeps its configured command).
func frozenBase() []p.FrozenIdentity {
	return []p.FrozenIdentity{
		{ID: "lead", Name: "Lead", Role: p.IdentityRoleLead},
		{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker},
		{ID: "reviewer", Name: "Reviewer", Role: p.IdentityRoleReviewer},
	}
}

func frozenSnap(t *testing.T, ids ...p.FrozenIdentity) *p.IdentitySnapshot {
	t.Helper()
	snap := p.IdentitySnapshot{Identities: ids}.Freeze()
	if err := snap.Validate(); err != nil {
		t.Fatalf("test fixture snapshot invalid: %v", err)
	}
	return &snap
}

// TestFrozenSnapshotConsumedStartDispatchReview: a claimed job with a frozen
// identity snapshot binds every role from the snapshot, the Lead staffs a
// custom worker and a custom reviewer by their unified IDs, and each
// member's round prompt renders the frozen layer-2 text under the
// program-owned Specialist Guidance block — never the local configuration.
func TestFrozenSnapshotConsumedStartDispatchReview(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"build it","specialist":"integrator"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"rev1","specialist":"design-reviewer"}]}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Digest = "job-digest-1"
	job.Branch = "clickvibe/snap1086"
	job.IdentitySnapshot = frozenSnap(t, append(frozenBase(),
		p.FrozenIdentity{ID: "integrator", Name: "Integrator", Role: p.IdentityRoleWorker,
			Description: "integration expert", Prompt: "FROZEN-INTEGRATOR-DISCIPLINE"},
		p.FrozenIdentity{ID: "design-reviewer", Name: "Design Reviewer", Role: p.IdentityRoleReviewer,
			Prompt: "FROZEN-DESIGN-REVIEW-DISCIPLINE"},
	)...)
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("bad result: %+v", res)
	}
	// The Lead's staffing list shows every frozen identity by its unified ID.
	leadIn := fakeInput(t, bin, "lead", "1")
	for _, want := range []string{"# Specialists", "integrator (Integrator)", "design-reviewer (Design Reviewer)", "integration expert"} {
		if !strings.Contains(leadIn, want) {
			t.Fatalf("lead prompt missing %q\n%s", want, leadIn)
		}
	}
	// The staffed worker runs the frozen layer-2 text, with the team's own
	// content version — never a local skill file or local prompt.
	wIn := fakeInput(t, bin, "worker", "1")
	for _, want := range []string{"## Specialist Guidance: Integrator", "ID integrator, version ", "FROZEN-INTEGRATOR-DISCIPLINE"} {
		if !strings.Contains(wIn, want) {
			t.Fatalf("worker prompt missing %q\n%s", want, wIn)
		}
	}
	// The invited reviewer runs the frozen reviewer text under its unified ID.
	rIn := fakeInput(t, bin, "reviewer", "1")
	for _, want := range []string{"## Specialist Guidance: Design Reviewer", "ID design-reviewer, version ", "FROZEN-DESIGN-REVIEW-DISCIPLINE"} {
		if !strings.Contains(rIn, want) {
			t.Fatalf("reviewer prompt missing %q\n%s", want, rIn)
		}
	}
	// The archive identifies every round by the unified identity ID.
	if !sink.hasEvent("profile", "specialist integrator version") || !sink.hasEvent("profile", "specialist design-reviewer version") {
		t.Fatalf("profile events must carry the unified identity IDs: %+v", eventsOfKind(t, &sink.memSink, "profile"))
	}
}

// TestFrozenSnapshotInvalidRejectedEarly: an over-privileged allowlist or a
// broken digest fails the run before any member starts, with the protocol
// validator's diagnosable cause — never a silent fallback.
func TestFrozenSnapshotInvalidRejectedEarly(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{`{"name":"cv_no_changes","arguments":{}}`})
	models := p.Models{Lead: lead, Worker: []string{"false"}, Reviewer: []string{"false"}, TimeoutSeconds: 30}

	over := frozenBase()
	over[1].Tools = []string{"cv_reset"} // never offered to the worker scope
	overSnap := p.IdentitySnapshot{Identities: over}.Freeze()
	job := baseJob(repo)
	job.Base = base
	job.IdentitySnapshot = &overSnap
	_, err := Run(context.Background(), job, models, dir, &recSink{memSink: memSink{repo: repo}})
	if err == nil || !strings.Contains(err.Error(), "identity snapshot") || !strings.Contains(err.Error(), "never offered") {
		t.Fatalf("over-privileged snapshot must fail with a diagnosable cause, got %v", err)
	}

	snap := p.IdentitySnapshot{Identities: frozenBase()}
	snap.Version = "deadbeef" // digest does not match the frozen content
	job.IdentitySnapshot = &snap
	_, err = Run(context.Background(), job, models, dir, &recSink{memSink: memSink{repo: repo}})
	if err == nil || !strings.Contains(err.Error(), "identity snapshot") || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("digest mismatch must fail with a diagnosable cause, got %v", err)
	}

	// A snapshot missing a canonical identity is refused the same way.
	short := p.IdentitySnapshot{Identities: []p.FrozenIdentity{
		{ID: "lead", Name: "Lead", Role: p.IdentityRoleLead},
		{ID: "worker", Name: "Worker", Role: p.IdentityRoleWorker},
	}}.Freeze()
	job.IdentitySnapshot = &short
	_, err = Run(context.Background(), job, models, dir, &recSink{memSink: memSink{repo: repo}})
	if err == nil || !strings.Contains(err.Error(), "no reviewer identity") {
		t.Fatalf("snapshot without the reviewer identity must fail, got %v", err)
	}
}

// TestFrozenSnapshotAbsentLegacyFallback: an old Server sends no snapshot —
// the Runner keeps its local specialists and bindings unchanged.
func TestFrozenSnapshotAbsentLegacyFallback(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"build it","specialist":"local-int"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{
		Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 30,
		Specialists: []p.Specialist{{ID: "local-int", Name: "Local Integrator", Prompt: "LOCAL-SPECIALIST-DISCIPLINE"}},
		Bindings:    map[string]string{"worker": "local-int"},
	}
	job := baseJob(repo)
	job.Base = base
	job.IdentitySnapshot = nil
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("bad result: %+v", res)
	}
	wIn := fakeInput(t, bin, "worker", "1")
	for _, want := range []string{"## Specialist Guidance: Local Integrator", "LOCAL-SPECIALIST-DISCIPLINE"} {
		if !strings.Contains(wIn, want) {
			t.Fatalf("legacy worker prompt missing %q\n%s", want, wIn)
		}
	}
	if strings.Contains(wIn, "FROZEN-") {
		t.Fatalf("legacy run must not render snapshot text: %s", wIn)
	}
}

// TestIdentityModelArgv: a frozen concrete model resolves to the CLI entry
// with the model as --model and the effort as the documented thinking
// suffix; nil keeps the role's configured command.
func TestIdentityModelArgv(t *testing.T) {
	if got := identityModelArgv(nil); got != nil {
		t.Fatalf("nil model must keep the role command, got %v", got)
	}
	got := identityModelArgv(&p.IdentityModel{CLI: "pi", Model: "zai-coding-cn/glm-5.3", Effort: "high"})
	want := []string{"pi", "--model", "zai-coding-cn/glm-5.3:high"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("argv %v, want %v", got, want)
	}
	got = identityModelArgv(&p.IdentityModel{CLI: "claude", Model: "sonnet"})
	if strings.Join(got, " ") != "claude --model sonnet" {
		t.Fatalf("argv without effort: %v", got)
	}
}
