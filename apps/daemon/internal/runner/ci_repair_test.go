package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const priorDesignReport = `{"decision":"CHANGES_REQUIRED","baseline":"1111111111111111111111111111111111111111","summary":"previous blocking finding","breakerState":"DESIGN_TRIPPED","scopeAudit":"INCOMPLETE"}`

func TestCIRepairKeepsReviewHistory(t *testing.T) {
	for _, tc := range []struct {
		name, state              string
		limit, rounds, nextRound int
	}{
		{"automatic", store.Running, 3, 1, 2},
		{"opt out", store.NeedsInput, 0, 0, 0},
		{"exhausted", store.NeedsInput, 3, 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, task, repo, _, wsDir := newReviewerFixture(t)
			ctx := t.Context()
			repo.MaxCIRepairRounds = tc.limit
			task, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
				current.ReviewReport = priorDesignReport
				current.ReviewRounds, current.ConsecutiveDesignTrips = 2, 1
				current.CIRepairRounds = tc.rounds
				current.ReviewedSHA, current.ApprovedSHA = reviewCandidateHEAD, reviewCandidateHEAD
				current.ReviewedBaseSHA = reviewFrozenBase
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			pr := engine.GitHub.(*fakeReviewGitHub).pr
			pr.ChecksGreen = false
			_, gateErr := engine.waitForChecks(ctx, &task, repo, Workspace{Dir: wsDir}, pr,
				reviewCandidateHEAD, reviewFrozenBase, true)
			if !errors.Is(gateErr, merge.ErrChecksFailed) {
				t.Fatalf("expected failed checks, got %v", gateErr)
			}
			if err := engine.routeReviewCIError(ctx, &task, repo, gateErr); err != nil {
				t.Fatal(err)
			}
			current, err := engine.Store.Task(ctx, task.ID)
			if err != nil || current.State != tc.state || current.CIRepairRounds != tc.nextRound ||
				current.ReviewRounds != 2 || current.ConsecutiveDesignTrips != 1 ||
				current.ReviewedSHA != "" || current.ApprovedSHA != "" || current.ReviewedBaseSHA != "" ||
				current.ReviewReport != priorDesignReport {
				t.Fatalf("CI route lost history or retained current approval: %+v (%v)", current, err)
			}
			controller := NewTaskController(ControllerConfig{Task: current, Repo: repo})
			controller.actors["first"] = &controllerActor{
				actor: store.Actor{Role: "worker", TargetFiles: []string{"first.go"}},
				turn:  &store.ActorTurn{},
			}
			if err := controller.canRunWorker("second", []string{"second.go"}); err == nil ||
				!strings.Contains(err.Error(), "DESIGN_TRIPPED") {
				t.Fatalf("Design Reset failed to reject a second Worker: %v", err)
			}
			if prompt := reviewerPrompt("skill", discovery.Issue{}, pr, nil, current, reviewFrozenBase, reviewCandidateHEAD, legacyVerdictInstruction); !strings.Contains(prompt, priorDesignReport) {
				t.Fatal("independent Reviewer lost prior findings")
			}
		})
	}
}

func TestCIRepairSameHeadLeadDoneRequiresFreshReview(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.repo.MaxCIRepairRounds = 2
	head := f.commitCandidate("candidate")
	f.seedPR17()
	base := f.originBase()
	report := fmt.Sprintf(`{"decision":"APPROVE","baseline":%q,"summary":"historical approval"}`, head)
	f.seedMergingAdmission(func(task *store.Task) {
		task.ResumeState, task.Branch, task.PRNumber = store.Reviewing, strictIssueBranch, 17
		task.ReviewReport, task.ReviewRounds = report, 1
		task.ReviewedSHA, task.ApprovedSHA, task.ReviewedBaseSHA = head, head, base
	})
	task := f.claimQueued()
	ws, err := f.engine.Worktrees.Prepare(f.ctx, f.repo, task.IssueNumber, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.engine.routeReviewCIError(f.ctx, &task, f.repo, &ciFailure{
		workspace: ws, prNumber: 17, head: head, summary: "compile (FAILURE)",
	}); err != nil {
		t.Fatal(err)
	}
	var leadSawHistory bool
	worktrees := &ciLeadWorktrees{WorktreeManager: f.engine.Worktrees}
	f.engine.Worktrees = worktrees
	f.engine.NewDriver = func(config.Role) (SessionDriver, error) {
		return &fixtureLeadDriver{
			sessionID: "ci-repair-lead", events: make(chan SessionEvent, 4),
			fake: func(_ context.Context, req AgentRequest, _ Hooks) (Result, error) {
				leadSawHistory = strings.Contains(req.Prompt, report)
				return Result{Text: `{"status":"done","summary":"External CI issue resolved"}`}, nil
			},
		}, nil
	}
	if err := f.engine.lead(f.ctx, &task, f.repo); err != nil {
		t.Fatal(err)
	}
	if !leadSawHistory || task.State != store.Reviewing || task.ReviewedBaseSHA != base ||
		task.ReviewedSHA != "" || task.ApprovedSHA != "" || task.ReviewRounds != 1 ||
		task.ReviewReport != report || f.host.branchHead(strictIssueBranch) != head || worktrees.pushes != 1 {
		t.Fatalf("same-HEAD Lead done did not hand off to fresh review: %+v (Lead saw history: %t)", task, leadSawHistory)
	}
	if err := f.engine.review(f.ctx, &task, f.repo); err != nil {
		t.Fatal(err)
	}
	if f.reviews != 1 || task.State != store.ReadyToMerge || task.ReviewRounds != 2 ||
		task.ReviewReport == report || task.ReviewedSHA != head {
		t.Fatalf("fresh approval was not recorded exactly once: %+v (reviews: %d)", task, f.reviews)
	}
}

type ciLeadWorktrees struct {
	WorktreeManager
	pushes int
}

func (w *ciLeadWorktrees) PushSHA(ctx context.Context, repo config.Repo, ws Workspace, sha string) error {
	w.pushes++
	return w.WorktreeManager.PushSHA(ctx, repo, ws, sha)
}

func TestCIFailureSummary(t *testing.T) {
	pr := merge.PullRequest{MergeStatus: "UNSTABLE", Checks: []merge.CheckEvidence{
		{Name: "success", Conclusion: "SUCCESS"},
		{Name: "waiting", Status: "IN_PROGRESS"},
		{Name: "neutral", Conclusion: "NEUTRAL"},
		{Context: "expected", State: "EXPECTED"},
		{Name: "build\nwindows\x00ghp_shortFixture", Conclusion: "FAILURE"},
		{Context: "deploy Authorization: Basic opaqueCredential", State: "error"},
		{Name: "test https://user:password@example.test/path", Conclusion: "TIMED_OUT"},
		{Name: strings.Repeat("界", 229) + " github_pat_" + strings.Repeat("z", 400) + " trailing text", Conclusion: "CANCELLED"},
		{Name: "overflow", Conclusion: "FAILURE"},
	}}
	summary := failingCheckSummary(pr)
	for _, want := range []string{
		"build windows [REDACTED] (FAILURE)", "deploy Authorization: Basic [REDACTED] (ERROR)",
		"test https://[REDACTED]@example.test/path (TIMED_OUT)", "[REDACTED]... (CANCELLED)",
		"additional failed checks omitted",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary omitted %q: %q", want, summary)
		}
	}
	for _, forbidden := range []string{"ghp_", "github_pat_", "opaqueCredential", "user:password", "overflow", "success", "waiting", "neutral", "expected"} {
		if strings.Contains(summary, forbidden) {
			t.Errorf("summary contains %q", forbidden)
		}
	}
	if strings.ContainsAny(summary, "\r\n\t\x00") || !utf8.ValidString(summary) || utf8.RuneCountInString(summary) > 1100 {
		t.Fatalf("invalid or unbounded CI summary: %q", summary)
	}
	pr.RequiredFailedChecks = pr.Checks[4:]
	if got := failingCheckSummary(pr); got != summary {
		t.Fatalf("required summary changed redaction or bounds: %q", got)
	}
	pr.RequiredFailedChecks = []merge.CheckEvidence{{Name: "\x00", Conclusion: "FAILURE"}}
	if got := failingCheckSummary(pr); got != summary {
		t.Fatalf("unusable required name prevented the rollup fallback: %q", got)
	}
	pr.RequiredFailedChecks = []merge.CheckEvidence{{Name: "required-compile"}}
	if got := failingCheckSummary(pr); got != "required-compile (FAILURE)" {
		t.Fatalf("missing required state obscured the failure: %q", got)
	}
	pr.RequiredFailedChecks = nil
	pr.Checks = pr.Checks[:4]
	if fallback := failingCheckSummary(pr); !strings.Contains(fallback, "merge status: UNSTABLE") {
		t.Fatalf("missing gate fallback: %q", fallback)
	}
	pr.MergeStatus = ""
	if fallback := failingCheckSummary(pr); fallback != "required checks failed the GitHub merge gate" {
		t.Fatalf("missing unnamed gate failure: %q", fallback)
	}
}

func TestCIRepairReportsRequiredFailureAheadOfRollup(t *testing.T) {
	const want = "required-compile (FAILURE)"
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
case "$1 $2" in
  "pr view") printf '%%s\n' '{"number":21,"url":"https://github.com/testorg/project/pull/21","state":"OPEN",
    "headRefName":"ck/task-7","headRefOid":"%s","baseRefName":"main","baseRefOid":"%s",
    "mergeable":"MERGEABLE","mergeStateStatus":"BLOCKED","statusCheckRollup":[
      {"name":"optional-1","conclusion":"FAILURE"},{"name":"optional-2","conclusion":"FAILURE"},
      {"name":"optional-3","conclusion":"FAILURE"},{"name":"optional-4","conclusion":"FAILURE"},
      {"name":"optional-5","conclusion":"FAILURE"},{"name":"required-compile","conclusion":"FAILURE"}
    ]}';;
  "pr checks") printf '%%s\n' '[{"name":"required-compile","bucket":"fail","state":"FAILURE"}]';;
  *) printf 'unexpected gh invocation: %%s\n' "$*" >&2; exit 99 ;;
esac
`, reviewCandidateHEAD, reviewFrozenBase)
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, tc := range []struct {
		name          string
		limit, rounds int
		pauseReason   string
	}{
		{name: "Lead mailbox", limit: 2},
		{name: "opt out", pauseReason: "此仓库已禁用自动修复"},
		{name: "cap reached", limit: 2, rounds: 2, pauseReason: "已用完 2 轮自动修复额度"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, task, repo, _, wsDir := newReviewerFixture(t)
			repo.MaxCIRepairRounds = tc.limit
			ctx := t.Context()
			if tc.rounds > 0 {
				var err error
				task, err = engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
					current.CIRepairRounds = tc.rounds
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			pr, err := github.New(nil).GetPR(ctx, repo, task.PRNumber)
			if err != nil {
				t.Fatal(err)
			}
			_, gateErr := engine.waitForChecks(ctx, &task, repo, Workspace{Dir: wsDir}, pr,
				reviewCandidateHEAD, reviewFrozenBase, true)
			if !errors.Is(gateErr, merge.ErrChecksFailed) {
				t.Fatalf("expected required check failure, got %v", gateErr)
			}
			if err := engine.routeReviewCIError(ctx, &task, repo, gateErr); err != nil {
				t.Fatal(err)
			}
			if tc.pauseReason == "" {
				messages, err := engine.Store.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
				if err != nil {
					t.Fatal(err)
				}
				if len(messages) != 1 || messages[0].Kind != store.MailboxCIChecksFailed {
					t.Fatalf("unexpected Lead mailbox: %+v", messages)
				}
				var event ciRepairEvent
				if err := json.Unmarshal(messages[0].Payload, &event); err != nil {
					t.Fatal(err)
				}
				if event.Summary != want {
					t.Fatalf("Lead mailbox summary = %q, want %q", event.Summary, want)
				}
			} else {
				attention, err := engine.Store.OpenAttention(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				wantPrompt := fmt.Sprintf("代码审查阶段的 GitHub CI 未通过。PR #21，HEAD %s。%s。%s。请处理外部阻断或回复修复指示，Lead 将继续开发。",
					reviewCandidateHEAD, want, tc.pauseReason)
				if attention.Kind != store.NeedsInput || attention.Prompt != wantPrompt {
					t.Fatalf("attention kind = %q, prompt = %q, want %q with prompt %q", attention.Kind, attention.Prompt, store.NeedsInput, wantPrompt)
				}
			}
		})
	}
}

func TestCIRepairRejectsPendingEffectAddedAfterSnapshot(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	repo.MaxCIRepairRounds = 2
	ctx := t.Context()
	pr := engine.GitHub.(*fakeReviewGitHub).pr
	pr.ChecksGreen = false
	_, gateErr := engine.waitForChecks(ctx, &task, repo, Workspace{Dir: wsDir}, pr,
		reviewCandidateHEAD, reviewFrozenBase, true)
	if !errors.Is(gateErr, merge.ErrChecksFailed) {
		t.Fatalf("CI failure lost merge sentinel: %v", gateErr)
	}
	detaching, cancel := context.WithCancelCause(ctx)
	cancel(ErrHotDetach)
	if err := engine.routeReviewCIError(detaching, &task, repo, gateErr); !errors.Is(err, ErrHotDetach) {
		t.Fatalf("CI route ignored hot detach: %v", err)
	}
	effect := "push:" + reviewCandidateHEAD
	if _, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
		current.PendingEffect = effect
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := engine.routeReviewCIError(ctx, &task, repo, gateErr); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("CI route accepted a stale attempt with pending effect: %v", err)
	}
	current, err := engine.Store.Task(ctx, task.ID)
	if err != nil || current.State != store.Reviewing || current.PendingEffect != effect || current.CIRepairRounds != 0 {
		t.Fatalf("CI route modified pending effect: %+v (%v)", current, err)
	}
}

type ciSequenceGitHub struct {
	GitHub
	prs []merge.PullRequest
}

func (h *ciSequenceGitHub) GetPR(context.Context, config.Repo, int) (merge.PullRequest, error) {
	if len(h.prs) == 0 {
		return merge.PullRequest{}, errors.New("unexpected PR read")
	}
	pr := h.prs[0]
	h.prs = h.prs[1:]
	return pr, nil
}

func TestCIRepairDurableApprovalPendingDrainAndGreen(t *testing.T) {
	f := newStrictFixture(t, "manual")
	head := f.commitCandidate("candidate")
	f.seedPR17()
	pr, err := f.host.GetPR(f.ctx, f.repo, 17)
	if err != nil {
		t.Fatal(err)
	}
	pending := pr
	pending.ChecksGreen, pending.ChecksPending = false, true
	host := &ciSequenceGitHub{GitHub: f.host, prs: []merge.PullRequest{pending, pending}}
	f.engine.GitHub = host
	f.engine.CIPollInterval = time.Millisecond
	f.engine.DrainMode = func(context.Context) (string, error) {
		if len(host.prs) == 0 {
			return "stage", nil
		}
		return "", nil
	}
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber, task.PRURL = strictIssueBranch, 17, pr.URL
		task.ResumeState, task.ReviewedSHA, task.ReviewedBaseSHA = store.Reviewing, head, pr.BaseSHA
		task.ReviewReport, task.ReviewRounds, task.CIRepairRounds = "durable approval", 1, 2
	})
	if err := f.engine.Run(f.ctx, f.claimQueued()); err != nil {
		t.Fatal(err)
	}
	parked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || parked.State != store.Queued || parked.ResumeState != store.Reviewing ||
		parked.CIRepairRounds != 2 || parked.ReviewedSHA != head || parked.ReviewRounds != 1 {
		t.Fatalf("pending CI lost the streak or approval at drain: %+v (%v)", parked, err)
	}
	if _, err := f.db.OpenAttention(f.ctx, parked.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("pending CI opened attention: %v", err)
	}
	f.engine.DrainMode = nil
	host.prs = []merge.PullRequest{pending, pr}
	if err := f.engine.Run(f.ctx, f.claimQueued()); err != nil {
		t.Fatal(err)
	}
	final, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || len(host.prs) != 0 || final.State != store.ReadyToMerge || final.CIRepairRounds != 0 ||
		final.ReviewRounds != 1 || f.reviews != 0 || f.leadCalls != 0 {
		t.Fatalf("green durable approval did not reset CI rounds: %+v (%v)", final, err)
	}
}

func TestCIRepairDoesNotHandlePendingEffectOrMergeGate(t *testing.T) {
	for _, stage := range []string{store.Reviewing, store.Merging} {
		t.Run(stage, func(t *testing.T) {
			f := newStrictFixture(t, "auto-if-green")
			f.repo.MaxCIRepairRounds = 2
			head := f.commitCandidate("candidate")
			f.seedPR17()
			f.host.pr.ChecksGreen = false
			pendingEffect := ""
			if stage == store.Reviewing {
				pendingEffect = "push:" + head
			}
			base := f.originBase()
			f.seedMergingAdmission(func(task *store.Task) {
				task.Branch, task.PRNumber = strictIssueBranch, 17
				task.ReviewedSHA, task.ReviewedBaseSHA = head, base
				task.ResumeState, task.PendingEffect = stage, pendingEffect
				task.CIRepairRounds = 1
			})
			if err := f.engine.Run(f.ctx, f.claimQueued()); err != nil {
				t.Fatal(err)
			}
			final, err := f.db.Task(f.ctx, f.taskID)
			if err != nil || final.State != store.Reconcile || final.ResumeState != stage ||
				final.CIRepairRounds != 1 || final.PendingEffect != pendingEffect ||
				f.host.merged != 0 || f.leadCalls != 0 {
				t.Fatalf("CI repair crossed the pending effect or merge gate: %+v (%v)", final, err)
			}
		})
	}
}

func TestCIRepairRoutesDetachedReviewerOutcome(t *testing.T) {
	for _, applied := range []bool{false, true} {
		t.Run(fmt.Sprintf("verdict_applied_%t", applied), func(t *testing.T) {
			engine, task, repo, worktrees, wsDir := newReviewerFixture(t)
			repo.MergePolicy, repo.MaxCIRepairRounds = "auto-if-green", 2
			engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
			ctx := t.Context()
			session := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
			run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session)
			binding, err := loadReviewContinuation(run, &task)
			if err != nil {
				t.Fatal(err)
			}
			binding.Result = &reviewerTurnResult{Text: approveVerdictText(), SessionID: "sess-1"}
			if err := saveReviewContinuation(run, binding); err != nil {
				t.Fatal(err)
			}
			task, err = engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(task *store.Task) error {
				task.ReviewedBaseSHA = reviewFrozenBase
				if applied {
					task.ReviewedSHA, task.ReviewReport = reviewCandidateHEAD, approveVerdictText()
					task.ApprovedSHA, task.ReviewRounds = reviewCandidateHEAD, 1
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			host := engine.GitHub.(*fakeReviewGitHub)
			host.pr.ChecksGreen = false
			host.pr.Checks = []merge.CheckEvidence{{Name: "compile", Conclusion: "FAILURE"}}
			engine.DrainMode = func(context.Context) (string, error) { return "stage", nil }
			attached := &fakeDetachable{events: make(chan SessionEvent), sessionID: "sess-1"}
			engine.Detached.Attach = func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error) {
				return attached, nil
			}
			probe := resumeProbe{}
			meta := shim.Meta{ShimID: "s1", Role: roleReview, TaskID: task.ID, Kind: shim.KindDuplex,
				RunID: fmt.Sprint(run.ID), ChildPID: 42, ChildStartTime: "start-42", Dir: t.TempDir()}
			if err := engine.ResumeReviewer(ctx, task, meta, probe.ready); err != nil {
				t.Fatal(err)
			}
			final, err := engine.Store.Task(ctx, task.ID)
			if err != nil || final.State != store.Queued || final.ResumeState != store.Running ||
				final.CIRepairRounds != 1 || final.ReviewRounds != task.ReviewRounds ||
				final.ReviewedSHA != "" || final.ApprovedSHA != "" || final.ReviewedBaseSHA != "" ||
				final.ReviewReport != task.ReviewReport ||
				worktrees.cleanups != 1 || probe.calls != 1 || probe.err != nil {
				t.Fatalf("detached CI outcome did not safely requeue Lead: %+v (err=%v, cleanup=%d)", final, err, worktrees.cleanups)
			}
			if messages, err := engine.Store.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID)); err != nil {
				t.Fatal(err)
			} else if len(messages) != 1 || messages[0].Kind != store.MailboxCIChecksFailed ||
				!strings.Contains(string(messages[0].Payload), "compile (FAILURE)") {
				t.Fatalf("unexpected durable CI mailbox: %+v", messages)
			}
		})
	}
}
