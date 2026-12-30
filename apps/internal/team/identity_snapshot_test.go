package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	repo, bin, dir := teamBehaviorFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"build it","specialist":"integrator"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"rev1","specialist":"design-reviewer"}]}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt && git add f.txt && git commit -qm worker`, []string{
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
	repo, bin, dir := teamBehaviorFixture(t)
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"build it","specialist":"local-int"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt && git add f.txt && git commit -qm worker`, []string{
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

// TestIdentityModelArgv: a frozen concrete model resolves to each native
// adapter's own launch convention (verified against the installed CLIs'
// --help): codex through its native exec subcommand with the stdin prompt
// "-" and the -c model_reasoning_effort override, claude and pi through
// their native print entry -p (claude --effort, pi documented thinking
// suffix). A wrapper CLI keeps the bounded generic entry; nil keeps the
// role's configured command.
func TestIdentityModelArgv(t *testing.T) {
	if got := identityModelArgv(nil); got != nil {
		t.Fatalf("nil model must keep the role command, got %v", got)
	}
	want := []string{"codex", "exec", "--model", "gpt-5.4", "-c", "model_reasoning_effort=high", "-"}
	if got := identityModelArgv(&p.IdentityModel{CLI: "codex", Model: "gpt-5.4", Effort: "high"}); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("codex argv %v, want %v", got, want)
	}
	want = []string{"codex", "exec", "--model", "gpt-5.4", "-"}
	if got := identityModelArgv(&p.IdentityModel{CLI: "codex", Model: "gpt-5.4"}); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("codex argv without effort %v, want %v", got, want)
	}
	want = []string{"claude", "-p", "--model", "claude-sonnet-4-6", "--effort", "low"}
	if got := identityModelArgv(&p.IdentityModel{CLI: "claude", Model: "claude-sonnet-4-6", Effort: "low"}); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("claude argv %v, want %v", got, want)
	}
	want = []string{"claude", "-p", "--model", "sonnet"}
	if got := identityModelArgv(&p.IdentityModel{CLI: "claude", Model: "sonnet"}); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("claude argv without effort %v, want %v", got, want)
	}
	want = []string{"pi", "--model", "zai-coding-cn/glm-5.3:high", "-p"}
	if got := identityModelArgv(&p.IdentityModel{CLI: "pi", Model: "zai-coding-cn/glm-5.3", Effort: "high"}); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("pi argv %v, want %v", got, want)
	}
	want = []string{"teamctl", "--model", "glm-5.3:high"}
	if got := identityModelArgv(&p.IdentityModel{CLI: "teamctl", Model: "glm-5.3", Effort: "high"}); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("wrapper argv %v, want %v", got, want)
	}
}

// captureInput reads the stdin payload the capture fixture saved for one
// invocation.
func captureInput(t *testing.T, bin, name, n string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(bin, name+"-fixture", "lines.in-"+n+".md"))
	if err != nil {
		t.Fatalf("read %s input %s: %v", name, n, err)
	}
	return string(b)
}

func recordedArgv(t *testing.T, bin, name, n string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(bin, name+"-fixture", "lines.argv-"+n))
	if err != nil {
		t.Fatalf("read recorded argv: %v", err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

func equalArgs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestFrozenSnapshotModelReachesSessionArgv: a frozen concrete model is
// asserted through the real argv-consuming session launch — the run starts,
// the Lead staffs the canonical worker identity, and the worker's stub CLI
// records the exact argv it was exec'd with: the native codex exec entry
// with the frozen model, the effort override and the stdin prompt "-". The
// snapshot digest is also recorded once as an archived run event for the
// review audit.
func TestFrozenSnapshotModelReachesSessionArgv(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	useClaudeCaptureScratch(t)
	repo, bin, dir := launchFixture(t)
	bin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}
	// The frozen CLI is a bare name by protocol grammar; the stub must
	// therefore be what PATH resolves that name to, so the assertion reads
	// back the exact argv the real session launch consumed.
	t.Setenv("PATH", filepath.Join(bin, "codex-fixture")+string(filepath.ListSeparator)+os.Getenv("PATH"))
	base := headSHA(t, repo)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"build it","specialist":"worker"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	codex := captureCLIFixture(t, bin, "codex", []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	// The frozen worker makes a real edit so the round has a candidate.
	script, err := os.ReadFile(codex[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codex[0], []byte(strings.Replace(string(script), "#!/bin/sh\n", "#!/bin/sh\necho x > f.txt\n", 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{Lead: lead, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 60}
	ids := frozenBase()
	ids[1].Model = &p.IdentityModel{CLI: "codex", Model: "gpt-5.4", Effort: "high"}
	ids[1].Prompt = "FROZEN-WORKER-DISCIPLINE"
	job := baseJob(repo)
	job.Base = base
	job.Digest = "job-digest-argv"
	job.Branch = "clickvibe/snap1086-argv"
	job.IdentitySnapshot = frozenSnap(t, ids...)
	res, err := Run(context.Background(), job, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("bad result: %+v", res)
	}
	want := []string{"exec", "--model", "gpt-5.4", "-c", "model_reasoning_effort=high", "-"}
	got := recordedArgv(t, bin, "codex", "1")
	// The adapter injects its temporary `-c mcp_servers.clickvibe.*` options
	// between the CLI and exec; the frozen model tail must survive verbatim.
	at := slices.Index(got, "exec")
	if at < 1 || got[0] != codex[0] || len(got)-at != len(want) || !equalArgs(got[at:], want) {
		t.Fatalf("worker session argv %v, want injected -c prefix then %v", got, want)
	}
	for i := 1; i < at; i += 2 {
		if got[i] != "-c" || !strings.HasPrefix(got[i+1], "mcp_servers.clickvibe.") {
			t.Fatalf("worker session argv %v: only adapter MCP options may precede exec", got)
		}
	}
	wIn := captureInput(t, bin, "codex", "1")
	if !strings.Contains(wIn, "FROZEN-WORKER-DISCIPLINE") {
		t.Fatalf("worker prompt missing frozen discipline:\n%s", wIn)
	}
	if !sink.hasEvent("note", "identity snapshot "+job.IdentitySnapshot.Version) {
		t.Fatalf("the run must archive the snapshot digest once: %+v", eventsOfKind(t, &sink.memSink, "note"))
	}
	// Unified attribution (#1086): the profile event's structured
	// Member.Version is the full snapshot digest, while the rendered text
	// keeps the 16-hex guidance-content hash.
	for _, ev := range eventsOfKind(t, &sink.memSink, "profile") {
		if ev.Agent != "api" || ev.Member == nil {
			continue
		}
		if ev.Member.Version != job.IdentitySnapshot.Version || len(ev.Member.Version) != 64 {
			t.Fatalf("profile Member.Version must be the full snapshot digest, got %q", ev.Member.Version)
		}
		if !strings.Contains(ev.Text, "version ") || strings.Contains(ev.Text, ev.Member.Version) {
			t.Fatalf("profile text must keep the short guidance hash, got %q", ev.Text)
		}
	}
}

// TestFrozenSnapshotDeclaredRoleEnforcedAtStaffing: the Lead sees each
// frozen identity's declared role in the staffing list, and a staffing
// choice that crosses the declared scope is rejected with a diagnosis while
// the run continues — a frozen reviewer identity can never run as a worker
// and a frozen worker identity never as a reviewer. The hard-coded role
// tool ceilings stay in force independently (an over-privileged snapshot
// still fails the run before anything starts, per the early-rejection test).
func TestFrozenSnapshotDeclaredRoleEnforcedAtStaffing(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	base := headSHA(t, repo)
	// Turn order: the valid frozen worker staffing produces the candidate,
	// the crossing reviewer staffing is rejected, then the built-in reviewer
	// completes the round.
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"api","task":"build it","specialist":"integrator"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"rev1","specialist":"integrator"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo x > f.txt && git add f.txt && git commit -qm worker`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 30}
	job := baseJob(repo)
	job.Base = base
	job.Digest = "job-digest-role"
	job.Branch = "clickvibe/snap1086-role"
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
	// The staffing list names the declared role next to each identity.
	leadIn := fakeInput(t, bin, "lead", "1")
	for _, want := range []string{"integrator (Integrator) [worker]", "design-reviewer (Design Reviewer) [reviewer]"} {
		if !strings.Contains(leadIn, want) {
			t.Fatalf("staffing list missing %q\n%s", want, leadIn)
		}
	}
	// The second lead turn tried to staff the frozen worker identity as a
	// reviewer; the next prompt carries the rejection with a diagnosable
	// cause. The assign rejection is searched too when present.
	after := ""
	for i := 2; ; i++ {
		b, err := os.ReadFile(filepath.Join(bin, fmt.Sprintf("lead.lines.in-%d.md", i)))
		if err != nil {
			break
		}
		after += string(b)
		if i > 12 {
			break
		}
	}
	for _, want := range []string{
		`integrator" declares the worker role; a reviewer member cannot run it`,
	} {
		if !strings.Contains(after, want) {
			t.Fatalf("rejection missing %q\nlead2:\n%s\nlead3:\n%s", want,
				fakeInput(t, bin, "lead", "2"), fakeInput(t, bin, "lead", "3"))
		}
	}
	// The valid frozen worker staffing ran the frozen integrator text.
	wIn := fakeInput(t, bin, "worker", "1")
	if !strings.Contains(wIn, "FROZEN-INTEGRATOR-DISCIPLINE") {
		t.Fatalf("worker prompt missing frozen integrator discipline:\n%s", wIn)
	}
}

// TestDeclaredRoleRejectedBothDirections: the declared-role check itself
// rejects a frozen reviewer identity staffed as a worker and a frozen
// worker identity staffed as a reviewer, while a matching role and a
// definition without a declared role stay acceptable.
func TestDeclaredRoleRejectedBothDirections(t *testing.T) {
	models := p.Models{Specialists: []p.Specialist{
		{ID: "rev-id", Role: string(p.IdentityRoleReviewer)},
		{ID: "work-id", Role: string(p.IdentityRoleWorker)},
		{ID: "free-id"},
	}}
	rev, _ := bindSpecialist(models, "rev-id", map[string][]skill{})
	work, _ := bindSpecialist(models, "work-id", map[string][]skill{})
	free, _ := bindSpecialist(models, "free-id", map[string][]skill{})

	if err := checkDeclaredRole("worker", &rev); err == nil || !strings.Contains(err.Error(), `declares the reviewer role; a worker member cannot run it`) {
		t.Fatalf("reviewer identity as worker must be rejected, got %v", err)
	}
	if err := checkDeclaredRole("reviewer", &work); err == nil || !strings.Contains(err.Error(), `declares the worker role; a reviewer member cannot run it`) {
		t.Fatalf("worker identity as reviewer must be rejected, got %v", err)
	}
	if err := checkDeclaredRole("worker", &work); err != nil {
		t.Fatalf("matching role must be accepted: %v", err)
	}
	if err := checkDeclaredRole("reviewer", &free); err != nil {
		t.Fatalf("undeclared role must stay unrestricted: %v", err)
	}
}
