package server

// Issue #1024, server side: a proved task-scope environment gap on an
// ordinary claim settles on its own path — it never counts as a failure
// of the work, arms the environment backoff, records the machine-scoped
// gate, and releases the claim without losing the confirmed progress.
// An unproved or unbound report keeps the conservative model-failure
// settlement; a released lease can never settle twice.

import (
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// taskLinux is the platform every task-gap report in this file observes.
func taskLinux() p.RunnerPlatform {
	return p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"}
}

// taskClaim runs one ordinary work claim as machine id with obs, and
// fails the test when nothing is dispatched.
func taskClaim(t *testing.T, s *Server, id string, obs *p.EnvObservation) p.Job {
	t.Helper()
	j, err := s.claim(gapRunnerCtx(t.Context(), id, obs), p.ClaimWork)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if j.Claim == "" {
		t.Fatal("claim must dispatch work")
	}
	return j
}

// taskTryClaim runs one ordinary work claim and reports whether anything
// was dispatched, never failing on an empty turn.
func taskTryClaim(t *testing.T, s *Server, id string, obs *p.EnvObservation) p.Job {
	t.Helper()
	j, err := s.claim(gapRunnerCtx(t.Context(), id, obs), p.ClaimWork)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return j
}

// taskChecks configures one formal check on the project, as the
// interrupted-check forms bind against it. The configured project is
// returned, since the caller's copy must bind against the same argv.
func taskChecks(t *testing.T, s *Server, pr p.Project) p.Project {
	t.Helper()
	pj := s.projects[pr.Name]
	pj.Checks = [][]string{{"go", "test", "./..."}}
	s.projects[pr.Name] = pj
	pr.Checks = pj.Checks
	return pr
}

// taskPreStart is the runner's 形态1 report: the Team never started, the
// git binary itself could not start, and no progress exists.
func taskPreStart(j p.Job) p.Result {
	return p.Result{
		Status:  "wait",
		Summary: "git 无法启动",
		EnvMissing: &p.EnvMissing{
			Scope: p.EnvScopeTask, Base: j.Base,
			Stage: p.EnvStageGit, Tool: "git",
			Cause:    "git: executable file not found in $PATH",
			Platform: taskLinux(),
		},
	}
}

// taskCheckGap is the runner's 形态2 report: a formal check was
// interrupted by a typed managed-family gap, the workspace was clean and
// pinned, and the confirmed handoff head travels in the report.
func taskCheckGap(t *testing.T, pr p.Project, j p.Job, head string) p.Result {
	t.Helper()
	return p.Result{
		Status:  "wait",
		Summary: "缺少 go 可执行文件",
		EnvMissing: &p.EnvMissing{
			Scope: p.EnvScopeTask, Base: j.Base, Head: head,
			CheckIndex: 0, ArgvDigest: p.EnvMissingArgvDigest(pr.Checks[0]),
			Tool: "go", Stage: p.EnvStageHostEntry,
			Cause:    "no go executable in controlled PATH",
			Platform: taskLinux(),
		},
	}
}

// taskDeliver delivers a fresh candidate for job j as an approved ready
// result, the way the shared ready helper does.
func taskDeliver(t *testing.T, s *Server, j p.Job) {
	t.Helper()
	h := seed.head
	if j.Base != seed.base {
		h = gitTest(t, j.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j.Base, "-m", "candidate")
	}
	gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, h)
	r := p.Result{Status: "ready", Summary: "done", Head: h, Evidence: "go test ./... passed", Review: p.Review{Decision: "approve", Message: "ok", Head: h, Base: j.Base, Digest: j.Digest}}
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatalf("deliver: %v", err)
	}
}

// taskGoObservation builds an observation whose go family carries the
// given probed facts.
func taskGoObservation(version, cache string) *p.EnvObservation {
	return &p.EnvObservation{
		Platform: taskLinux(),
		Tools:    []p.EnvToolFact{{Tool: "go", Version: version, Cache: cache}},
	}
}

// TestTaskEnvGapPreStartSettles proves the core acceptance for 形态1: a
// proved pre-start gap arms the environment backoff, records the machine
// gate, and releases the claim — the work is released as genuinely not
// started, never as a failure.
func TestTaskEnvGapPreStartSettles(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	j := taskClaim(t, s, "m1", nil)
	if err := s.Finish(t.Context(), j.Claim, taskPreStart(j)); err != nil {
		t.Fatalf("finish pre-start gap: %v", err)
	}
	d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "env" || d.Wait.Count != 1 {
		t.Fatalf("the gap must arm the environment backoff: %+v", d.Wait)
	}
	if d.EnvGap == nil || d.EnvGap.RunnerID != "m1" || d.EnvGap.Base != j.Base || d.EnvGap.Stage != p.EnvStageGit {
		t.Fatalf("the gap must record the machine gate: %+v", d.EnvGap)
	}
	if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key != "" {
		t.Fatalf("the claim must be released, got %q", key)
	}
	// No failure of the work: the issue is not held, blocked or paused.
	if d.Hold != "" {
		t.Fatalf("a proved gap must not hold the issue: %q", d.Hold)
	}
}

// TestTaskEnvGapNoImmediateRedispatch proves the repetition guard: while
// the environment backoff is live nothing is dispatched; once it falls
// due, the gate skips the one machine whose unchanged environment its own
// observation affirms, and any other machine receives the work.
func TestTaskEnvGapNoImmediateRedispatch(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	obs := taskGoObservation("1.22.5", "cafe")
	j := taskClaim(t, s, "m1", obs)
	if err := s.Finish(t.Context(), j.Claim, taskCheckGap(t, pr, j, j.Head)); err != nil {
		t.Fatalf("finish check gap: %v", err)
	}
	// While the backoff is live, nothing is dispatched at all.
	if j2 := taskTryClaim(t, s, "m2", nil); j2.Claim != "" {
		t.Fatal("the live backoff must hold the issue")
	}
	advanceClock(t, s, readDecisionOr(t, t.Context(), pr, j.Issue.ID).Wait.Next.Sub(s.now())+time.Second)
	// The unchanged machine is affirmed incompatible by its own
	// observation and is skipped.
	if j2 := taskTryClaim(t, s, "m1", obs); j2.Claim != "" {
		t.Fatal("the unchanged incompatible machine must be skipped")
	}
	// A different machine receives the work normally.
	j3 := taskClaim(t, s, "m2", nil)
	taskDeliver(t, s, j3)
}

// TestTaskEnvGapChangedEnvironmentRejudges proves the gate never blocks a
// changed environment: with the family fact changed, the same machine
// re-judges the environment and receives the work.
func TestTaskEnvGapChangedEnvironmentRejudges(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	obs := taskGoObservation("1.22.5", "cafe")
	j := taskClaim(t, s, "m1", obs)
	if err := s.Finish(t.Context(), j.Claim, taskCheckGap(t, pr, j, j.Head)); err != nil {
		t.Fatalf("finish check gap: %v", err)
	}
	advanceClock(t, s, readDecisionOr(t, t.Context(), pr, j.Issue.ID).Wait.Next.Sub(s.now())+time.Second)
	j2 := taskClaim(t, s, "m1", taskGoObservation("1.23.0", "cafe"))
	taskDeliver(t, s, j2)
	d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	if d.EnvGap != nil {
		t.Fatalf("a delivery must retire the machine record: %+v", d.EnvGap)
	}
}

// TestTaskEnvGapProgressForms covers the head binding: the confirmed
// handoff form (Head equal to the lease's carried head) and the
// unconfirmed form (Head empty — no lossless recovery is claimed) both
// settle as proved gaps, while an unverifiable head keeps the
// conservative path.
func TestTaskEnvGapProgressForms(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		head string // "" keeps the lease head, "empty" clears it, otherwise an unverifiable head
		env  bool
	}{
		{"confirmed carried head", "", true},
		{"unconfirmed empty head", "empty", true},
		{"unverifiable head", "0123456789abcdef0123456789abcdef01234567", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _, pr, _ := setup(t, false)
			pr = taskChecks(t, s, pr)
			j := taskClaim(t, s, "m1", nil)
			r := taskCheckGap(t, pr, j, j.Head)
			switch tc.head {
			case "":
			case "empty":
				r.EnvMissing.Head = ""
			default:
				r.EnvMissing.Head = tc.head
			}
			if err := s.Finish(t.Context(), j.Claim, r); err != nil {
				t.Fatalf("finish: %v", err)
			}
			d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
			if tc.env != (d.Wait != nil && d.Wait.Kind == "env") {
				t.Fatalf("settlement path mismatch: %+v", d.Wait)
			}
		})
	}
}

// TestTaskEnvGapUnprovedKeepsModelWait proves the conservative settlement:
// every unproved or unbound report — a mismatched baseline, a stale check
// digest, a stage that proves nothing, a ready or wait payload mixed in —
// falls back to the ordinary model-failure wait exactly as before #1024.
func TestTaskEnvGapUnprovedKeepsModelWait(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		mut  func(*p.EnvMissing, *p.Result)
	}{
		{"wrong base", func(m *p.EnvMissing, _ *p.Result) { m.Base = "0123456789abcdef0123456789abcdef01234567" }},
		{"wrong digest", func(m *p.EnvMissing, _ *p.Result) { m.ArgvDigest = strings.Repeat("ab", 32) }},
		{"unproved stage", func(m *p.EnvMissing, _ *p.Result) { m.Stage = p.EnvStageSpec }},
		{"cache stage without proof", func(m *p.EnvMissing, _ *p.Result) { m.Stage = p.EnvStageCache }},
		{"ready payload mixed in", func(_ *p.EnvMissing, r *p.Result) { r.Head = "0123456789abcdef0123456789abcdef01234567" }},
		{"wait payload mixed in", func(_ *p.EnvMissing, r *p.Result) { r.Wait = &p.WaitFailure{Reason: "model stalled"} }},
		{"invalid scope", func(m *p.EnvMissing, _ *p.Result) { m.Scope = "elsewhere" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _, pr, _ := setup(t, false)
			pr = taskChecks(t, s, pr)
			j := taskClaim(t, s, "m1", nil)
			r := taskCheckGap(t, pr, j, j.Head)
			tc.mut(r.EnvMissing, &r)
			if err := s.Finish(t.Context(), j.Claim, r); err != nil {
				t.Fatalf("finish: %v", err)
			}
			d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
			if d.Wait == nil || d.Wait.Kind != "model" || d.EnvGap != nil {
				t.Fatalf("an unproved report must keep the conservative settlement: %+v %+v", d.Wait, d.EnvGap)
			}
		})
	}
}

// TestTaskEnvGapLateReportStale proves an old Runner's late report can
// never settle twice: after the lease is released and the issue claimed
// anew, replaying the old claim key fails as stale and leaves the new
// round untouched.
func TestTaskEnvGapLateReportStale(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	j := taskClaim(t, s, "m1", nil)
	old := taskPreStart(j)
	oldKey := j.Claim
	if err := s.Finish(t.Context(), oldKey, old); err != nil {
		t.Fatalf("finish: %v", err)
	}
	advanceClock(t, s, time.Hour)
	j2 := taskClaim(t, s, "m2", nil)
	if err := s.Finish(t.Context(), oldKey, old); err == nil {
		t.Fatal("the released lease's late report must be stale")
	}
	// The replay must not have re-settled: the first genuine settlement's
	// counters stay exactly where they were.
	d := readDecisionOr(t, t.Context(), pr, j2.Issue.ID)
	if d.Wait != nil && d.Wait.Kind == "env" && d.Wait.Count != 1 {
		t.Fatalf("the late report must not re-settle: %+v", d.Wait)
	}
}
