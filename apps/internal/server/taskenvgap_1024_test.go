package server

// Issue #1024, server side: a proved task-scope environment gap on an
// ordinary claim settles on its own path — it never counts as a failure
// of the work, arms the environment backoff, records the machine-scoped
// gate, and releases the claim without losing the confirmed progress.
// An unproved or unbound report keeps the conservative model-failure
// settlement; a released lease can never settle twice.

import (
	"context"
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

// taskConfirmedGap records development progress for j's issue — the
// existing progress contract — and returns the confirmed candidate head
// and the runner's 形态2 report carrying it: the Runner's echo discipline
// names a head only when the confirmed candidate covers all the work.
func taskConfirmedGap(t *testing.T, ctx context.Context, pr p.Project, j p.Job) (string, p.Result) {
	t.Helper()
	tree := gitTest(t, pr.Path, "mktree")
	cand := gitTest(t, pr.Path, "commit-tree", tree, "-p", j.Base, "-m", "progress")
	version := writeProgress(t, ctx, pr, j.Issue.ID, cand, j.Base, "gap-digest")
	if version == cand {
		t.Fatal("the progress ref version must differ from the candidate")
	}
	return cand, taskCheckGap(t, pr, j, cand)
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

// TestTaskEnvGapNoImmediateRedispatch proves the repetition guard: the
// live environment backoff never holds the issue for every machine —
// another machine receives the work immediately — while the one machine
// whose unchanged environment its own observation affirms is skipped by
// the gate.
func TestTaskEnvGapNoImmediateRedispatch(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	ctx := t.Context()
	obs := taskGoObservation("1.22.5", "cafe")
	j := taskClaim(t, s, "m1", obs)
	_, r := taskConfirmedGap(t, ctx, pr, j)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatalf("finish check gap: %v", err)
	}
	// The unchanged machine is affirmed incompatible by its own
	// observation and is skipped at once, without waiting anything out.
	if j2 := taskTryClaim(t, s, "m1", obs); j2.Claim != "" {
		t.Fatal("the unchanged incompatible machine must be skipped")
	}
	// A different machine receives the work immediately: the environment
	// backoff never blocks every machine.
	j2 := taskClaim(t, s, "m2", nil)
	taskDeliver(t, s, j2)
}

// TestTaskEnvGapNamedMachinePaced proves the named machine's repetition
// pacing: without an affirmable observation it waits the environment
// backoff out and then re-judges normally.
func TestTaskEnvGapNamedMachinePaced(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	j := taskClaim(t, s, "m1", nil)
	if err := s.Finish(t.Context(), j.Claim, taskPreStart(j)); err != nil {
		t.Fatalf("finish pre-start gap: %v", err)
	}
	// The named machine waits the environment backoff out.
	if j2 := taskTryClaim(t, s, "m1", nil); j2.Claim != "" {
		t.Fatal("the named machine must wait the environment backoff out")
	}
	advanceClock(t, s, readDecisionOr(t, t.Context(), pr, j.Issue.ID).Wait.Next.Sub(s.now())+time.Second)
	j2 := taskClaim(t, s, "m1", nil)
	taskDeliver(t, s, j2)
}

// TestTaskEnvGapChangedEnvironmentRejudges proves the gate never blocks a
// changed environment: with the family fact positively changed, the same
// machine re-judges the environment immediately — the observation is
// fresher than the backoff schedule — and receives the work.
func TestTaskEnvGapChangedEnvironmentRejudges(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	ctx := t.Context()
	obs := taskGoObservation("1.22.5", "cafe")
	j := taskClaim(t, s, "m1", obs)
	_, r := taskConfirmedGap(t, ctx, pr, j)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatalf("finish check gap: %v", err)
	}
	j2 := taskClaim(t, s, "m1", taskGoObservation("1.23.0", "cafe"))
	taskDeliver(t, s, j2)
	d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	if d.EnvGap != nil {
		t.Fatalf("a delivery must retire the machine record: %+v", d.EnvGap)
	}
}

// TestTaskEnvGapProgressForms covers the head binding's minimal verifiable
// distinction: a pre-start report affirming the head-less lease proves
// "not started"; a report naming the issue's current confirmed candidate
// proves "confirmed handoff"; an old progress-ref version, a stale start
// or any other historical ref proves nothing — the latest state is the
// candidate and nothing else — and joins the unconfirmed forms (the
// empty head on a check gap, an unverifiable head), which settle the
// typed pinned path, never the model wait.
func TestTaskEnvGapProgressForms(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		head string // "candidate" confirms, "version" is the old ref value, "empty" clears it, otherwise an unverifiable head
		pre  bool   // pre-start form instead of a running-check gap
		env  bool   // either settlement form; false keeps the model wait
		pin  bool   // the unconfirmed pinned form: the record marks the machine
	}{
		{"pre-start head-less lease", "", true, true, false},
		{"confirmed candidate handoff", "candidate", false, true, false},
		{"old version ref is not the candidate", "version", false, true, true},
		{"unconfirmed empty head on a check gap", "empty", false, true, true},
		{"unverifiable head", "0123456789abcdef0123456789abcdef01234567", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _, pr, _ := setup(t, false)
			pr = taskChecks(t, s, pr)
			ctx := t.Context()
			j := taskClaim(t, s, "m1", nil)
			var r p.Result
			if tc.pre {
				r = taskPreStart(j)
			} else {
				cand, rr := taskConfirmedGap(t, ctx, pr, j)
				r = rr
				switch tc.head {
				case "candidate":
				case "version":
					jp, rerr := readJobProgress(ctx, pr.Path, j.Issue.ID)
					if rerr != nil || jp == nil || jp.Version == "" {
						t.Fatalf("read progress ref: %v", rerr)
					}
					r.EnvMissing.Head = jp.Version
				case "empty":
					r.EnvMissing.Head = ""
				default:
					r.EnvMissing.Head = tc.head
				}
				_ = cand
			}
			if err := s.Finish(ctx, j.Claim, r); err != nil {
				t.Fatalf("finish: %v", err)
			}
			d := readDecisionOr(t, ctx, pr, j.Issue.ID)
			if tc.env != (d.Wait != nil && d.Wait.Kind == "env") {
				t.Fatalf("settlement path mismatch: %+v", d.Wait)
			}
			if tc.pin != (d.EnvGap != nil && d.EnvGap.Unconfirmed) {
				t.Fatalf("pin state mismatch: %+v", d.EnvGap)
			}
			if tc.pin && d.Hold != "paused" {
				t.Fatalf("the unconfirmed form must pause for a human: hold %q", d.Hold)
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
		{"running check with pre-start stage", func(m *p.EnvMissing, _ *p.Result) { m.Stage = p.EnvStageGit }},
		{"running check without family tool", func(m *p.EnvMissing, _ *p.Result) { m.Tool = "git" }},
		{"task-only stage with family tool", func(m *p.EnvMissing, _ *p.Result) {
			m.Stage = p.EnvStageGit
			m.Tool = "go"
			m.ArgvDigest = ""
			m.CheckIndex = 0
		}},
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

// TestTaskEnvGapUnconfirmedHandoffKeepsScene proves the typed unconfirmed
// handoff (#1024): a running-check gap whose report names no head —
// started work, unconfirmed state — settles into the existing human
// pause (never a model failure count), records the pinned machine marker,
// and keeps the Runner's own bounded summary in the user-facing reason,
// which refuses lossless recovery and never promises a preserved scene
// the Server holds no receipt of. No machine — the named one included,
// on its backoff schedule — receives the issue automatically; restart,
// a moved candidate or a changed configuration keeps the pause; only the
// existing resume entry hands the work back out.
func TestTaskEnvGapUnconfirmedHandoffKeepsScene(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	j := taskClaim(t, s, "m1", nil)
	r := taskCheckGap(t, pr, j, j.Head)
	r.EnvMissing.Head = ""
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatalf("finish: %v", err)
	}
	d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	if d.Hold != "paused" || d.Wait == nil || d.Wait.Kind != "env" || d.Wait.Count != 1 {
		t.Fatalf("the unconfirmed handoff must pause for a human on the env record: hold %q wait %+v", d.Hold, d.Wait)
	}
	if d.EnvGap == nil || !d.EnvGap.Unconfirmed || d.EnvGap.RunnerID != "m1" {
		t.Fatalf("the record must pin the scene machine: %+v", d.EnvGap)
	}
	if !strings.Contains(d.Wait.Reason, "no go executable in controlled PATH") || !strings.Contains(d.Wait.Reason, "不视为无损恢复") {
		t.Fatalf("the reason must keep the bounded summary and refuse lossless recovery: %q", d.Wait.Reason)
	}
	if strings.Contains(d.Wait.Reason, "现场保留在原机") || !strings.Contains(d.Wait.Reason, "现场是否留存需原机核实") {
		t.Fatalf("the reason must not promise a preserved scene the Server holds no receipt of: %q", d.Wait.Reason)
	}
	if key := s.issueLeaseKey(pr.Name, j.Issue.ID); key != "" {
		t.Fatalf("the claim must be released, got %q", key)
	}
	// No machine takes the issue automatically: not another machine, not
	// the named machine after its backoff window, not after a moved
	// candidate or a changed check configuration, and not after a restart.
	if j2 := taskTryClaim(t, s, "m2", nil); j2.Claim != "" {
		t.Fatal("another machine must not take the paused issue")
	}
	advanceClock(t, s, time.Hour)
	if j2 := taskTryClaim(t, s, "m1", taskGoObservation("1.23.0", "decaf")); j2.Claim != "" {
		t.Fatal("the named machine must not auto-reclaim, changed environment or not")
	}
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", seed.head, "-m", "moved"))
	pj := s.projects[pr.Name]
	pj.Checks = [][]string{{"go", "vet", "./..."}}
	s.projects[pr.Name] = pj
	s = restart(t, s, pr)
	if j2 := taskTryClaim(t, s, "m1", nil); j2.Claim != "" {
		t.Fatal("the pause must survive a restart, a moved candidate and a changed configuration")
	}
	// The existing resume entry is the only way back: it withdraws the
	// paused round, and the work is handed out again — the explicit human
	// confirmation the unverified scene requires.
	if err := s.Act(t.Context(), p.Action{Action: "resume", Project: pr.Name, Issue: j.Issue.ID}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	j2 := taskClaim(t, s, "m2", nil)
	taskDeliver(t, s, j2)
	d = readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	if d.EnvGap != nil {
		t.Fatalf("a delivery must retire the pinned record: %+v", d.EnvGap)
	}
}

// TestTaskEnvGapHandoffPausedIgnoresEnvironment proves the unconfirmed
// handoff never auto-recovers, even on affirmative evidence: when the
// named machine's own poll positively observes a changed environment, the
// issue stays paused — the human resume entry, not an observation, is
// what reopens an unverified scene.
func TestTaskEnvGapHandoffPausedIgnoresEnvironment(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	obs := taskGoObservation("1.22.5", "cafe")
	j := taskClaim(t, s, "m1", obs)
	r := taskCheckGap(t, pr, j, j.Head)
	r.EnvMissing.Head = ""
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if j2 := taskTryClaim(t, s, "m1", taskGoObservation("1.23.0", "decaf")); j2.Claim != "" {
		t.Fatal("a changed environment must not auto-reopen the unconfirmed handoff")
	}
}

// TestTaskEnvGapStaleRecordRejudges proves the gate uses the record's own
// binding: a changed check configuration, or a moved project base, makes
// the record stale and the previously blocked machine receives the work
// immediately.
func TestTaskEnvGapStaleRecordRejudges(t *testing.T) {
	t.Parallel()
	t.Run("changed check configuration", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		pr = taskChecks(t, s, pr)
		ctx := t.Context()
		obs := taskGoObservation("1.22.5", "cafe")
		j := taskClaim(t, s, "m1", obs)
		_, r := taskConfirmedGap(t, ctx, pr, j)
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatalf("finish: %v", err)
		}
		pj := s.projects[pr.Name]
		pj.Checks = [][]string{{"go", "vet", "./..."}}
		s.projects[pr.Name] = pj
		j2 := taskClaim(t, s, "m1", obs)
		taskDeliver(t, s, j2)
	})
	t.Run("moved project base", func(t *testing.T) {
		t.Parallel()
		s, f, pr, _ := setup(t, false)
		pr = taskChecks(t, s, pr)
		ctx := t.Context()
		obs := taskGoObservation("1.22.5", "cafe")
		j := taskClaim(t, s, "m1", obs)
		_, r := taskConfirmedGap(t, ctx, pr, j)
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatalf("finish: %v", err)
		}
		f.mu.Lock()
		f.base = gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", seed.base, "-m", "new base")
		f.mu.Unlock()
		j2 := taskClaim(t, s, "m1", obs)
		taskDeliver(t, s, j2)
	})
	t.Run("moved candidate", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		pr = taskChecks(t, s, pr)
		ctx := t.Context()
		obs := taskGoObservation("1.22.5", "cafe")
		j := taskClaim(t, s, "m1", obs)
		_, r := taskConfirmedGap(t, ctx, pr, j)
		if err := s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatalf("finish: %v", err)
		}
		// The applicable candidate moved: the issue branch advanced beyond
		// the head the gap settled against, so the record is stale and the
		// previously named machine re-judges immediately.
		moved := gitTest(t, pr.Path, "commit-tree", "HEAD^{tree}", "-p", seed.head, "-m", "moved")
		gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, moved)
		j2 := taskClaim(t, s, "m1", obs)
		taskDeliver(t, s, j2)
	})
}

// TestTaskEnvGapRestartKeepsGate proves the record alone drives the gate
// after a Server restart: the named unchanged machine stays skipped and
// another machine receives the work immediately.
func TestTaskEnvGapRestartKeepsGate(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	ctx := t.Context()
	obs := taskGoObservation("1.22.5", "cafe")
	j := taskClaim(t, s, "m1", obs)
	_, r := taskConfirmedGap(t, ctx, pr, j)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatalf("finish: %v", err)
	}
	s = restart(t, s, pr)
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "env" || d.EnvGap == nil {
		t.Fatalf("the restart must keep the settled record: %+v %+v", d.Wait, d.EnvGap)
	}
	if j2 := taskTryClaim(t, s, "m1", obs); j2.Claim != "" {
		t.Fatal("the unchanged machine must stay skipped after a restart")
	}
	j2 := taskClaim(t, s, "m2", nil)
	taskDeliver(t, s, j2)
}

// TestTaskEnvGapOwnFailureChain proves the environment chain never
// inherits the ordinary failure count it interrupts, and a later ordinary
// failure never inherits the environment chain's count.
func TestTaskEnvGapOwnFailureChain(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	pr = taskChecks(t, s, pr)
	ctx := t.Context()
	stall := func(j p.Job) p.Result {
		return p.Result{Status: "wait", Summary: "模型超时"}
	}
	// Two ordinary waits arm a model streak of two.
	j := taskClaim(t, s, "m1", nil)
	if err := s.Finish(ctx, j.Claim, stall(j)); err != nil {
		t.Fatalf("finish: %v", err)
	}
	advanceClock(t, s, readDecisionOr(t, ctx, pr, j.Issue.ID).Wait.Next.Sub(s.now())+time.Second)
	j = taskClaim(t, s, "m1", nil)
	if err := s.Finish(ctx, j.Claim, stall(j)); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.Wait.Count != 2 {
		t.Fatalf("the model streak must count two: %+v", d.Wait)
	}
	// The proved gap opens its own environment chain at one.
	advanceClock(t, s, readDecisionOr(t, ctx, pr, j.Issue.ID).Wait.Next.Sub(s.now())+time.Second)
	j = taskClaim(t, s, "m1", nil)
	if err := s.Finish(ctx, j.Claim, taskPreStart(j)); err != nil {
		t.Fatalf("finish gap: %v", err)
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.Wait == nil || d.Wait.Kind != "env" || d.Wait.Count != 1 {
		t.Fatalf("the environment chain must start at one: %+v", d.Wait)
	}
	// A later ordinary failure starts a fresh model chain at one.
	advanceClock(t, s, readDecisionOr(t, ctx, pr, j.Issue.ID).Wait.Next.Sub(s.now())+time.Second)
	j = taskClaim(t, s, "m1", nil)
	if err := s.Finish(ctx, j.Claim, stall(j)); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.Wait == nil || d.Wait.Kind != "model" || d.Wait.Count != 1 {
		t.Fatalf("the model chain must restart at one: %+v", d.Wait)
	}
}
