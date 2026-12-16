package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/recovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// partialDeliveryReply is the human's agreement in the partial-delivery
// scenario of TestDeliveryLocalGit.
const partialDeliveryReply = "同意本轮部分交付，真实机构验收留到下一轮"

// deliveryLanes bounds how many TestDeliveryLocalGit scenarios run at once.
// Each scenario is spawn-heavy, so its wall time grows with the number of
// scenarios sharing the machine; a fixed lane count keeps every scenario
// inside its hang-guard budget under the race detector and machine load.
// Eight was chosen from measurements: it keeps a scenario's own execution
// near its solo time (about half the budget with the race detector on a
// loaded machine) while the whole test keeps close to its unrestricted
// duration, both with and without the race detector. It is deliberately
// independent of GOMAXPROCS: the shared budget is wall-clock, not CPU.
const deliveryLanes = 8

type fakePRHost struct {
	branchHead         func(string) string
	onRead             func()
	lifecycleReads     int
	pr                 merge.PullRequest
	prs                map[int]merge.PullRequest
	origin             string
	git                func(dir string, args ...string) string
	published          int
	bodyEdits          int
	merged             int
	loseEdit           bool
	loseMerge          bool
	failChecks         bool
	issueState         string
	issueBody          string
	issueIsPR          bool
	issueClosedByMerge bool
	issueCloseCalls    int
	deletedBranches    []string
	onMerge            func(context.Context)
	onCloseIssue       func(context.Context)
	observedHeadBranch string
}

func (h *fakePRHost) GetIssue(_ context.Context, r config.Repo, _ string) (discovery.Issue, error) {
	state := h.issueState
	if state == "" {
		state = "open"
	}
	return discovery.Issue{Repo: r.Repo, Number: 1, Title: "Update docs", State: state, Body: h.issueBody,
		IsPullRequest: h.issueIsPR}, nil
}

func (h *fakePRHost) CloseIssue(ctx context.Context, _ config.Repo, number int) error {
	h.issueCloseCalls++
	if number != 1 || h.pr.State != "merged" || h.issueState == "closed" {
		return errors.New("unexpected source issue closure")
	}
	if h.onCloseIssue != nil {
		h.onCloseIssue(ctx)
	}
	h.issueState = "closed"
	return nil
}

func (h *fakePRHost) GetPRLifecycle(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	h.lifecycleReads++
	return h.GetPR(ctx, repo, number)
}

func (h *fakePRHost) GetPR(_ context.Context, _ config.Repo, n int) (merge.PullRequest, error) {
	if h.onRead != nil {
		h.onRead()
	}
	actual := h.pr
	if n > 0 && n != h.pr.Number {
		if stored, ok := h.prs[n]; ok {
			actual = stored
		}
	}
	actual.SameRepositoryHead = true
	actual.HeadSHA = h.branchHead(actual.HeadBranch)
	if h.observedHeadBranch != "" {
		actual.HeadBranch = h.observedHeadBranch
	}
	return actual, nil
}

func (h *fakePRHost) FindPR(ctx context.Context, repo config.Repo, _ string) (merge.PullRequest, bool, error) {
	if h.pr.Number == 0 {
		return h.pr, false, nil
	}
	pr, err := h.GetPR(ctx, repo, h.pr.Number)
	return pr, true, err
}

func (h *fakePRHost) CreatePR(ctx context.Context, repo config.Repo, head, title, body string) (merge.PullRequest, error) {
	h.published++
	number := 17 + h.published - 1
	if h.origin != "" && h.git != nil {
		h.pr.BaseSHA = h.git(h.origin, "rev-parse", "refs/heads/"+repo.BaseBranch)
	}
	h.pr.Number, h.pr.HeadBranch, h.pr.BaseBranch = number, head, repo.BaseBranch
	h.pr.URL, h.pr.State, h.pr.ChecksGreen = fmt.Sprintf("https://example.test/pull/%d", number), "open", !h.failChecks
	h.pr.Title, h.pr.Body, h.pr.MergeCommitOID = title, body, ""
	pr, err := h.GetPR(ctx, repo, h.pr.Number)
	if err == nil {
		if h.prs == nil {
			h.prs = make(map[int]merge.PullRequest)
		}
		h.prs[pr.Number] = pr
	}
	return pr, err
}

func (h *fakePRHost) UpdatePRBody(_ context.Context, _ config.Repo, number int, body string) error {
	if number != h.pr.Number {
		return fmt.Errorf("PR body edit targets another PR")
	}
	h.pr.Body = body
	if h.prs != nil {
		h.prs[number] = h.pr
	}
	h.bodyEdits++
	if h.loseEdit {
		h.loseEdit = false
		return errors.New("PR body edit response was lost")
	}
	return nil
}

func (h *fakePRHost) GetBranchSHA(_ context.Context, _ config.Repo, branch string) (string, bool, error) {
	sha := h.branchHead(branch)
	return sha, sha != "", nil
}

func (h *fakePRHost) DeleteBranch(_ context.Context, _ config.Repo, branch string) error {
	h.deletedBranches = append(h.deletedBranches, branch)
	return nil
}

// GetCommit serves exact commit evidence from the wired local origin (if
// any): git rev-list --parents on the exact OID, i.e. the commit's identity
// plus Git's own ordered parent list. Hosts without an origin never hand out
// commit evidence, so a proof gate against them fails closed.
func (h *fakePRHost) GetCommit(_ context.Context, _ config.Repo, oid string) (merge.Commit, error) {
	if h.origin == "" || h.git == nil {
		return merge.Commit{}, fmt.Errorf("fixture host serves no merged-commit evidence")
	}
	fields := strings.Fields(h.git(h.origin, "rev-list", "--parents", "-n", "1", oid))
	return merge.Commit{SHA: fields[0], Parents: fields[1:]}, nil
}

func (h *fakePRHost) MergePR(ctx context.Context, repo config.Repo, n int, sha string) error {
	current, err := h.GetPR(ctx, repo, n)
	if err != nil || current.HeadSHA != sha || current.State != "open" {
		return fmt.Errorf("merge started without the reviewed open PR")
	}
	// Materialize GitHub's merge result on the wired origin: a real
	// two-parent commit with the pre-merge base first, second the PR head.
	if h.origin != "" && h.git != nil {
		base := current.BaseSHA
		tree := h.git(h.origin, "rev-parse", "refs/heads/"+current.BaseBranch+"^{tree}")
		oid := h.git(h.origin, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test",
			"commit-tree", tree, "-p", base, "-p", sha, "-m", fmt.Sprintf("Merge PR #%d", n))
		h.git(h.origin, "update-ref", "refs/heads/"+current.BaseBranch, oid, base)
		h.pr.MergeCommitOID = oid
	}
	h.pr.State = "merged"
	h.merged++
	if h.prs == nil {
		h.prs = make(map[int]merge.PullRequest)
	}
	mergedPR := h.pr
	mergedPR.HeadSHA = current.HeadSHA
	h.prs[n] = mergedPR
	if h.issueClosedByMerge {
		h.issueState = "closed"
	}
	if h.onMerge != nil {
		h.onMerge(ctx)
	}
	if h.loseMerge {
		h.loseMerge = false
		return errors.New("merge response was lost")
	}
	return nil
}

type fakeRole func(context.Context, AgentRequest, Hooks) (Result, error)

func (f fakeRole) Run(ctx context.Context, req AgentRequest, hooks Hooks) (Result, error) {
	return f(ctx, req, hooks)
}

type fixtureLeadDriver struct {
	fake      fakeRole
	sessionID string
	cfg       SessionConfig
	events    chan SessionEvent
	turns     int
}

func (d *fixtureLeadDriver) Start(_ context.Context, cfg SessionConfig) error {
	d.cfg = cfg
	return nil
}

func (d *fixtureLeadDriver) Send(ctx context.Context, prompt string, _ SendMode) error {
	cfg := d.cfg
	cfg.Prompt = prompt
	if d.turns > 0 {
		cfg.Resume, cfg.SessionID = true, d.sessionID
	}
	d.turns++
	d.events <- SessionEvent{Kind: SessionTurnStarted, SessionID: d.sessionID}
	result, err := d.fake.Run(ctx, cfg, Hooks{Session: func(string) error { return nil }})
	d.events <- SessionEvent{Kind: SessionTurnFinished, Text: result.Text, leadSubmission: result.Text, Usage: result.Usage, Err: err, SessionID: d.sessionID}
	return nil
}

func (d *fixtureLeadDriver) SessionID() string           { return d.sessionID }
func (d *fixtureLeadDriver) Events() <-chan SessionEvent { return d.events }
func (d *fixtureLeadDriver) ProcessInfo() (int, string)  { return 0, "" }
func (d *fixtureLeadDriver) Abort(context.Context) error { return nil }
func (d *fixtureLeadDriver) Close() error                { close(d.events); return nil }

func TestDeliveryLocalGit(t *testing.T) {
	// Every scenario drives the real engine against local Git repositories,
	// so a scenario spends most of its wall time in a few hundred short
	// Git process spawns whose cost grows with machine load. The scenarios'
	// fixed context budget below exists only to catch a hang. Run at most
	// deliveryLanes scenarios at once — a fixed size, independent of
	// GOMAXPROCS and of the race detector — so each scenario keeps a
	// predictable share of the machine and its budget keeps guarding
	// against hangs instead of being consumed by contention.
	lane := make(chan struct{}, deliveryLanes)
	for _, scenario := range []struct {
		name, mode        string
		interruptCall     int
		reviewCap         bool
		lostMerge         bool
		asks              bool
		manualRework      bool
		setupRetry        bool
		ciAction          string
		ciLimit           int
		reviewWait        bool
		bodyOnly          bool
		lostBodyEdit      bool
		autoClosed        bool
		sealOnMerge       bool
		wrongMergeHead    bool
		partial           bool
		continueRound     bool
		closeBeforeRound2 bool
	}{
		{name: "manual-approval", mode: "manual"},
		{name: "manual-feedback-resumes-original-pr", mode: "manual", manualRework: true},
		{name: "auto-if-green", mode: "auto-if-green"},
		{name: "merge-already-closed-issue", mode: "auto-if-green", autoClosed: true},
		{name: "merge-finalizes-after-guard-deadline-while-detach-waits", mode: "manual", sealOnMerge: true},
		{name: "guarded-merge-rejects-wrong-head-branch", mode: "manual", wrongMergeHead: true},
		{name: "recover-interrupted-lead", mode: "auto-if-green", interruptCall: 1},
		{name: "recover-interrupted-review-rework", mode: "auto-if-green", interruptCall: 2},
		{name: "human-reply-resumes-lead", mode: "auto-if-green", asks: true},
		{name: "partial-delivery-keeps-source-issue-open", mode: "auto-if-green", partial: true},
		{name: "continue-after-partial-delivery-starts-an-ordinary-round", mode: "auto-if-green", partial: true, continueRound: true},
		{name: "continue-then-closed-source-issue-keeps-the-delivered-record", mode: "auto-if-green", partial: true, continueRound: true, closeBeforeRound2: true},
		{name: "setup-failure-waits-and-retries-before-lead", mode: "auto-if-green", setupRetry: true},
		{name: "review-round-limit", mode: "auto-if-green", reviewCap: true},
		{name: "review-wait-returns-to-lead-before-review", mode: "auto-if-green", reviewWait: true},
		{name: "pr-description-only-rework", mode: "auto-if-green", bodyOnly: true},
		{name: "reconcile-lost-pr-body-edit-response", mode: "auto-if-green", bodyOnly: true, lostBodyEdit: true},
		{name: "failed-ci-reply-resumes-original-lead", mode: "manual", ciAction: "reply"},
		{name: "failed-ci-can-be-cancelled", mode: "manual", ciAction: "cancel"},
		{name: "failed-ci-automatically-repairs", mode: "manual", ciAction: "auto", ciLimit: 2},
		{name: "failed-ci-exhausts-repair-rounds", mode: "manual", ciAction: "cap", ciLimit: 2},
		{name: "failed-ci-external-blocker-needs-input", mode: "manual", ciAction: "external", ciLimit: 2},
		{name: "reconcile-lost-merge-response", mode: "auto-if-green", lostMerge: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			// Each scenario owns its temp root, store, and Git repositories.
			t.Parallel()
			lane <- struct{}{}
			defer func() { <-lane }()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			root := t.TempDir()
			seed := filepath.Join(root, "seed")
			origin := filepath.Join(root, "origin.git")
			git := func(where string, args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(ctx, "git", args...)
				cmd.Dir = where
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v %s", args, err, string(out))
				}
				return strings.TrimSpace(string(out))
			}
			git(root, "init", "-b", "main", seed)
			if err := os.WriteFile(filepath.Join(seed, "readme.txt"), []byte("seed\n"), 0600); err != nil {
				t.Fatal(err)
			}
			git(seed, "add", ".")
			git(seed, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-m", "seed")
			git(root, "clone", "--bare", seed, origin)
			configText := fmt.Sprintf("[url %q]\n\tinsteadOf = https://github.com/testorg/project.git\n", origin)
			if err := os.WriteFile(filepath.Join(root, ".gitconfig"), []byte(configText), 0600); err != nil {
				t.Fatal(err)
			}
			remote := &fakePRHost{pr: merge.PullRequest{BaseSHA: git(origin, "rev-parse", "refs/heads/main")},
				branchHead: func(branch string) string { return git(origin, "rev-parse", "refs/heads/"+branch) },
				origin:     origin, git: git,
				loseMerge: scenario.lostMerge, loseEdit: scenario.lostBodyEdit, failChecks: scenario.ciAction != "",
				issueClosedByMerge: scenario.autoClosed}
			if scenario.partial {
				remote.issueBody = "## Verification\n- Manual: 真实机构验收 | ./verify-real-tenant.sh\n"
			}
			if scenario.ciAction != "" {
				remote.pr.Checks = []merge.CheckEvidence{
					{Name: "build and typecheck", Conclusion: "FAILURE"},
					{Context: "deployment", State: "ERROR"},
					{Name: "packaging\nAuthorization: Bearer local-fixture-secret", Conclusion: "FAILURE"},
				}
			}
			db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			repo := config.Repo{Repo: "testorg/project", BaseBranch: "main", MergePolicy: scenario.mode, MaxReviewRounds: 3, MaxCIRepairRounds: scenario.ciLimit,
				Roles: config.Roles{Lead: config.Role{Backend: "codex"}, Worker: config.Role{Backend: "pi"}, Reviewer: config.Role{Backend: "claude"}}}
			remote.onCloseIssue = func(effectCtx context.Context) {
				tasks, _, err := db.Tasks(effectCtx, store.Filter{Repo: repo.Repo, State: store.Merging})
				if err != nil || len(tasks) != 1 || tasks[0].ReviewedSHA == "" ||
					tasks[0].PendingEffect != "close_issue:"+tasks[0].ReviewedSHA {
					t.Fatalf("PATCH ran without durable issue closure intent: %+v (%v)", tasks, err)
				}
			}
			if scenario.setupRetry {
				marker := filepath.Join(root, "setup-first-attempt")
				repo.WorktreeSetupCmd = fmt.Sprintf("if [ ! -f %q ]; then touch %q; echo fixture-setup-failed >&2; exit 4; fi; echo fixture-setup-retried", marker, marker)
			}
			if scenario.bodyOnly {
				repo.WorktreeSetupCmd = `case "$PWD" in */.reviews/*) mkdir -p node_modules && touch node_modules/fixture-ready;; esac`
			}
			workspace := &Worktrees{Root: filepath.Join(root, "work"), Env: func(config.Repo) []string {
				return append(os.Environ(), "HOME="+root)
			}}
			skills := filepath.Join(root, "skills", "clickvibe-pr-analyze")
			if err := os.MkdirAll(skills, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(skills, "SKILL.md"), []byte("review fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			const leadSession = "8fbce9cb-bff9-4c5e-8aa2-b08809daf18c"
			const leadSession2 = "2c7a4f10-3e8d-4b2a-9c51-6d8e0f1a2b3c"
			var leadCalls, reviews int
			var closingSHA string
			var cleaned int
			var leadDir, round1Dir, round1MergeOID string
			var round2 bool
			var round1PRNumber int
			var round1PRURL string
			var reviewDirs []string
			const deliverySummary = "Lead completed and tested the change"
			description := func() string {
				if scenario.bodyOnly {
					return fmt.Sprintf("## 修改说明\n\n兼容性说明第 %d 版\n\n- 类型检查通过", leadCalls)
				}
				return deliverySummary
			}
			engine := Engine{Store: db, GitHub: remote, Worktrees: workspace, Guard: merge.New(remote),
				SkillsDir: filepath.Dir(skills), LogRoot: filepath.Join(root, "logs"),
				ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
				TaskEnvironment: func(_ context.Context, task store.Task, ws Workspace, ctl *TaskController) (map[string]string, func() error, error) {
					if ws.Dir == "" || ctl == nil {
						return nil, nil, fmt.Errorf("Lead environment received an invalid run")
					}
					return map[string]string{"FIXTURE_LEAD_RUN": "registered", "FIXTURE_TASK_ID": task.ID}, func() error { cleaned++; return nil }, nil
				},
				Agent: fakeRole(func(agentCtx context.Context, req AgentRequest, hooks Hooks) (Result, error) {
					switch req.Role.Backend {
					case "codex":
						leadCalls++
						leadDir = req.WorkDir
						if req.ReadOnly || req.WorkDir == "" || req.Env["FIXTURE_LEAD_RUN"] == "" {
							return Result{}, errors.New("Lead does not have a writable checkout and worker environment")
						}
						freshLead := leadCalls == 1 || (round2 && leadCalls == 7)
						wantSession := leadSession
						if round2 {
							wantSession = leadSession2
						}
						if freshLead && (req.Resume || req.SessionID != "") {
							return Result{}, errors.New("a new Lead incorrectly inherited a session")
						}
						// A setup retry already has a human reply, so it starts with recovery guidance.
						if leadCalls == 1 && !scenario.setupRetry {
							if !strings.Contains(req.Prompt, "cv-worker spawn --label LABEL") ||
								!strings.Contains(req.Prompt, "Issue #1: Update docs") || strings.Contains(req.Prompt, "cv-worker ci-diagnose") {
								return Result{}, errors.New("initial Lead prompt must dispatch the Issue without CI repair instructions")
							}
						} else if freshLead && !strings.Contains(req.Prompt, "cv-worker ci-diagnose --head <candidate-HEAD>") {
							return Result{}, errors.New("recovery or continued delivery omitted the task-local CI diagnostics command")
						}
						if !freshLead && (!req.Resume || req.SessionID != wantSession) {
							return Result{}, fmt.Errorf("Lead did not resume its actual session: %+v", req)
						}
						if err := hooks.Session(wantSession); err != nil {
							return Result{}, err
						}
						if round2 {
							if scenario.closeBeforeRound2 {
								return Result{}, errors.New("Lead must not start when the source Issue is already closed")
							}
							if strings.Contains(req.Prompt, "A partial delivery is in effect") {
								return Result{}, errors.New("continued round prompt claimed a partial delivery is still in effect")
							}
							if !strings.Contains(req.Prompt, `"identifier":"真实机构验收","command":"./verify-real-tenant.sh"`) {
								return Result{}, errors.New("continued round Lead was not asked to verify the previously deferred evidence")
							}
							// The fresh Lead is told what the earlier round delivered
							// and that nothing stays deferred in this one.
							for _, want := range []string{
								"Prior partial-delivery rounds (this is round 2 of Issue #1):",
								fmt.Sprintf("- Round 1: merged PR #%d (%s)", round1PRNumber, round1PRURL),
								"Deferred evidence: 真实机构验收",
								"Remaining acceptance work:",
								"This is an ordinary delivery round of Issue #1:",
								"Every declared CI and Manual evidence is required again in this round (nothing from earlier rounds stays deferred).",
								"This round's PR is an ordinary one whose merge closes Issue #1.",
								"ask the human first via needs_input and record their agreement",
							} {
								if !strings.Contains(req.Prompt, want) {
									return Result{}, fmt.Errorf("continued round Lead prompt lacks %q", want)
								}
							}
							if req.WorkDir == round1Dir || filepath.Base(req.WorkDir) != "issue-1-r2" {
								return Result{}, fmt.Errorf("continued round workspace = %q (round 1 was %q), want leaf issue-1-r2", req.WorkDir, round1Dir)
							}
							if gotBranch := git(req.WorkDir, "rev-parse", "--abbrev-ref", "HEAD"); gotBranch != "clickvibe/issue-1-r2" {
								return Result{}, fmt.Errorf("continued round branch = %q, want clickvibe/issue-1-r2", gotBranch)
							}
							if gotBase := git(req.WorkDir, "rev-parse", "HEAD"); gotBase != round1MergeOID {
								return Result{}, fmt.Errorf("continued round HEAD = %s, want fetched post-round-1 base %s", gotBase, round1MergeOID)
							}
							if err := os.WriteFile(filepath.Join(req.WorkDir, "readme.txt"), []byte("second slice\n"), 0600); err != nil {
								return Result{}, err
							}
							git(req.WorkDir, "add", ".")
							git(req.WorkDir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgsign=false",
								"commit", "-m", "feat: complete remaining slice (closes #1)")
							result, err := json.Marshal(leadResult{Status: "done", Summary: deliverySummary})
							if err != nil {
								return Result{}, err
							}
							return Result{Text: string(result)}, nil
						}
						if scenario.asks && leadCalls == 1 {
							return Result{Text: `{"status":"needs_input","question":"Which outcome is expected?"}`}, nil
						}
						if scenario.asks && !strings.Contains(req.Prompt, "Use the fixed outcome") {
							return Result{}, errors.New("the human answer was not supplied to the resumed Lead")
						}
						if scenario.partial && leadCalls == 1 {
							// Before any decision every declared requirement is verified.
							if !strings.Contains(req.Prompt, `"identifier":"真实机构验收","command":"./verify-real-tenant.sh"`) {
								return Result{}, errors.New("the Lead was not asked to verify the declared manual evidence before any decision")
							}
							return Result{Text: `{"status":"needs_input","question":"真实机构验收需要真实环境，本轮是否按部分交付？"}`}, nil
						}
						if scenario.partial && leadCalls == 2 {
							if !strings.Contains(req.Prompt, partialDeliveryReply) {
								return Result{}, errors.New("the human's agreement was not supplied to the resumed Lead")
							}
							if strings.Contains(req.Prompt, "A partial delivery is in effect") {
								return Result{}, errors.New("the reminder preceded the recorded decision")
							}
							// Only evidence the Issue declares can be deferred.
							return Result{Text: `{"status":"answer","summary":"本轮按部分交付。","delivery_decision":"partial","deferred_evidence":["真实机构 验收"],"continue_work":true}`}, nil
						}
						if scenario.partial && leadCalls == 3 {
							if !strings.Contains(req.Prompt, "deferred_evidence must name evidence the Issue declares (真实机构 验收 is not declared)") {
								return Result{}, errors.New("the undeclared evidence name was not explained to the Lead")
							}
							return Result{Text: `{"status":"answer","summary":"本轮按部分交付。","delivery_decision":"partial","deferred_evidence":["真实机构验收"],"continue_work":true}`}, nil
						}
						// Three refused verdicts in a row pause the task, so this scenario
						// spends its two on the evidence name and on the commit below; a done
						// without the declaration is refused by the controller tests.
						if scenario.partial && leadCalls == 4 &&
							!strings.Contains(req.Prompt, "The human's partial-delivery decision was recorded in turn 3") {
							return Result{}, errors.New("the recorded decision was not confirmed to the Lead")
						}
						if scenario.partial && leadCalls == 5 &&
							!strings.Contains(req.Prompt,
								"commit "+closingSHA+" carries a closing keyword for the source Issue #1, and a partial delivery leaves it open") {
							return Result{}, errors.New("a commit that would close the source Issue was not refused before publishing")
						}
						if scenario.partial && leadCalls >= 4 && !strings.Contains(req.Prompt,
							"A partial delivery is in effect: the human agreed in Lead turn 2.") {
							return Result{}, errors.New("a Lead turn after the recorded decision lost its reminder")
						}
						if scenario.partial && (leadCalls == 4 || leadCalls == 5) {
							// A commit message closes the Issue as surely as the description
							// does, and a published history is never rewritten: the done is
							// refused until the commit refers to the Issue without a closing
							// keyword.
							if err := os.WriteFile(filepath.Join(req.WorkDir, "readme.txt"), []byte("first slice\n"), 0600); err != nil {
								return Result{}, err
							}
							git(req.WorkDir, "add", ".")
							identity := []string{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "-c", "commit.gpgsign=false"}
							if leadCalls == 4 {
								git(req.WorkDir, append(identity, "commit", "-m", "feat: first slice (fixes #1)")...)
								closingSHA = git(req.WorkDir, "log", "-1", "--format=%h")
							} else {
								git(req.WorkDir, append(identity, "commit", "--amend", "-m", "feat: first slice (refs #1)")...)
							}
							result, err := json.Marshal(leadResult{Status: "done", Summary: deliverySummary,
								PartialDelivery: &leadPartialDelivery{Remaining: "- [ ] 真实机构验收"}})
							if err != nil {
								return Result{}, err
							}
							return Result{Text: string(result)}, nil
						}
						path := filepath.Join(req.WorkDir, "readme.txt")
						if scenario.interruptCall > 0 && leadCalls == scenario.interruptCall+1 {
							data, err := os.ReadFile(path)
							if err != nil || string(data) != "retained edit\n" {
								return Result{}, fmt.Errorf("retained interrupted edits missing: %q (%v)", data, err)
							}
						}
						if scenario.interruptCall == leadCalls {
							if err := os.WriteFile(path, []byte("retained edit\n"), 0600); err != nil {
								return Result{}, err
							}
							return Result{}, errors.New("interrupted Lead")
						}
						patch := "draft\n"
						if scenario.ciLimit > 0 && leadCalls > 1 {
							taskID := req.Env["FIXTURE_TASK_ID"]
							current, err := db.Task(agentCtx, taskID)
							if err != nil {
								return Result{}, err
							}
							if current.State != store.Running || current.CIRepairRounds != leadCalls-1 ||
								current.ReviewRounds != 0 || current.ReviewedBaseSHA != "" {
								return Result{}, fmt.Errorf("unexpected task on automatic CI wake: %+v", current)
							}
							if _, err := db.OpenAttention(agentCtx, taskID); !errors.Is(err, store.ErrNotFound) {
								return Result{}, fmt.Errorf("automatic CI wake opened attention: %v", err)
							}
							for _, evidence := range []string{
								"ci_checks_failed", "cv-worker ci-diagnose --head <candidate-HEAD>", "optional log details are unavailable", "needs_input",
								"build and typecheck (FAILURE)", "deployment (ERROR)", "packaging Authorization: Bearer [REDACTED] (FAILURE)", `"pr_number":17`,
								fmt.Sprintf(`"round":%d`, leadCalls-1), `"limit":2`, remote.branchHead(remote.pr.HeadBranch),
							} {
								if !strings.Contains(req.Prompt, evidence) {
									return Result{}, fmt.Errorf("resumed Lead CI wake omitted %q", evidence)
								}
							}
							if strings.Contains(req.Prompt, "local-fixture-secret") {
								return Result{}, errors.New("CI wake exposed a credential")
							}
							patch = fmt.Sprintf("CI repair %d\n", leadCalls-1)
							switch scenario.ciAction {
							case "auto":
								remote.pr.ChecksGreen = true
							case "external":
								if err := os.WriteFile(path, []byte("unpublished edit\n"), 0600); err != nil {
									return Result{}, err
								}
								return Result{Text: `{"status":"needs_input","question":"The deployment check failed because the CI service account token expired and cannot read the staging registry. Rotate the staging registry credential. Authorization: Bearer fixture-lead-token","options":["Reply after rotating the credential"]}`}, nil
							}
						}
						if scenario.ciAction == "reply" && leadCalls == 2 {
							if !strings.Contains(req.Prompt, "Fix the failing check") {
								return Result{}, errors.New("CI repair instructions did not reach the original Lead")
							}
							patch = "CI repaired\n"
							remote.pr.ChecksGreen = true
						}
						if scenario.reviewWait && leadCalls == 2 {
							if !strings.Contains(req.Prompt, `"lead_coordination":true`) {
								return Result{}, errors.New("the reviewer blocker was not delegated to the Lead")
							}
							return Result{Text: `{"status":"answer","summary":"The external test service still needs human intervention."}`}, nil
						}
						if scenario.reviewWait && leadCalls == 3 {
							if !strings.Contains(req.Prompt, "External test service restored") {
								return Result{}, errors.New("review WAIT reply did not reach the Lead")
							}
							return Result{Text: `{"status":"review","summary":"Verified that the external test service recovered"}`}, nil
						}
						if reviews > 0 {
							patch = "fixed\n"
							if !strings.Contains(req.Prompt, "review verdict") {
								return Result{}, errors.New("the review verdict was not supplied to the resumed Lead")
							}
							// The rework Lead starts after the decision was recorded: the
							// verification context of that start no longer asks for the
							// deferred evidence.
							if scenario.partial && strings.Contains(req.Prompt, `"command":"./verify-real-tenant.sh"`) {
								return Result{}, errors.New("a Lead started after the recorded decision still verifies the deferred evidence")
							}
						}
						if scenario.reviewCap {
							patch = fmt.Sprintf("review-attempt-%d\n", leadCalls)
						}
						if scenario.manualRework && reviews == 2 {
							if !strings.Contains(req.Prompt, "Use revised text") {
								return Result{}, errors.New("manual feedback was not supplied as Steering to the resumed Lead")
							}
							patch = "human revised\n"
						}
						verdict := leadResult{Status: "done", Summary: deliverySummary}
						if scenario.bodyOnly {
							verdict.PRBody, patch = description(), "draft\n"
						}
						if scenario.partial {
							verdict.PartialDelivery = &leadPartialDelivery{Remaining: "- [ ] 真实机构验收"}
						}
						result, err := json.Marshal(verdict)
						if err != nil {
							return Result{}, err
						}
						return Result{Text: string(result)}, os.WriteFile(path, []byte(patch), 0600)
					case "claude":
						reviews++
						if req.ReadOnly || req.Resume || len(req.Env) != 0 || req.WorkDir == leadDir {
							return Result{}, errors.New("review must be an independent writable session")
						}
						reviewDirs = append(reviewDirs, req.WorkDir)
						head := git(req.WorkDir, "rev-parse", "HEAD")
						if head != remote.branchHead(remote.pr.HeadBranch) || git(req.WorkDir, "rev-parse", "--abbrev-ref", "HEAD") != "HEAD" {
							return Result{}, errors.New("review worktree does not have the exact detached candidate")
						}
						if err := os.WriteFile(filepath.Join(req.WorkDir, "fixture.tsbuildinfo"), []byte("typecheck cache"), 0600); err != nil {
							return Result{}, err
						}
						if scenario.bodyOnly {
							if _, err := os.Stat(filepath.Join(req.WorkDir, "node_modules", "fixture-ready")); err != nil {
								return Result{}, fmt.Errorf("setup did not run in the detached worktree: %w", err)
							}
						}
						expectedBody := "Closes #1\n\n" + description()
						if scenario.partial && !round2 {
							expectedBody = "Refs #1\n\n" +
								"> **部分交付 / Partial delivery** — 本 PR 合并后不关闭 #1，来源 Issue 保持打开。\n" +
								">\n" +
								"> **剩余验收事项 / Remaining acceptance work**（人已确认本轮不交付）:\n" +
								">\n" +
								"> - [ ] 真实机构验收\n\n" + description()
							if !strings.Contains(req.Prompt, "This PR is a partial delivery the human agreed to") ||
								strings.Contains(req.Prompt, "provide a `manual_evidence` entry") {
								return Result{}, errors.New("the reviewer was not told about the agreed partial delivery and its deferred evidence")
							}
							// The published history is the reworded one.
							history := git(req.WorkDir, "log", "--format=%B", remote.pr.BaseSHA+".."+head)
							if !strings.Contains(history, "first slice (refs #1)") || strings.Contains(strings.ToLower(history), "fixes #1") {
								return Result{}, errors.New("the reviewed candidate does not carry the reworded history:\n" + history)
							}
						}
						if round2 {
							if scenario.closeBeforeRound2 {
								return Result{}, errors.New("reviewer must not run when the source Issue is already closed")
							}
							if strings.Contains(req.Prompt, "This PR is a partial delivery the human agreed to") {
								return Result{}, errors.New("continued round reviewer prompt still claimed a partial delivery")
							}
							if !strings.Contains(req.Prompt, "provide a `manual_evidence` entry") {
								return Result{}, errors.New("continued round reviewer was not asked for the previously deferred manual evidence")
							}
							if want := fmt.Sprintf("This candidate is a continued round (round 2) of the linked Issue: "+
								"earlier rounds merged as partial deliveries (round 1 as PR #%d).", round1PRNumber); !strings.Contains(req.Prompt, want) {
								return Result{}, fmt.Errorf("continued round reviewer was not told it reviews a continued round; want %q", want)
							}
							if !strings.HasPrefix(remote.pr.Body, "Closes #1") {
								return Result{}, fmt.Errorf("continued round PR body did not begin with Closes #1: %q", remote.pr.Body)
							}
						}
						if remote.pr.Body != expectedBody || !strings.Contains(req.Prompt, "PR Title: Update docs\nPR Body:\n"+expectedBody+"\n\nFrozen base SHA:") {
							return Result{}, errors.New("the delivered PR title and body are missing from the frozen review prompt")
						}
						decision := review.ChangesRequired
						if (reviews > 1 || scenario.ciAction == "reply" || scenario.ciAction == "auto") && !scenario.reviewCap {
							decision = review.Approve
						}
						if scenario.reviewWait && reviews == 1 {
							decision = review.Wait
						}
						verdict := map[string]any{"decision": decision, "baseline": head,
							"breakerState": "NORMAL", "scopeAudit": "COMPLETE", "summary": "review verdict",
							"decisionBrief": "Restore the external test service"}
						if round2 {
							verdict["manual_evidence"] = []review.ManualEvidence{{
								Name:         "真实机构验收",
								CandidateSHA: head,
								Command:      "./verify-real-tenant.sh",
								Result:       "pass",
								EvidenceURL:  "https://example.test/runs/round-2",
							}}
						}
						data, err := json.Marshal(verdict)
						return Result{Text: string(data)}, err
					}
					return Result{}, fmt.Errorf("unexpected role %s", req.Role.Backend)
				})}
			engine.NewDriver = func(config.Role) (SessionDriver, error) {
				session := leadSession
				if round2 {
					session = leadSession2
				}
				return &fixtureLeadDriver{fake: engine.Agent.(fakeRole), sessionID: session, events: make(chan SessionEvent, 4)}, nil
			}
			if scenario.ciAction == "external" {
				// Close idle actor sessions once the waiting state is durable.
				engine.DrainMode = func(context.Context) (string, error) { return "task", nil }
			}
			now := time.Now().UTC()
			if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
				t.Fatal(err)
			}
			if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{IssueKey: repo.Repo + "#1", Repo: repo.Repo,
				IssueNumber: 1, Title: "Update docs", State: store.Queued, CreatedAt: now}}, nil); err != nil {
				t.Fatal(err)
			}
			limits := []string{repo.Repo}
			dispatch := func() store.Task {
				t.Helper()
				task, found, err := db.Claim(ctx, 1, limits)
				if err != nil || !found {
					t.Fatalf("claim: %v %v", found, err)
				}
				var replyDone chan error
				if (scenario.asks || scenario.partial) && leadCalls == 0 {
					replyDone = make(chan error, 1)
					watch, stop := db.WatchTask(task.ID)
					go func() {
						defer stop()
						for {
							latest, err := db.Task(ctx, task.ID)
							if err != nil {
								replyDone <- err
								return
							}
							if latest.State == store.NeedsInput {
								break
							}
							select {
							case <-ctx.Done():
								replyDone <- ctx.Err()
								return
							case <-watch:
							}
						}
						err := db.Change(ctx, func(tx *store.Tx) error {
							reply := `{"text":"Use the fixed outcome"}`
							if scenario.partial {
								reply = `{"text":"` + partialDeliveryReply + `"}`
							}
							_, err := hitl.Apply(ctx, tx, task.ID, "reply", "control_api", []byte(reply))
							return err
						})
						if err == nil {
							_, ok, claimErr := db.Claim(ctx, 1, limits)
							err = claimErr
							if err == nil && !ok {
								err = errors.New("human reply did not queue Lead for slot admission")
							}
						}
						replyDone <- err
					}()
				}
				if err := engine.Run(ctx, task); err != nil {
					t.Fatal(err)
				}
				if replyDone != nil {
					if err := <-replyDone; err != nil {
						t.Fatal(err)
					}
				}
				final, err := db.Task(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				return final
			}
			var stopped <-chan struct{}
			final := dispatch()
			if scenario.reviewWait || scenario.lostBodyEdit {
				action, payload := "resume", []byte(nil)
				if scenario.reviewWait {
					attention, err := db.OpenAttention(ctx, final.ID)
					if err != nil || !strings.Contains(attention.Prompt, "Restore the external test service") ||
						final.State != store.NeedsInput || final.ReviewRounds != 0 ||
						leadCalls != 2 || reviews != 1 || remote.merged != 0 {
						t.Fatalf("WAIT did not pause for a human reply: %+v, attention: %+v (%v)", final, attention, err)
					}
					action, payload = "reply", []byte(`{"text":"External test service restored"}`)
				} else if final.State != store.Reconcile || !strings.HasPrefix(final.PendingEffect, "update_pr_body:") ||
					remote.bodyEdits != 1 || reviews != 1 {
					t.Fatalf("lost PR body update was not journaled: %+v (%d edits, %d reviews)", final, remote.bodyEdits, reviews)
				}
				if err := db.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, final.ID, action, "control_api", payload)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				final = dispatch()
			}
			if scenario.ciLimit > 0 {
				turns, err := db.ActorTurns(ctx, final.ID, store.LeadActorID(final.ID))
				if err != nil || len(turns) != leadCalls || len(turns) < 2 || turns[1].TriggerKind != "ci_repair" {
					t.Fatalf("CI repair did not consume a Lead mailbox turn: %+v (%v)", turns, err)
				}
				attention, err := db.OpenAttention(ctx, final.ID)
				switch scenario.ciAction {
				case "auto":
					if final.State != store.ReadyToMerge || final.CIRepairRounds != 0 || final.ReviewRounds != 1 ||
						leadCalls != 2 || reviews != 1 || remote.published != 1 || attention.Kind != store.ReadyToMerge || err != nil {
						t.Fatalf("automatic repair did not reach approval: %+v, attention=%+v (%v), Lead=%d, reviews=%d", final, attention, err, leadCalls, reviews)
					}
					return
				case "cap", "external":
					if final.State != store.NeedsInput || final.ResumeState != store.Running || final.ReviewRounds != 0 ||
						reviews != 0 || remote.published != 1 || remote.merged != 0 || err != nil || attention.Kind != store.NeedsInput {
						t.Fatalf("CI failure did not pause safely: %+v, attention=%+v (%v)", final, attention, err)
					}
				}
				if scenario.ciAction == "cap" {
					if final.CIRepairRounds != 2 || leadCalls != 3 ||
						!strings.Contains(attention.Prompt, "build and typecheck (FAILURE)") ||
						!strings.Contains(attention.Prompt, "deployment (ERROR)") || strings.Contains(attention.Prompt, "local-fixture-secret") {
						t.Fatalf("unexpected CI exhaustion: %+v, attention=%+v, Lead=%d", final, attention, leadCalls)
					}
				} else if final.CIRepairRounds != 1 || leadCalls != 2 ||
					!strings.Contains(attention.Prompt, "Rotate the staging registry credential") ||
					!strings.Contains(attention.Prompt, "token expired") || strings.Contains(attention.Prompt, "fixture-lead-token") ||
					git(origin, "show", final.Branch+":readme.txt") != "draft" {
					t.Fatalf("external CI blocker lost the actionable Lead verdict or pushed edits: %+v, attention=%+v", final, attention)
				}
				return
			}
			if scenario.ciAction != "" {
				attention, err := db.OpenAttention(ctx, final.ID)
				slots, slotsErr := db.ActiveCount(ctx)
				if final.State != store.NeedsInput || final.ResumeState != store.Running || final.PRNumber == 0 || final.CIRepairRounds != 0 || leadCalls != 1 ||
					err != nil || !strings.Contains(attention.Prompt, "build and typecheck (FAILURE)") || slotsErr != nil || slots != 0 || reviews != 0 {
					t.Fatalf("failed CI did not pause before review: task=%+v, attention=%+v, slots=%d", final, attention, slots)
				}
				var resolved store.Task
				if err := db.Change(ctx, func(tx *store.Tx) error {
					var err error
					resolved, err = hitl.Apply(ctx, tx, final.ID, scenario.ciAction, "control_api", []byte(`{"text":"Fix the failing check"}`))
					return err
				}); err != nil {
					t.Fatal(err)
				}
				open, err := db.OpenAttention(ctx, final.ID)
				if scenario.ciAction == "cancel" {
					if resolved.State != store.Cancelled || remote.merged != 0 || !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("failed CI was not safely cancelled: %+v (%v)", resolved, err)
					}
					return
				}
				if err != nil || open.ID != attention.ID {
					t.Fatalf("CI dialogue lost its attention: %+v (%v)", open, err)
				}
				repaired := dispatch()
				if repaired.State != store.ReadyToMerge || repaired.PRNumber != final.PRNumber || remote.published != 1 ||
					reviews != 1 || leadCalls != 2 || git(origin, "show", repaired.Branch+":readme.txt") != "CI repaired" {
					t.Fatalf("CI repair did not review the original PR: %+v", repaired)
				}
				return
			}
			if scenario.setupRetry {
				if final.State != store.NeedsInput || final.SetupComplete || leadCalls != 0 {
					t.Fatalf("setup failure did not hold the Lead: %+v, Lead calls=%d", final, leadCalls)
				}
				runs, err := db.Runs(ctx, final.ID, false)
				if err != nil || len(runs) != 1 || runs[0].Label != "worktree setup" || runs[0].Status != "failed" {
					t.Fatalf("setup failure was not recorded: %+v %v", runs, err)
				}
				log, err := os.ReadFile(runs[0].LogPath)
				if err != nil || !strings.Contains(string(log), "fixture-setup-failed") {
					t.Fatalf("setup stderr was not archived: %q (%v)", log, err)
				}
				if err := db.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, final.ID, "reply", "control_api", []byte(`{"text":"retry setup"}`))
					return err
				}); err != nil {
					t.Fatal(err)
				}
				final = dispatch()
				if !final.SetupComplete {
					t.Fatal("setup success was not persisted")
				}
			}
			if scenario.reviewCap {
				slots, err := db.ActiveCount(ctx)
				attention, attentionErr := db.OpenAttention(ctx, final.ID)
				if err != nil || attentionErr != nil || final.State != store.NeedsInput || final.ReviewRounds != 3 ||
					attention.Kind != store.NeedsInput || slots != 0 || remote.published != 1 || remote.merged != 0 {
					t.Fatalf("exhausted review did not release the worker and request input: task=%+v, attention=%+v, slots=%d", final, attention, slots)
				}
				return
			}
			if scenario.interruptCall > 0 || scenario.lostMerge {
				if scenario.lostMerge {
					if final.State != store.Reconcile || !strings.HasPrefix(final.PendingEffect, "merge:") || remote.merged != 1 {
						t.Fatalf("lost merge response was not journaled: %+v actual merges=%d", final, remote.merged)
					}
				} else if final.State != store.Reconcile || remote.published != scenario.interruptCall-1 || final.PendingEffect != "" {
					t.Fatalf("interrupted local edit changed the remote: state=%s PRs=%d", final.State, remote.published)
				}
				if err := db.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, final.ID, "resume", "control_api", nil)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				final = dispatch()
			}
			if scenario.mode == "manual" {
				if final.State != store.ReadyToMerge || remote.merged != 0 {
					t.Fatalf("manual mode did not stop at approval: state %s, merges %d (%s)", final.State, remote.merged, final.ReconcileReason)
				}
				slots, err := db.ActiveCount(ctx)
				if err != nil || slots != 0 {
					t.Fatalf("manual approval was holding a worker: %d %v", slots, err)
				}
				if scenario.manualRework {
					oldPR, oldReview := final.PRNumber, final.ReviewedSHA
					if err := db.Change(ctx, func(tx *store.Tx) error {
						_, err := hitl.Apply(ctx, tx, final.ID, "reply", "control_api", []byte(`{"text":"Use revised text"}`))
						return err
					}); err != nil {
						t.Fatal(err)
					}
					final = dispatch()
					if final.State != store.ReadyToMerge || final.PRNumber != oldPR || final.ReviewedSHA == oldReview || remote.merged != 0 {
						t.Fatalf("manual rework did not re-review the original PR: %+v", final)
					}
				}
				if err := db.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, final.ID, "approve_merge", "control_api", nil)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if scenario.sealOnMerge {
					engine.Detached = &DetachedSessions{}
					engine.CIWaitLimit = 2 * time.Second
					remote.onMerge = func(guardCtx context.Context) {
						stopped = engine.StopEffects()
						select {
						case <-stopped:
							t.Fatal("detach did not wait for the admitted merge effect")
						default:
						}
						// Simulate a confirmed merge response arriving as the
						// guard expires. Closure must use the admitted context.
						<-guardCtx.Done()
						if !errors.Is(guardCtx.Err(), context.DeadlineExceeded) {
							t.Fatalf("merge guard ended without reaching its deadline: %v", guardCtx.Err())
						}
					}
				}
				if scenario.wrongMergeHead {
					remote.observedHeadBranch = "another-branch"
				}
				final = dispatch()
			}
			if scenario.wrongMergeHead {
				if final.State != store.Reconcile || final.PendingEffect != "merge:"+final.ReviewedSHA ||
					!strings.Contains(final.ReconcileReason, "reviewed PR was merged") ||
					remote.merged != 1 || remote.issueCloseCalls != 0 {
					t.Fatalf("wrong merged PR finalized the issue: task=%+v, merges=%d, close calls=%d",
						final, remote.merged, remote.issueCloseCalls)
				}
				return
			}
			wantRounds, wantText := 2, "fixed"
			if scenario.reviewWait {
				wantRounds, wantText = 1, "draft"
				if leadCalls != 3 || reviews != 2 {
					t.Fatalf("WAIT did not route through the Lead before the second review: %d Lead calls, %d reviews", leadCalls, reviews)
				}
			}
			if scenario.bodyOnly {
				wantText = "draft"
				if remote.bodyEdits != 1 || leadCalls != 2 {
					t.Fatalf("body-only rework modified another PR or repeated the update: %d edits, %d Lead calls", remote.bodyEdits, leadCalls)
				}
			}
			if scenario.manualRework {
				wantRounds, wantText = 3, "human revised"
			}
			if final.State != store.Merged || final.PendingEffect != "" || remote.published != 1 || remote.merged != 1 || final.ReviewRounds != wantRounds {
				t.Fatalf("final=%+v PRs=%d merges=%d", final, remote.published, remote.merged)
			}
			wantCloses, wantIssueState := 1, "closed"
			if scenario.autoClosed {
				wantCloses = 0
			}
			if scenario.partial {
				// The human agreed that this round leaves the Issue open: the
				// merge neither read nor wrote it, and the record survives.
				// The fixture leaves an Issue nobody touched unstated; it reads
				// as open.
				wantCloses, wantIssueState = 0, ""
				record := final.PartialDelivery
				// The record names the turn that carried the human's reply (the
				// second), not the turn that wrote the decision down (the third).
				if record == nil || strings.Join(record.Deferred, "|") != "真实机构验收" ||
					record.Remaining != "- [ ] 真实机构验收" || record.TurnID != 2 || leadCalls != 6 || reviews != 2 {
					t.Fatalf("merged task lost the partial-delivery record: %+v (Lead calls %d, reviews %d)", record, leadCalls, reviews)
				}
			}
			if remote.issueCloseCalls != wantCloses || remote.issueState != wantIssueState {
				t.Fatalf("source issue state=%s, close calls=%d, want %s with %d calls", remote.issueState, remote.issueCloseCalls, wantIssueState, wantCloses)
			}
			if scenario.continueRound {
				round1 := final
				round1Dir = leadDir
				round1PR := remote.prs[round1.PRNumber]
				round1PRNumber, round1PRURL = round1.PRNumber, round1.PRURL
				round1MergeOID = round1PR.MergeCommitOID
				if round1.PRNumber != 17 || round1.Branch != "clickvibe/issue-1" ||
					filepath.Base(round1Dir) != "issue-1" || round1MergeOID == "" ||
					round1PR.State != "merged" || !strings.HasPrefix(round1PR.Body, "Refs #1") {
					t.Fatalf("unexpected round 1 delivery snapshot: task=%+v dir=%q pr=%+v", round1, round1Dir, round1PR)
				}
				var continued store.Task
				if err := db.Change(ctx, func(tx *store.Tx) error {
					var err error
					continued, err = hitl.Apply(ctx, tx, round1.ID, "continue", hitl.ChannelControlAPI, nil)
					return err
				}); err != nil {
					t.Fatalf("continue action: %v", err)
				}
				reloaded, err := db.Task(ctx, round1.ID)
				if err != nil {
					t.Fatal(err)
				}
				wantHistory := []store.TaskDeliveryRound{{
					Round:     1,
					PRNumber:  round1.PRNumber,
					PRURL:     round1.PRURL,
					Remaining: "- [ ] 真实机构验收",
					Deferred:  []string{"真实机构验收"},
					MergedAt:  round1.UpdatedAt,
				}}
				if continued.State != store.Queued || reloaded.State != store.Queued ||
					reloaded.PRNumber != 0 || reloaded.PRURL != "" || reloaded.Branch != "" ||
					reloaded.PartialDelivery != nil || reloaded.Revision != round1.Revision+1 ||
					len(reloaded.DeliveryHistory) != 1 || reloaded.DeliveryHistory[0].MergedAt.IsZero() ||
					!reflect.DeepEqual(reloaded.DeliveryHistory, wantHistory) {
					t.Fatalf("task after continue = %+v (returned %+v), want queued round 2 with history %+v and revision %d",
						reloaded, continued, wantHistory, round1.Revision+1)
				}
				leadActor, err := db.Actor(ctx, round1.ID, store.LeadActorID(round1.ID))
				if err != nil || leadActor.State != store.ActorIdle || leadActor.SessionID != "" || leadActor.WorktreePath != "" {
					t.Fatalf("Lead actor after continue = %+v (%v), want blank idle actor", leadActor, err)
				}
				round2 = true
				if scenario.closeBeforeRound2 {
					remote.issueState = "closed"
					final = dispatch()
					if final.State != store.Cancelled || final.PartialDelivery != nil ||
						final.PendingEffect != "" || final.ReconcileReason != "" || final.ReconcileAction != "" ||
						final.PRNumber != 0 || final.PRURL != "" || final.Branch != "" ||
						!reflect.DeepEqual(final.DeliveryHistory, wantHistory) {
						t.Fatalf("cancelled continued round damaged records: %+v, want history %+v", final, wantHistory)
					}
					if leadCalls != 6 || reviews != 2 || remote.published != 1 || remote.merged != 1 ||
						remote.issueCloseCalls != 0 || remote.issueState != "closed" || cleaned != 2 {
						t.Fatalf("closed source issue triggered round 2 work: lead=%d reviews=%d published=%d merged=%d closes=%d state=%q cleaned=%d",
							leadCalls, reviews, remote.published, remote.merged, remote.issueCloseCalls, remote.issueState, cleaned)
					}
					if gotPR17 := remote.prs[17]; !reflect.DeepEqual(gotPR17, round1PR) {
						t.Fatalf("round 1 PR changed after round 2 cancel: got=%+v want=%+v", gotPR17, round1PR)
					}
					if gotMain := git(origin, "rev-parse", "refs/heads/main"); gotMain != round1MergeOID {
						t.Fatalf("origin main moved after round 2 cancel: %s want %s", gotMain, round1MergeOID)
					}
					if gotRef := git(origin, "for-each-ref", "--format=%(refname)", "refs/heads/clickvibe/issue-1-r2"); gotRef != "" {
						t.Fatalf("round 2 branch was pushed for closed source issue: %q", gotRef)
					}
					if _, err := os.Stat(filepath.Join(filepath.Dir(round1Dir), "issue-1-r2")); !os.IsNotExist(err) {
						t.Fatalf("round 2 worktree existed after closed-issue cancel: %v", err)
					}
					replayErr := db.Change(ctx, func(tx *store.Tx) error {
						_, err := hitl.Apply(ctx, tx, final.ID, "continue", hitl.ChannelControlAPI, nil)
						return err
					})
					var unavailable *store.ContinueUnavailableError
					if !errors.As(replayErr, &unavailable) || unavailable.State != store.Cancelled {
						t.Fatalf("continue on cancelled continued round = %v, want *store.ContinueUnavailableError(cancelled)", replayErr)
					}
					return
				}
				final = dispatch()
				if final.State != store.Merged || final.PendingEffect != "" || final.PartialDelivery != nil ||
					final.ExternalMerge != nil || final.ReviewRounds != 1 ||
					final.PRNumber == 0 || final.PRNumber == round1.PRNumber || final.PRNumber != 18 ||
					final.PRURL != "https://example.test/pull/18" || final.Branch != "clickvibe/issue-1-r2" ||
					!reflect.DeepEqual(final.DeliveryHistory, wantHistory) {
					t.Fatalf("round 2 merged task mismatch: %+v (round 1 PR #%d, want history %+v)", final, round1.PRNumber, wantHistory)
				}
				if leadDir == round1Dir || filepath.Base(leadDir) != "issue-1-r2" {
					t.Fatalf("round 2 worktree = %q (round 1 was %q), want distinct leaf issue-1-r2", leadDir, round1Dir)
				}
				if gotBranch := git(round1Dir, "rev-parse", "--abbrev-ref", "HEAD"); gotBranch != "clickvibe/issue-1" {
					t.Fatalf("round 1 worktree branch was reused or mutated: %q", gotBranch)
				}
				if gotHead := git(round1Dir, "rev-parse", "HEAD"); gotHead != round1PR.HeadSHA {
					t.Fatalf("round 1 worktree HEAD moved: %s want %s", gotHead, round1PR.HeadSHA)
				}
				if remote.published != 2 || remote.merged != 2 || remote.issueCloseCalls != 1 || remote.issueState != "closed" {
					t.Fatalf("round 2 remote counts: published=%d merged=%d closes=%d state=%q",
						remote.published, remote.merged, remote.issueCloseCalls, remote.issueState)
				}
				pr18 := remote.prs[final.PRNumber]
				if pr18.State != "merged" || pr18.HeadBranch != "clickvibe/issue-1-r2" || !strings.HasPrefix(pr18.Body, "Closes #1") {
					t.Fatalf("round 2 PR mismatch: %+v", pr18)
				}
				if gotPR17 := remote.prs[round1.PRNumber]; !reflect.DeepEqual(gotPR17, round1PR) {
					t.Fatalf("round 1 PR was modified during round 2: got=%+v want=%+v", gotPR17, round1PR)
				}
				replayErr := db.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, final.ID, "continue", hitl.ChannelControlAPI, nil)
					return err
				})
				var unavailable *store.ContinueUnavailableError
				if !errors.As(replayErr, &unavailable) || unavailable.State != store.Merged {
					t.Fatalf("replay continue on finished round 2 = %v, want *store.ContinueUnavailableError(merged)", replayErr)
				}
				if cleaned != 3 || leadCalls != 7 || reviews != 3 {
					t.Fatalf("round 2 counts: cleaned=%d leadCalls=%d reviews=%d, want 3/7/3", cleaned, leadCalls, reviews)
				}
				for _, dir := range reviewDirs {
					if _, err := os.Stat(dir); !os.IsNotExist(err) {
						t.Fatalf("review worktree was not removed: %s (%v)", dir, err)
					}
				}
				if git(leadDir, "status", "--porcelain") != "" || strings.Contains(git(leadDir, "worktree", "list", "--porcelain"), "/.reviews/") {
					t.Fatal("review artifacts polluted the round 2 Lead workspace or remained registered in Git")
				}
				runs, err := db.Runs(ctx, final.ID, false)
				if err != nil {
					t.Fatal(err)
				}
				var latestLead int64
				var sawRound1Session, sawRound2Session bool
				for _, run := range runs {
					switch run.Role {
					case "lead":
						if run.Label == "worktree setup" {
							continue
						}
						latestLead = run.ID
						switch run.SessionID {
						case leadSession:
							if sawRound2Session {
								t.Fatalf("round 2 reused round 1 Lead session: %+v", run)
							}
							sawRound1Session = true
						case leadSession2:
							sawRound2Session = true
						default:
							t.Fatalf("Lead run recorded unexpected session: %+v", run)
						}
					case "reviewer", "merge":
						if run.ParentRunID == nil || *run.ParentRunID != latestLead {
							t.Fatalf("wrong run parent: %+v, Lead %d", run, latestLead)
						}
					}
				}
				if !sawRound1Session || !sawRound2Session {
					t.Fatalf("expected distinct Lead sessions across rounds: round1=%v round2=%v", sawRound1Session, sawRound2Session)
				}
				if contents := git(origin, "show", "refs/heads/"+final.Branch+":readme.txt"); contents != "second slice" {
					t.Fatalf("round 2 branch does not contain round 2 change: %q", contents)
				}
				if contents := git(origin, "show", "refs/heads/"+round1.Branch+":readme.txt"); contents != "fixed" {
					t.Fatalf("round 1 branch was modified: %q", contents)
				}
				return
			}
			if scenario.sealOnMerge {
				select {
				case <-stopped:
				default:
					t.Fatal("detach barrier did not settle after merge finalization")
				}
			}
			wantCleaned := leadCalls
			if scenario.asks {
				wantCleaned--
			}
			if scenario.partial {
				// The reply resumes the same controller and the rejections
				// only nudge its session: one endpoint for the six turns up
				// to the first accepted done, one for the review feedback.
				wantCleaned = 2
			}
			if cleaned != wantCleaned {
				t.Fatalf("task endpoints cleaned %d times, want %d", cleaned, wantCleaned)
			}
			for _, dir := range reviewDirs {
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatalf("review worktree was not removed: %s (%v)", dir, err)
				}
			}
			if git(leadDir, "status", "--porcelain") != "" || strings.Contains(git(leadDir, "worktree", "list", "--porcelain"), "/.reviews/") {
				t.Fatal("review artifacts polluted the Lead workspace or remained registered in Git")
			}
			runs, err := db.Runs(ctx, final.ID, false)
			if err != nil {
				t.Fatal(err)
			}
			var latestLead int64
			for _, run := range runs {
				switch run.Role {
				case "lead":
					if run.Label == "worktree setup" {
						continue
					}
					latestLead = run.ID
					if run.SessionID != leadSession {
						t.Fatalf("Lead run did not record actual session: %+v", run)
					}
				case "reviewer", "merge":
					if run.ParentRunID == nil || *run.ParentRunID != latestLead {
						t.Fatalf("wrong run parent: %+v, Lead %d", run, latestLead)
					}
				}
			}
			if contents := git(origin, "show", "refs/heads/"+final.Branch+":readme.txt"); contents != wantText {
				t.Fatalf("reviewed branch does not contain the Lead's integrated repair: %q", contents)
			}
		})
	}
}

type finalizationHost struct {
	GitHub
	getPR        func(context.Context, config.Repo, int) (merge.PullRequest, error)
	getLifecycle func(context.Context, config.Repo, int) (merge.PullRequest, error)
	getCommit    func(context.Context, config.Repo, string) (merge.Commit, error)
	getIssue     func(context.Context, config.Repo, string) (discovery.Issue, error)
	closeIssue   func(context.Context, config.Repo, int) error
}

func (h finalizationHost) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return h.getPR(ctx, repo, number)
}

// GetPRLifecycle forwards the narrow merging-phase read-back; hosts that do
// not distinguish it fall back to the full snapshot so existing call traces
// keep counting one PR read.
func (h finalizationHost) GetPRLifecycle(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	if h.getLifecycle != nil {
		return h.getLifecycle(ctx, repo, number)
	}
	return h.getPR(ctx, repo, number)
}

func (h finalizationHost) GetCommit(ctx context.Context, repo config.Repo, oid string) (merge.Commit, error) {
	return h.getCommit(ctx, repo, oid)
}

func (h finalizationHost) GetIssue(ctx context.Context, repo config.Repo, key string) (discovery.Issue, error) {
	return h.getIssue(ctx, repo, key)
}

func (h finalizationHost) CloseIssue(ctx context.Context, repo config.Repo, number int) error {
	return h.closeIssue(ctx, repo, number)
}

func (h finalizationHost) DeleteBranch(context.Context, config.Repo, string) error { return nil }

// TestMergedTaskTerminalEntriesArePhaseGated pins the explicit phase
// boundary between the two terminal entries: finalizeMergedTask is the
// Running-only Lead/delivery-settle entry and refuses a merging-phase row,
// while finalizeMerge is the reviewed merge-delivery entry and refuses
// anything below the merging phase — neither entry may bypass the other's
// gates, and a refusal never disturbs the stored row.
func TestMergedTaskTerminalEntriesArePhaseGated(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := config.Repo{Repo: "testorg/project", BaseBranch: "main"}
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{IssueKey: repo.Repo + "#4",
		Repo: repo.Repo, IssueNumber: 4, Title: "Source issue", State: store.Merging, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	seeded, _, err := db.Tasks(ctx, store.Filter{Repo: repo.Repo, State: store.Merging})
	if err != nil || len(seeded) != 1 {
		t.Fatalf("seeded merging task: %v (%d)", err, len(seeded))
	}
	const head = "cafebabecafebabecafebabecafebabecafebabe"
	pr := merge.PullRequest{Number: 17, URL: "https://example.test/pull/17", State: "merged",
		HeadSHA: head, HeadBranch: "cv/issue-4", BaseBranch: repo.BaseBranch}
	engine := &Engine{Store: db}

	// The Running-only Lead entry refuses the merging-phase row untouched.
	merging := seeded[0]
	merging.PRNumber, merging.Branch, merging.ReviewedSHA = 17, "cv/issue-4", head
	if err := engine.finalizeMergedTask(ctx, &merging, pr); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("finalizeMergedTask accepted a merging-phase task: %v", err)
	}
	if got, err := db.Task(ctx, seeded[0].ID); err != nil || got.State != store.Merging || got.PendingEffect != "" {
		t.Fatalf("the refused entry must not disturb the row: %+v (%v)", got, err)
	}

	// The reviewed finalization refuses a row below the merging phase.
	running := seeded[0]
	running.State = store.Running
	running.PRNumber, running.Branch, running.ReviewedSHA = 17, "cv/issue-4", head
	if err := engine.finalizeMerge(ctx, &running, repo, pr); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("finalizeMerge accepted a running-phase task: %v", err)
	}
	if got, err := db.Task(ctx, seeded[0].ID); err != nil || got.State != store.Merging {
		t.Fatalf("the refused finalization must not disturb the row: %+v (%v)", got, err)
	}
}

func TestMergeFinalizationRecovery(t *testing.T) {
	const head = "cafebabecafebabecafebabecafebabecafebabe"
	const frozenBase = "beefbac0beefbac0beefbac0beefbac0beefbac0"
	const mergeOID = "d1ce5edcd1ce5edcd1ce5edcd1ce5edcd1ce5edc"
	const mergeIntent = "merge:" + head
	const verifyIntent = "verify_merge:" + head
	const closeIntent = "close_issue:" + head
	const inspect = "inspect source issue before closure"
	const readBack = "read back source issue after closure"
	safeError := errors.New("fixture GitHub error: credential [REDACTED]")
	for _, tc := range []struct {
		name                                    string
		changePR                                func(*merge.PullRequest)
		changeCommit                            func(*merge.Commit)
		changeIssue                             func(*discovery.Issue)
		commitErr                               error
		firstReadErr, patchErr, readBackErr     error
		patchLeavesOpen                         bool
		changeTaskOnRead                        int
		resume                                  bool
		prMovesOnResume                         bool
		action                                  string
		pending                                 string
		wantCalls, wantResumeCalls, wantFailure string
	}{
		{name: "legacy merge closes open issue", wantCalls: "pr commit issue patch read-back"},
		{name: "legacy merge finds closed issue", changeIssue: func(issue *discovery.Issue) { issue.State = "closed" }, wantCalls: "pr commit issue"},
		{name: "wrong PR number", changePR: func(pr *merge.PullRequest) { pr.Number++ }, wantCalls: "pr", wantFailure: "identity does not match the task branch"},
		{name: "invalid PR number", changePR: func(pr *merge.PullRequest) { pr.Number = 0 }, wantCalls: "pr", wantFailure: "identity does not match the task branch"},
		{name: "wrong PR SHA", changePR: func(pr *merge.PullRequest) { pr.HeadSHA = "other" }, wantCalls: "pr", wantFailure: "reviewed PR was merged"},
		{name: "wrong PR head branch", changePR: func(pr *merge.PullRequest) { pr.HeadBranch = "other" }, wantCalls: "pr", wantFailure: "identity does not match the task branch"},
		{name: "wrong PR base branch", changePR: func(pr *merge.PullRequest) { pr.BaseBranch = "other" }, wantCalls: "pr", wantFailure: "identity does not match the task branch"},
		{name: "closed unmerged PR", changePR: func(pr *merge.PullRequest) { pr.State = "closed" }, wantCalls: "pr", wantFailure: "closed and unmerged. Reopen the same PR on GitHub before requesting recovery"},
		{name: "missing merged commit oid", changePR: func(pr *merge.PullRequest) { pr.MergeCommitOID = "" }, wantCalls: "pr", wantFailure: "did not report a valid merged commit"},
		{name: "merged commit evidence unavailable", commitErr: safeError, wantCalls: "pr commit", wantFailure: "read the reported merged commit: " + safeError.Error()},
		{name: "different commit identity", changeCommit: func(commit *merge.Commit) { commit.SHA = "0000000000000000000000000000000000000000" }, wantCalls: "pr commit", wantFailure: "does not match the PR's reported merged commit"},
		{name: "squash post-merge shape", changeCommit: func(commit *merge.Commit) { commit.Parents = commit.Parents[:1] }, wantCalls: "pr commit", wantFailure: "unsupported post-merge shape"},
		{name: "octopus post-merge shape", changeCommit: func(commit *merge.Commit) { commit.Parents = append(commit.Parents, "third") }, wantCalls: "pr commit", wantFailure: "unsupported post-merge shape"},
		{name: "parent order swapped", changeCommit: func(commit *merge.Commit) {
			commit.Parents[0], commit.Parents[1] = commit.Parents[1], commit.Parents[0]
		},
			wantCalls: "pr commit", wantFailure: "do not match the frozen reviewed base and head in order"},
		{name: "unproven merge resumes after evidence returns", commitErr: safeError, resume: true,
			wantCalls: "pr commit", wantResumeCalls: "pr commit issue patch read-back", wantFailure: "read the reported merged commit: " + safeError.Error()},
		{name: "wrong issue repo", changeIssue: func(issue *discovery.Issue) { issue.Repo = "other/project" }, wantCalls: "pr commit issue", wantFailure: inspect + ": GitHub returned a different source issue"},
		{name: "wrong issue number", changeIssue: func(issue *discovery.Issue) { issue.Number++ }, wantCalls: "pr commit issue", wantFailure: inspect + ": GitHub returned a different source issue"},
		{name: "issue is a PR", changeIssue: func(issue *discovery.Issue) { issue.IsPullRequest = true }, wantCalls: "pr commit issue", wantFailure: inspect + ": GitHub returned a different source issue"},
		{name: "unknown issue state", changeIssue: func(issue *discovery.Issue) { issue.State = "unknown" }, wantCalls: "pr commit issue", wantFailure: inspect + ": GitHub returned an unknown issue state"},
		{name: "initial read failure", firstReadErr: safeError, resume: true, wantCalls: "pr commit issue", wantResumeCalls: "pr commit issue patch read-back", wantFailure: inspect + ": " + safeError.Error()},
		{name: "initial read failure and closure phase conflict", firstReadErr: safeError, changeTaskOnRead: 1, wantCalls: "pr commit issue", wantFailure: "record source issue closure phase"},
		{name: "open issue and closure intent conflict", changeTaskOnRead: 1, wantCalls: "pr commit issue", wantFailure: "record source issue closure intent"},
		{name: "closed issue and finalization conflict", changeIssue: func(issue *discovery.Issue) { issue.State = "closed" }, changeTaskOnRead: 1, wantCalls: "pr commit issue", wantFailure: "record merge and source issue closure"},
		{name: "read-back and finalization conflict", changeTaskOnRead: 2, wantCalls: "pr commit issue patch read-back", wantFailure: "record merge and source issue closure"},
		{name: "lost PATCH response resumes closed", patchErr: safeError, resume: true, wantCalls: "pr commit issue patch", wantResumeCalls: "pr commit issue", wantFailure: "close source issue after PR merge: " + safeError.Error()},
		{name: "failed PATCH resumes open", patchErr: safeError, patchLeavesOpen: true, resume: true, wantCalls: "pr commit issue patch", wantResumeCalls: "pr commit issue patch read-back", wantFailure: "close source issue after PR merge: " + safeError.Error()},
		{name: "read-back failure", readBackErr: safeError, resume: true, wantCalls: "pr commit issue patch read-back", wantResumeCalls: "pr commit issue", wantFailure: readBack + ": " + safeError.Error()},
		{name: "read-back still open", patchLeavesOpen: true, wantCalls: "pr commit issue patch read-back", wantFailure: readBack + ": GitHub did not confirm it closed"},
		{name: "resume rechecks merged PR", patchErr: safeError, resume: true, prMovesOnResume: true, wantCalls: "pr commit issue patch", wantResumeCalls: "pr", wantFailure: "close source issue after PR merge: " + safeError.Error()},
		{name: "close recovery requires resume", pending: closeIntent, action: "resolve_unmerged", wantFailure: "legacy merge authorization cannot recover this delivery operation"},
		{name: "close recovery rejects different recorded SHA", pending: "close_issue:other", wantFailure: store.ErrConflict.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			repo := config.Repo{Repo: "testorg/project", BaseBranch: "main"}
			now := time.Now().UTC()
			if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
				t.Fatal(err)
			}
			if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{IssueKey: repo.Repo + "#9",
				Repo: repo.Repo, IssueNumber: 9, Title: "Source issue", State: store.Merging, CreatedAt: now}}, nil); err != nil {
				t.Fatal(err)
			}
			seeded, _, err := db.Tasks(ctx, store.Filter{Repo: repo.Repo, State: store.Merging})
			if err != nil || len(seeded) != 1 {
				t.Fatalf("seeded merging task: %v (%d)", err, len(seeded))
			}
			pending, action := tc.pending, tc.action
			if pending == "" {
				pending = mergeIntent
			}
			if action == "" {
				action = "resume"
			}
			// parkedEffect names the durable intent a failure parks with: any
			// call trace that reached the Issue already recorded the closure
			// intent after a passing proof; a trace that reached finalize's
			// proof gate parks the F5 verify_merge marker persisted before the
			// read; only refusals that fire before finalizeMerge (identity
			// validation, a closed-unmerged PR, a PR that no longer reads
			// merged) keep the seeded outcome-unknown merge intent.
			parkedEffect := pending
			if strings.Contains(tc.wantCalls, "issue") {
				parkedEffect = closeIntent
			} else if pending == mergeIntent && tc.wantFailure != "" &&
				!strings.Contains(tc.wantFailure, "reviewed PR was merged") &&
				!strings.Contains(tc.wantFailure, "recorded merge completed") &&
				!strings.Contains(tc.wantFailure, "identity does not match") &&
				!strings.Contains(tc.wantFailure, "closed and unmerged") {
				parkedEffect = verifyIntent
			}
			// verifiedOperation names the row content expected at the first
			// (pre-closure) Issue read of a pass, i.e. after persistVerifyMerge
			// switched or preserved the pass's seeded intent.
			verifiedOperation := func(seeded string) (string, string) {
				if seeded == closeIntent {
					return closeIntent, "resume"
				}
				return verifyIntent, ""
			}
			// passSeed is the intent the current engine pass started from; the
			// resume pass re-enters from the parked effect.
			passSeed := pending
			task, err := db.UpdateTask(ctx, seeded[0].ID, store.Merging, func(task *store.Task) error {
				task.Branch = "cv/issue-9"
				task.PRNumber, task.ReviewedSHA = 17, head
				task.ReviewedBaseSHA = frozenBase
				task.BaseDriftRounds = 2
				task.PendingEffect, task.ReconcileAction, task.ReconcileReason = pending, action, "legacy merge pause"
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			leadID := store.LeadActorID(task.ID)
			if err := db.Change(ctx, func(tx *store.Tx) error {
				if err := tx.CreateActor(&store.Actor{ID: leadID, TaskID: task.ID, Role: roleLead}); err != nil {
					return err
				}
				_, err := tx.EnqueueActorMessage(store.ActorMessage{
					TaskID: task.ID, ToActorID: leadID, Kind: "fixture", Payload: json.RawMessage("{}"),
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			readTask := func(ctx context.Context) store.Task {
				t.Helper()
				got, err := db.Task(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			assertOperation := func(ctx context.Context, expectedEffect, expectedAction string) {
				t.Helper()
				got := readTask(ctx)
				if got.State != store.Merging || got.PendingEffect != expectedEffect || got.ReconcileAction != expectedAction {
					t.Fatalf("issue operation got task %+v, want merging with effect %q and action %q", got, expectedEffect, expectedAction)
				}
				lead, err := db.Actor(ctx, task.ID, leadID)
				if err != nil || lead.State != store.ActorIdle {
					t.Fatalf("Lead closed before issue closure confirmed: %+v (%v)", lead, err)
				}
			}
			pr := merge.PullRequest{Number: 17, URL: "https://example.test/pull/17", State: "merged", MergeCommitOID: mergeOID,
				HeadSHA: head, HeadBranch: task.Branch, BaseBranch: repo.BaseBranch}
			if tc.changePR != nil {
				tc.changePR(&pr)
			}
			issue := discovery.Issue{Repo: repo.Repo, Number: 9, State: "open"}
			if tc.changeIssue != nil {
				tc.changeIssue(&issue)
			}
			var calls []string
			var resumed bool
			var patched bool
			reads := 0
			commit := merge.Commit{SHA: mergeOID, Parents: []string{frozenBase, head}}
			if tc.changeCommit != nil {
				tc.changeCommit(&commit)
			}
			commitReads := 0
			host := finalizationHost{
				getPR: func(_ context.Context, gotRepo config.Repo, number int) (merge.PullRequest, error) {
					calls = append(calls, "pr")
					if gotRepo.Repo != repo.Repo || number != 17 {
						t.Fatalf("read wrong PR %s#%d", gotRepo.Repo, number)
					}
					return pr, nil
				},
				getCommit: func(_ context.Context, gotRepo config.Repo, oid string) (merge.Commit, error) {
					calls = append(calls, "commit")
					if gotRepo.Repo != repo.Repo || oid != mergeOID {
						t.Fatalf("read wrong commit %s %s", gotRepo.Repo, oid)
					}
					commitReads++
					if commitReads == 1 && tc.commitErr != nil {
						return merge.Commit{}, tc.commitErr
					}
					return commit, nil
				},
				getIssue: func(effectCtx context.Context, gotRepo config.Repo, key string) (discovery.Issue, error) {
					if patched {
						calls = append(calls, "read-back")
						assertOperation(effectCtx, closeIntent, "")
					} else {
						calls = append(calls, "issue")
						// F5: the proof GET only runs after the verify marker
						// replaced or confirmed the seeded intent.
						wantEffect, wantAction := verifiedOperation(passSeed)
						assertOperation(effectCtx, wantEffect, wantAction)
					}
					if gotRepo.Repo != repo.Repo || key != "9" {
						t.Fatalf("read wrong source issue %s %s", gotRepo.Repo, key)
					}
					reads++
					if reads == tc.changeTaskOnRead {
						if _, err := db.UpdateTask(effectCtx, task.ID, store.Merging, func(t *store.Task) error {
							t.Branch = "changed-branch"
							return nil
						}); err != nil {
							t.Fatal(err)
						}
					}
					if reads == 1 && tc.firstReadErr != nil {
						return discovery.Issue{}, tc.firstReadErr
					}
					if reads == 2 && tc.readBackErr != nil {
						return discovery.Issue{}, tc.readBackErr
					}
					return issue, nil
				},
				closeIssue: func(effectCtx context.Context, gotRepo config.Repo, number int) error {
					calls = append(calls, "patch")
					assertOperation(effectCtx, closeIntent, "")
					patched = true
					if gotRepo.Repo != repo.Repo || number != 9 || issue.State != "open" {
						t.Fatalf("closed wrong or already-closed issue: %s#%d, state=%s", gotRepo.Repo, number, issue.State)
					}
					if !tc.patchLeavesOpen || resumed {
						issue.State = "closed"
					}
					if !resumed {
						return tc.patchErr
					}
					return nil
				},
			}
			engine := &Engine{Store: db, GitHub: host,
				ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil }}
			if tc.changeTaskOnRead != 0 {
				err := engine.recoverEffect(ctx, &task, repo)
				if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), tc.wantFailure) ||
					tc.firstReadErr != nil && !errors.Is(err, tc.firstReadErr) {
					t.Fatalf("operation conflict lost its cause: %v", err)
				}
				stored := readTask(ctx)
				wantEffect := parkedEffect
				switch {
				case tc.changeTaskOnRead == 2:
					wantEffect = closeIntent
				case tc.changeTaskOnRead == 1 && parkedEffect == closeIntent:
					// The conflict fired before any closure intent was recorded:
					// only the F5 marker persisted.
					wantEffect = verifyIntent
				}
				if stored.State != store.Merging || stored.PendingEffect != wantEffect || stored.Branch != "changed-branch" {
					t.Fatalf("stale operation changed the stored task: %+v", stored)
				}
				if got := strings.Join(calls, " "); got != tc.wantCalls {
					t.Fatalf("GitHub calls = %q, want %q", got, tc.wantCalls)
				}
				return
			}
			if err := engine.Run(ctx, task); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(calls, " "); got != tc.wantCalls {
				t.Fatalf("GitHub calls = %q, want %q", got, tc.wantCalls)
			}
			stored := readTask(ctx)
			if tc.wantFailure != "" {
				attention, err := db.OpenAttention(ctx, task.ID)
				if err != nil || attention.Kind != hitl.KindReconcileRequired ||
					stored.State != store.Reconcile || stored.ResumeState != store.Merging ||
					stored.PendingEffect != parkedEffect || stored.ReconcileAction != "" ||
					!strings.Contains(attention.Prompt, tc.wantFailure) {
					t.Fatalf("wrong reconciliation: task=%+v attention=%+v (%v)", stored, attention, err)
				}
				if tc.firstReadErr != nil {
					err := db.Change(ctx, func(tx *store.Tx) error {
						_, err := hitl.Apply(ctx, tx, task.ID, "resolve_unmerged", hitl.ChannelControlAPI, nil)
						return err
					})
					if !errors.Is(err, hitl.ErrInvalid) || !strings.Contains(err.Error(), "/resume") {
						t.Fatalf("failed inspection should require closure recovery via /resume: %v", err)
					}
				}
				if !tc.resume {
					return
				}
				response := fmt.Appendf(nil, `{"text":"/resume","attention_id":%d,"revision":%d}`, attention.ID, attention.Revision)
				if err := db.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, task.ID, "resume", hitl.ChannelGitHubComment, response)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				admitted, ok, err := db.Claim(ctx, 1, []string{repo.Repo})
				if err != nil || !ok || admitted.State != store.Merging ||
					admitted.PendingEffect != parkedEffect || admitted.ReconcileAction != "resume" {
					t.Fatalf("resume did not admit issue reconciliation: %+v (%v, %v)", admitted, ok, err)
				}
				calls, resumed, patched = nil, true, false
				passSeed = parkedEffect
				if tc.prMovesOnResume {
					pr.HeadSHA = "moved"
				}
				if err := engine.Run(ctx, admitted); err != nil {
					t.Fatal(err)
				}
				if got := strings.Join(calls, " "); got != tc.wantResumeCalls {
					t.Fatalf("GitHub calls on resume = %q, want %q", got, tc.wantResumeCalls)
				}
				stored = readTask(ctx)
				if tc.prMovesOnResume {
					if stored.State != store.Reconcile || stored.PendingEffect != closeIntent ||
						!strings.Contains(stored.ReconcileReason, "reviewed PR was merged") {
						t.Fatalf("changed PR accepted on resume: %+v", stored)
					}
					return
				}
			}
			if stored.State != store.Merged || stored.PRURL != pr.URL || stored.PendingEffect != "" ||
				stored.ReconcileReason != "" || stored.ReconcileAction != "" || stored.BaseDriftRounds != 0 {
				t.Fatalf("merged task retained stale bookkeeping: %+v", stored)
			}
			if tc.wantCalls == "pr commit issue" && tc.wantFailure == "" && (stored.Revision != task.Revision+3 || stored.EffectiveBaseBranch != repo.BaseBranch) {
				t.Fatalf("closed issue took %d task updates with target %q, want the target binding and verify marker plus one atomic finalization",
					stored.Revision-task.Revision, stored.EffectiveBaseBranch)
			}
			lead, err := db.Actor(ctx, task.ID, leadID)
			if err != nil || lead.State != store.ActorClosed {
				t.Fatalf("finalized task did not close the Lead: %+v (%v)", lead, err)
			}
			messages, err := db.PendingActorMessages(ctx, task.ID, leadID)
			if err != nil || len(messages) != 0 {
				t.Fatalf("finalized task retained Lead messages: %+v (%v)", messages, err)
			}
		})
	}
}

func TestLeadCancelClearsSeededReconcileBookkeeping(t *testing.T) {
	for name, tc := range map[string]struct {
		issueState string
		issueIsPR  bool
	}{
		"closed-issue": {issueState: "closed"},
		"converted-pr": {issueState: "open", issueIsPR: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			now := time.Now().UTC()
			const repoName = "testorg/project"
			if _, err := db.GetOrStartCursor(ctx, repoName, now); err != nil {
				t.Fatal(err)
			}
			if err := db.CommitDiscovery(ctx, repoName, now, []store.Task{{IssueKey: repoName + "#3",
				Repo: repoName, IssueNumber: 3, Title: "closed upstream", State: store.Running,
				CreatedAt: now}}, nil); err != nil {
				t.Fatal(err)
			}
			seeded, _, err := db.Tasks(ctx, store.Filter{Repo: repoName, State: store.Running})
			if err != nil || len(seeded) != 1 {
				t.Fatalf("seeded running task: %v (%d)", err, len(seeded))
			}
			legacyReason := "开发执行阶段暂停，需要核对：legacy stale pause"
			if _, err := db.UpdateTask(ctx, seeded[0].ID, store.Running, func(t *store.Task) error {
				t.ReconcileReason, t.ReconcileAction = legacyReason, "resolve_unmerged"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			task, err := db.Task(ctx, seeded[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			remote := &fakePRHost{issueState: tc.issueState, issueIsPR: tc.issueIsPR}
			engine := &Engine{Store: db, GitHub: remote}
			if err := engine.lead(ctx, &task, config.Repo{Repo: repoName, BaseBranch: "main"}); err != nil {
				t.Fatalf("lead: %v", err)
			}
			// ReconcileAction is not JSON-serialized, so this is a SQLite
			// read-back of the persisted row, not a check of the in-memory copy.
			stored, err := db.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.State != store.Cancelled || stored.ReconcileReason != "" || stored.ReconcileAction != "" {
				t.Fatalf("cancelled task retained stale bookkeeping: %+v", stored)
			}
		})
	}
}

// runMergingReviewFailure drives a seeded merging row through a merge-phase
// review fallback while the single global slot is held by a second task.
// M2 enforces the global capacity cap on claims, so the merge is admitted
// first (slot free) and the holder is only then seeded, reproducing the
// capacity loss when the parked review re-queues: the approval is cleared,
// the task parks as queued with resume_state=reviewing, no agent or remote
// merge runs before capacity readmission, no drift mailbox event is
// enqueued, the queued return cannot be claimed while the slot is occupied,
// and the delivery completes through a direct re-review after the slot is
// released. Returns the parked row.
func runMergingReviewFailure(t *testing.T, f *strictFixture) store.Task {
	t.Helper()
	task := f.claimMerging()
	f.occupySlot()
	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("engine run: %v", err)
	}
	parked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if parked.State != store.Queued || parked.ResumeState != store.Reviewing {
		t.Fatalf("merge review fallback did not requeue for slot admission: state=%s resume=%s",
			parked.State, parked.ResumeState)
	}
	if parked.ApprovedSHA != "" || parked.ReviewedSHA != "" {
		t.Fatalf("the stale approval was not cleared: %+v", parked)
	}
	if f.agentRuns != 0 || f.reviews != 0 || f.leadCalls != 0 || f.host.mergeCalls != 0 || f.host.merged != 0 {
		t.Fatalf("heavy work ran before re-admission: agent=%d reviews=%d lead=%d merge calls=%d merged=%d",
			f.agentRuns, f.reviews, f.leadCalls, f.host.mergeCalls, f.host.merged)
	}
	messages, err := f.db.PendingActorMessages(f.ctx, f.taskID, store.LeadActorID(f.taskID))
	if err != nil || len(messages) != 0 {
		t.Fatalf("a review fallback must not enqueue drift mailbox events: %v %+v", err, messages)
	}

	// The only slot is occupied: the queued return must wait unclaimable.
	if _, found, err := f.db.Claim(f.ctx, 1, []string{f.repo.Repo}); err != nil || found {
		t.Fatalf("queued review return was claimed while the slot was full: found=%v err=%v", found, err)
	}
	if f.agentRuns != 0 {
		t.Fatalf("an agent ran while queued behind a full slot: %d", f.agentRuns)
	}

	// Release admits the heavy re-review; the delivery completes without a
	// Lead turn.
	f.releaseSlot()
	admitted := f.claimQueued()
	if admitted.State != store.Reviewing {
		t.Fatalf("re-admission did not restore reviewing: %+v", admitted)
	}
	if err := f.engine.Run(f.ctx, admitted); err != nil {
		t.Fatalf("recovery run: %v", err)
	}
	final, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != store.Merged || f.host.merged != 1 || f.host.mergeCalls != 1 ||
		f.leadCalls != 0 || f.reviews != 1 || f.agentRuns != 1 {
		t.Fatalf("recovered delivery mismatch: state=%s merged=%d calls=%d lead=%d reviews=%d agent=%d",
			final.State, f.host.merged, f.host.mergeCalls, f.leadCalls, f.reviews, f.agentRuns)
	}
	return parked
}

// TestStrictMergingDeliveryFailuresRequeueForReview covers both merge-phase
// review fallbacks for a slot-free merging row: a PR head that moved past the
// reviewed SHA (ErrStaleReview, only honored with no journaled effect), and a
// legacy live approval without a frozen baseline reached through its journaled
// resolve_unmerged recovery.
func TestStrictMergingDeliveryFailuresRequeueForReview(t *testing.T) {
	t.Run("stale-head", func(t *testing.T) {
		f := newStrictFixture(t, "auto-if-green")
		reviewed := f.commitCandidate("candidate")
		moved := f.commitCandidate("repaired")
		frozen := f.originBase()
		f.seedPR17()
		f.seedMergingAdmission(func(t *store.Task) {
			t.Branch = strictIssueBranch
			t.PRNumber = 17
			t.ReviewedSHA, t.ReviewedBaseSHA = reviewed, frozen
			t.ResumeState = store.Merging
		})
		parked := runMergingReviewFailure(t, f)
		if parked.ReviewedBaseSHA != frozen {
			t.Fatalf("stale review disturbed the frozen baseline: %q want %q", parked.ReviewedBaseSHA, frozen)
		}
		final, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if final.ReviewedSHA != moved || final.ReviewedBaseSHA != frozen {
			t.Fatalf("recovery did not merge the moved candidate at the frozen baseline: reviewed=%s want=%s base=%s",
				final.ReviewedSHA, moved, final.ReviewedBaseSHA)
		}
	})
	t.Run("missing-baseline-journaled", func(t *testing.T) {
		f := newStrictFixture(t, "auto-if-green")
		head := f.commitCandidate("candidate")
		f.seedPR17()
		f.seedMergingAdmission(func(t *store.Task) {
			t.Branch = strictIssueBranch
			t.PRNumber = 17
			t.ReviewedSHA, t.ApprovedSHA = head, head
			t.ResumeState = store.Merging
			// Legacy v3-era live approval: no frozen baseline, and the merge
			// intent is already journaled for explicit reconciliation.
			t.PendingEffect = "merge:" + head
			t.ReconcileAction = "resolve_unmerged"
			t.ReconcileReason = "legacy merge pause"
		})
		parked := runMergingReviewFailure(t, f)
		if parked.ReviewedBaseSHA != "" {
			t.Fatalf("the legacy fallback must leave baseline backfill to the re-review: %q", parked.ReviewedBaseSHA)
		}
		if parked.PendingEffect != "" || parked.ReconcileAction != "" || parked.ReconcileReason != "" {
			t.Fatalf("the journaled merge intent was not cleared: %+v", parked)
		}
		// The recovery merge advanced origin main; the backfilled baseline it
		// guarded is the merge commit's real first parent.
		backfilledBase, mergedHead := f.mergedParents()
		final, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if final.ReviewedSHA != head || final.ReviewedBaseSHA != backfilledBase {
			t.Fatalf("recovery did not merge with a backfilled baseline: reviewed=%s want=%s base=%q",
				final.ReviewedSHA, head, final.ReviewedBaseSHA)
		}
		if mergedHead != head {
			t.Fatalf("the real merge commit does not carry the reviewed head as second parent: %s vs %s", mergedHead, head)
		}
	})
}

func TestPRRecoveryReadsBackBeforeAuthorizedWrite(t *testing.T) {
	for _, tc := range []struct {
		name, effect, target            string
		wantCreate, wantEdit, wantReads int
		wantCause                       string
		rejournal                       bool
	}{
		{"create missing", "create_pr", "", 1, 0, 0, "", false},
		{"create already present with changed body", "create_pr", "open", 0, 1, 1, "did not confirm the delivered PR body", true},
		{"update open", "update_pr_body", "open", 0, 1, 1, "did not confirm the delivered PR body", false},
		{"update closed", "update_pr_body", "closed", 0, 0, 1, "Reopen the same PR", false},
		{"update moved", "update_pr_body", "moved", 0, 0, 1, "does not match", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			engine, _, _, ws, head, _, db, task, repo := concludeFixture(t, 70)
			engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
			host := &fakePRHost{branchHead: func(string) string { return head }}
			if tc.target != "" {
				host.pr = mergedPR(70, ws.Branch, repo.BaseBranch)
				host.pr.State = tc.target
				if tc.target == "moved" {
					host.pr.State, host.pr.HeadBranch = "open", "someone-elses-branch"
				}
			}
			engine.GitHub = host
			effect := tc.effect + ":" + head
			if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(current *store.Task) error {
				current.PendingEffect = effect
				current.PRBody = "Intended body"
				if tc.effect == "create_pr" {
					current.PRNumber = 0
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := recovery.Startup(ctx, db); err != nil {
				t.Fatal(err)
			}
			claimResume := func() store.Task {
				t.Helper()
				attention, err := db.OpenAttention(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				raw := fmt.Appendf(nil, `{"text":"/resume","attention_id":%d,"revision":%d}`, attention.ID, attention.Revision)
				if err := db.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, task.ID, "resume", hitl.ChannelControlAPI, raw)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				claimed, ok, err := db.Claim(ctx, 1, []string{task.Repo})
				if err != nil || !ok || claimed.ReconcileAction != "resume" {
					t.Fatalf("claim resume: action=%q ok=%t err=%v", claimed.ReconcileAction, ok, err)
				}
				return claimed
			}
			if tc.rejournal {
				// Recovering creation consumes that resume. A body edit needs
				// a separate attention and resume.
				claimed := claimResume()
				if err := engine.Run(ctx, claimed); err != nil {
					t.Fatalf("engine run: %v", err)
				}
				paused, err := db.Task(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				effect = "update_pr_body:" + head
				if paused.State != store.Reconcile || paused.PendingEffect != effect ||
					paused.PRNumber != host.pr.Number || paused.PRURL != host.pr.URL ||
					paused.PRBody != "Intended body" || paused.ReconcileAction != "" ||
					!strings.Contains(paused.ReconcileReason, "开发执行") || !strings.Contains(paused.ReconcileReason, tc.wantCause) ||
					host.published != 0 || host.bodyEdits != 0 || host.lifecycleReads != 0 {
					t.Fatalf("the create recovery did not re-journal safely: %+v", paused)
				}
				attention, err := db.OpenAttention(ctx, task.ID)
				if err != nil || attention.Kind != hitl.KindReconcileRequired ||
					!strings.Contains(attention.Prompt, tc.wantCause) {
					t.Fatalf("reconcile attention was not created: %+v (%v)", attention, err)
				}
			}
			claimed := claimResume()
			if err := engine.runPhase(ctx, &claimed, repo); err != nil {
				if err := engine.fail(ctx, claimed, err); err != nil {
					t.Fatal(err)
				}
			}
			got, err := db.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if host.published != tc.wantCreate || host.bodyEdits != tc.wantEdit || host.lifecycleReads != tc.wantReads {
				t.Fatalf("wrong recovery operations: creates=%d edits=%d lifecycle reads=%d", host.published, host.bodyEdits, host.lifecycleReads)
			}
			if tc.wantCreate+tc.wantEdit == 0 {
				if got.State != store.Reconcile || got.PendingEffect != effect || !strings.Contains(got.ReconcileReason, tc.wantCause) {
					t.Fatalf("failed recovery lost evidence: %+v", got)
				}
			} else if got.State != store.Reviewing || got.PendingEffect != "" || host.pr.Body != buildPRBody(&got) {
				t.Fatalf("authorized write was not confirmed: %+v body=%q", got, host.pr.Body)
			}
		})
	}
}

func TestPushRecoveryAfterReopeningRecordedPR(t *testing.T) {
	ctx := t.Context()
	engine, host, rw, ws, head, _, db, task, repo := concludeFixture(t, 71)
	engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
	prior := gitT(t, ws.Dir, "rev-parse", "HEAD^")
	gitT(t, ws.Dir, "push", "origin", prior+":refs/heads/"+ws.Branch)
	host.pr = mergedPR(71, ws.Branch, repo.BaseBranch)
	host.pr.HeadSHA, host.pr.State = prior, "closed"
	lifecycleReads := 0
	host.onLifecycleRead = func() { lifecycleReads++ }
	host.branchSHA = func(branch string) (string, bool, error) {
		line := gitT(t, ws.Dir, "ls-remote", "origin", "refs/heads/"+branch)
		sha, _, _ := strings.Cut(line, "\t")
		host.pr.HeadSHA = sha
		return sha, sha != "", nil
	}
	effect := "push:" + head
	if _, err := db.UpdateTask(ctx, task.ID, store.Running, func(current *store.Task) error {
		current.PendingEffect = effect
		current.ReviewedSHA = prior
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := recovery.Startup(ctx, db); err != nil {
		t.Fatal(err)
	}
	claim := func() store.Task {
		t.Helper()
		attention, err := db.OpenAttention(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(map[string]any{
			"text": "/resume --confirm", "attention_id": attention.ID, "revision": attention.Revision,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			_, err := hitl.Apply(ctx, tx, task.ID, "resume", hitl.ChannelGitHubComment, raw)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		claimed, ok, err := db.Claim(ctx, 1, []string{task.Repo})
		if err != nil || !ok {
			t.Fatalf("claim: ok=%t err=%v", ok, err)
		}
		return claimed
	}
	claimed := claim()
	if err := engine.Run(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	blocked, err := db.Task(ctx, task.ID)
	if err != nil || blocked.State != store.Reconcile || blocked.PendingEffect != effect ||
		!strings.Contains(blocked.ReconcileReason, "Reopen the same PR") || rw.pushes != 0 || lifecycleReads != 1 {
		t.Fatalf("closed PR did not prevent push: %+v pushes=%d lifecycle reads=%d (%v)", blocked, rw.pushes, lifecycleReads, err)
	}
	host.pr.State = "open"
	claimed = claim()
	if err := engine.runPhase(ctx, &claimed, repo); err != nil {
		t.Fatal(err)
	}
	if claimed.State != store.Reviewing || claimed.PendingEffect != "" || rw.pushes != 1 || lifecycleReads != 2 || host.pr.HeadSHA != head {
		t.Fatalf("reopened PR did not recover the exact push: %+v pushes=%d lifecycle reads=%d head=%s",
			claimed, rw.pushes, lifecycleReads, host.pr.HeadSHA)
	}
}

// ---------------------------------------------------------------------------
// Issue #273 recovery behavior on the strict fixture.
func TestInitialDeliveryChecksBranchOnce(t *testing.T) {
	f := newStrictFixture(t, "manual")
	final := f.dispatch()
	// The fresh delivery confirms the pushed branch exactly once and never
	// runs the branch-discovery lookup: FindPR is reserved for recovery.
	if final.State != store.ReadyToMerge || f.host.published != 1 ||
		f.host.finds != 0 || f.host.findsAtCreate != 0 || f.host.branchReads != 1 {
		t.Fatalf("initial delivery read counts: state=%s creates=%d lookups=%d at-create=%d branch reads=%d",
			final.State, f.host.published, f.host.finds, f.host.findsAtCreate, f.host.branchReads)
	}
}

func TestResumeDeliveryEffects(t *testing.T) {
	for _, tc := range []struct {
		name, effect, wantReason                string
		remoteBranch, existingPR, bodyLanded    bool
		occupied, staleBase, movedHead, movedPR bool
		rejournal                               bool
		wantCreates, wantEdits                  int
	}{
		{name: "push absent", effect: "push", wantCreates: 1},
		{name: "push landed", effect: "push", remoteBranch: true, wantCreates: 1},
		{name: "push externally occupied", effect: "push", occupied: true, wantReason: "different commit now occupies"},
		{name: "push local HEAD moved", effect: "push", movedHead: true, wantReason: "local HEAD differs"},
		{name: "push stale base routes to Lead", effect: "push", staleBase: true},
		{name: "create absent", effect: "create_pr", remoteBranch: true, wantCreates: 1},
		{name: "create branch absent", effect: "create_pr", wantReason: "did not confirm the pushed branch"},
		{name: "create stale base routes to Lead", effect: "create_pr", remoteBranch: true, staleBase: true},
		{name: "create landed parks for body repair", effect: "create_pr", remoteBranch: true, existingPR: true, staleBase: true, rejournal: true},
		{name: "create landed and normalized", effect: "create_pr", remoteBranch: true, existingPR: true, bodyLanded: true},
		{name: "create landed with wrong identity", effect: "create_pr", remoteBranch: true, existingPR: true, movedPR: true, wantReason: "does not match"},
		{name: "body missing", effect: "update_pr_body", remoteBranch: true, existingPR: true, wantEdits: 1},
		{name: "body missing after base advances routes to Lead", effect: "update_pr_body", remoteBranch: true, existingPR: true, staleBase: true},
		{name: "body landed and normalized", effect: "update_pr_body", remoteBranch: true, existingPR: true, bodyLanded: true},
		{name: "body PR retargeted", effect: "update_pr_body", remoteBranch: true, existingPR: true, movedPR: true, wantReason: "does not match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrictFixture(t, "manual")
			head := f.commitCandidate("delivered candidate")
			frozen := f.originBase()
			ref := "refs/heads/" + strictIssueBranch
			switch {
			case tc.occupied:
				f.advanceOrigin("external")
				f.git(f.origin, "update-ref", ref, f.originBase(), head)
			case !tc.remoteBranch:
				f.git(f.origin, "update-ref", "-d", ref, head)
			}
			if tc.staleBase {
				f.advanceOrigin("stale")
			}
			if tc.movedHead {
				ws, err := f.engine.Worktrees.Prepare(f.ctx, f.repo, 1, 1)
				if err != nil {
					t.Fatal(err)
				}
				f.git(ws.Dir, "commit", "--allow-empty", "-m", "new local HEAD")
			}
			if tc.existingPR {
				f.seedPR17()
				if tc.movedPR {
					f.host.pr.BaseBranch = "other"
					f.git(f.origin, "update-ref", "refs/heads/other", frozen)
				}
			}
			intent := tc.effect + ":" + head
			f.seedMergingAdmission(func(task *store.Task) {
				task.Branch, task.PendingEffect = strictIssueBranch, intent
				task.PRBody, task.ReviewedBaseSHA = "## Changes\n\nReconciled body", frozen
				if tc.effect == "update_pr_body" {
					task.PRNumber, task.PRURL = 17, f.host.pr.URL
				}
				if tc.bodyLanded {
					f.host.pr.Body = " \r\n" + strings.ReplaceAll(buildPRBody(task), "\n", "\r\n") + "\r\n "
				}
				task.State = store.Running
			})
			if err := recovery.Startup(f.ctx, f.db); err != nil {
				t.Fatal(err)
			}
			f.hitl("resume", "/resume")
			task := f.claimQueued()
			var err error
			if tc.rejournal {
				// Parking goes through the engine's failure path, like a real
				// dispatch: the armed body repair pauses for its own attention.
				err = f.engine.Run(f.ctx, task)
			} else {
				err = f.engine.runPhase(f.ctx, &task, f.repo)
			}
			if f.host.published != tc.wantCreates || f.host.bodyEdits != tc.wantEdits {
				t.Fatalf("writes: creates=%d edits=%d, want %d and %d", f.host.published, f.host.bodyEdits, tc.wantCreates, tc.wantEdits)
			}
			stored, storeErr := f.db.Task(f.ctx, task.ID)
			if storeErr != nil {
				t.Fatal(storeErr)
			}
			if tc.rejournal {
				// A landed creation with a drifted body arms a separate,
				// explicitly authorized body repair and parks: the creation
				// authorization never bleeds into a body edit.
				if err != nil || !strings.Contains(stored.ReconcileReason, "did not confirm the delivered PR body") ||
					stored.State != store.Reconcile || stored.PendingEffect != "update_pr_body:"+head ||
					stored.PRNumber != 17 || stored.PRURL != f.host.pr.URL || stored.ReconcileAction != "" {
					t.Fatalf("landed creation with body drift did not park for an authorized repair: %+v, %v", stored, err)
				}
				attention, attErr := f.db.OpenAttention(f.ctx, stored.ID)
				if attErr != nil || attention.Kind != hitl.KindReconcileRequired ||
					!strings.Contains(attention.Prompt, "did not confirm the delivered PR body") {
					t.Fatalf("body repair park lacks a durable attention: %+v (%v)", attention, attErr)
				}
				return
			}
			if tc.staleBase && tc.wantReason == "" && !tc.bodyLanded {
				// The confirmed replay detected the stale candidate, retired
				// its intent atomically and returned the task to the Lead
				// with the PR identity preserved and zero writes.
				wantPR, wantURL := 0, ""
				if tc.existingPR {
					wantPR, wantURL = 17, f.host.pr.URL
				}
				if err != nil || stored.State != store.Running || stored.PendingEffect != "" || stored.ReconcileAction != "" ||
					stored.BaseDriftRounds != 1 || stored.ReviewRounds != 0 || stored.ReviewedBaseSHA != "" ||
					stored.Branch != strictIssueBranch || stored.PRNumber != wantPR || stored.PRURL != wantURL {
					t.Fatalf("stale delivery did not hand off to Lead and preserve PR identity: %+v, %v", stored, err)
				}
				remote, exists, err := f.host.GetBranchSHA(f.ctx, f.repo, strictIssueBranch)
				if err != nil || exists != tc.remoteBranch || (exists && remote != head) {
					t.Fatalf("stale handoff changed the branch: %q present=%t err=%v", remote, exists, err)
				}
				f.syncOnLead = true
				if err := f.engine.Run(f.ctx, stored); err != nil {
					t.Fatal(err)
				}
				final, err := f.db.Task(f.ctx, task.ID)
				if err != nil || final.State != store.ReadyToMerge || final.ReviewedSHA == head || final.ReviewedBaseSHA != f.originBase() ||
					final.PRNumber != 17 || (tc.existingPR && f.host.published != 0) || len(f.prompts) != 1 ||
					!strings.Contains(f.prompts[0], "base_branch_stale") || !strings.Contains(f.prompts[0], f.originBase()) {
					t.Fatalf("Lead did not resync and deliver a fresh candidate: %+v, %v", final, err)
				}
				return
			}
			if tc.wantReason != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantReason) || stored.PendingEffect != intent {
					t.Fatalf("expected %q and retained intent %q, got %v and %q", tc.wantReason, intent, err, stored.PendingEffect)
				}
				if tc.occupied && f.host.branchHead(strictIssueBranch) != f.originBase() {
					t.Fatal("external branch was overwritten")
				}
				if tc.effect == "push" && !tc.occupied {
					if _, exists, err := f.host.GetBranchSHA(f.ctx, f.repo, strictIssueBranch); err != nil || exists {
						t.Fatalf("blocked push changed the branch: exists=%v err=%v", exists, err)
					}
				}
				return
			}
			if stored.ReviewedBaseSHA != frozen {
				t.Fatalf("frozen baseline changed: %+v", stored)
			}
			if tc.effect == "push" || tc.wantCreates > 0 {
				wantBranchReads, wantFinds := 1, 0
				if tc.effect == "push" && !tc.remoteBranch {
					wantBranchReads++ // Check for the old push before replaying it.
				}
				if tc.effect == "create_pr" {
					wantFinds++ // Resolve the previous create before replaying it.
				}
				if f.host.branchReads != wantBranchReads || f.host.finds != wantFinds {
					t.Fatalf("recovery reads: branch=%d discovery=%d, want %d and %d",
						f.host.branchReads, f.host.finds, wantBranchReads, wantFinds)
				}
			}
			if err != nil || stored.State != store.Reviewing || stored.PRNumber != 17 || stored.PendingEffect != "" || stored.ReconcileAction != "" ||
				f.host.branchHead(strictIssueBranch) != head {
				t.Fatalf("did not advance the delivered candidate: %+v, %v", stored, err)
			}
		})
	}
}

func TestResumeMergeRequiresExplicitRetry(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("head_moved=%v", moved), func(t *testing.T) {
			f := newStrictFixture(t, "manual")
			head := f.commitCandidate("candidate")
			f.seedPR17()
			f.seedMergingAdmission(func(task *store.Task) {
				task.State = store.Merging
				task.Branch, task.PRNumber = strictIssueBranch, 17
				task.ReviewedSHA, task.ApprovedSHA, task.ReviewedBaseSHA = head, head, f.originBase()
				task.PendingEffect = "merge:" + head
			})
			if err := recovery.Startup(f.ctx, f.db); err != nil {
				t.Fatal(err)
			}
			// Merge resume is read-only: it parks with a diagnostic-only
			// reason that carries no literal command, and the merge endpoint
			// is never touched.
			f.hitl("resume", "")
			final := f.dispatch()
			if final.State != store.Reconcile || final.PendingEffect != "merge:"+head || f.host.mergeCalls != 0 {
				t.Fatalf("resume must check without merging: task=%+v merge calls=%d", final, f.host.mergeCalls)
			}
			for _, command := range []string{"resume", "resolve_unmerged", "/resolve-unmerged", "/retry-merge"} {
				if strings.Contains(final.ReconcileReason, command) {
					t.Fatalf("diagnostic reconcile reason contains command %q: %s", command, final.ReconcileReason)
				}
			}
			if moved {
				f.commitCandidate("external change")
			}
			// Only the explicit merge authorization re-merges, once.
			f.hitl("resolve_unmerged", "/retry-merge")
			final = f.dispatch()
			if moved {
				if final.State != store.Reconcile || !strings.Contains(final.ReconcileReason, "PR moved") || f.host.mergeCalls != 0 {
					t.Fatalf("explicit retry ignored PR movement: task=%+v merge calls=%d", final, f.host.mergeCalls)
				}
			} else if final.State != store.Merged || final.PendingEffect != "" || f.host.mergeCalls != 1 || !f.host.issueClosed {
				t.Fatalf("explicit retry did not merge once with issue closure: task=%+v merge calls=%d closed=%t",
					final, f.host.mergeCalls, f.host.issueClosed)
			}
		})
	}
}

type prBodyTestHost struct {
	GitHub
	get  func(context.Context, config.Repo, int) (merge.PullRequest, error)
	edit func(context.Context, config.Repo, int, string) error
}

func (h prBodyTestHost) GetPR(context.Context, config.Repo, int) (merge.PullRequest, error) {
	// Body reconciliation must use the narrow delivery read; the broad PR
	// read (with CI gate evidence) is out of scope for this phase.
	return merge.PullRequest{}, errors.New("broad PR read must not run during body reconciliation")
}

func (h prBodyTestHost) GetPRDelivery(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return h.get(ctx, repo, number)
}

func (h prBodyTestHost) UpdatePRBody(ctx context.Context, repo config.Repo, number int, body string) error {
	return h.edit(ctx, repo, number, body)
}

func TestPRBodyWriteReconciliation(t *testing.T) {
	// Exact evidence stderr: the gh awaiting-headers client timeout that is
	// uncertain only for the PR body replay path, plus the #423 statusless
	// GraphQL diagnostic that is readback-only and never replayed.
	const clientTimeout = `Post "https://api.github.com/graphql": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`
	const statuslessGraphQL = "GraphQL: Something went wrong while executing your query on 2026-12-10T17:10:31Z. Please include EXAMPLE:REQ when reporting this issue."
	for _, tc := range []struct {
		name, failure, events, wantError string
		// needle, when set, is the bounded substring asserted instead of the
		// full failure text (long stderr is rune-truncated in error text).
		needle                string
		succeedAt, landAt     int
		lagRead               bool
		alterRead             func(*merge.PullRequest) error
		cancel, cancelAtWrite bool
		stopDuringRead        bool
	}{
		{name: "acknowledged write with stale head", events: "write read read", succeedAt: 1, lagRead: true},
		{name: "lost acknowledgement with stale head", failure: "HTTP 503", events: "write read read", landAt: 1, lagRead: true},
		{name: "network error and landed write", failure: "connection reset by peer", events: "write read", landAt: 1},
		{name: "transient 503 verified still needed", failure: "HTTP 503", events: "write read write read", succeedAt: 2},
		{name: "client timeout and landed write", failure: clientTimeout, events: "write read", landAt: 1},
		{name: "client timeout verified still needed", failure: clientTimeout, events: "write read write read", succeedAt: 2},
		{name: "499 exhaustion", failure: "HTTP 499", events: "write read write read write read", wantError: "HTTP 499"},
		{name: "499 landed on third failed response", failure: "HTTP 499", events: "write read write read write read", landAt: 3},
		{name: "403", failure: "HTTP 403", events: "write", wantError: "HTTP 403"},
		{name: "404", failure: "HTTP 404", events: "write", wantError: "HTTP 404"},
		{name: "422", failure: "HTTP 422", events: "write", wantError: "HTTP 422"},
		{name: "read fails", failure: "HTTP 502", events: "write read", wantError: "fixture read failure", alterRead: func(_ *merge.PullRequest) error {
			return errors.New("fixture read failure")
		}},
		{name: "stop arrives but readback fails", failure: "HTTP 503", events: "write read", wantError: "read delivery PR #17: fixture read failure",
			stopDuringRead: true, alterRead: func(_ *merge.PullRequest) error {
				return errors.New("fixture read failure")
			}},
		{name: "PR closed", failure: "HTTP 502", events: "write read", wantError: "open state changed", alterRead: func(pr *merge.PullRequest) error {
			pr.State = "closed"
			return nil
		}},
		{name: "wrong PR number", failure: "HTTP 502", events: "write read", wantError: "PR identity", alterRead: func(pr *merge.PullRequest) error {
			pr.Number++
			return nil
		}},
		{name: "wrong head", failure: "HTTP 502", events: "write read", wantError: "PR identity", alterRead: func(pr *merge.PullRequest) error {
			pr.HeadSHA = "different"
			return nil
		}},
		{name: "wrong head branch", failure: "HTTP 502", events: "write read", wantError: "PR identity", alterRead: func(pr *merge.PullRequest) error {
			pr.HeadBranch = "different"
			return nil
		}},
		{name: "wrong base branch", failure: "HTTP 502", events: "write read", wantError: "PR identity", alterRead: func(pr *merge.PullRequest) error {
			pr.BaseBranch = "different"
			return nil
		}},
		{name: "403 with awaiting-headers timeout text", failure: "forbidden (HTTP 403) after Client.Timeout exceeded while awaiting headers", events: "write", wantError: "HTTP 403"},
		{name: "statusless GraphQL landed", failure: statuslessGraphQL, events: "write read", landAt: 1},
		{name: "statusless GraphQL not confirmed", failure: statuslessGraphQL, events: "write read", wantError: "PR body update not confirmed", needle: "GraphQL: Something went wrong while executing your query"},
		{name: "statusless GraphQL human body", failure: statuslessGraphQL, events: "write read", wantError: "PR body update not confirmed", needle: "GraphQL: Something went wrong while executing your query", alterRead: func(pr *merge.PullRequest) error {
			pr.Body = "Human edited body"
			return nil
		}},
		{name: "statusless GraphQL read fails", failure: statuslessGraphQL, events: "write read", wantError: "fixture read failure", alterRead: func(_ *merge.PullRequest) error {
			return errors.New("fixture read failure")
		}},
		{name: "statusless GraphQL wrong head", failure: statuslessGraphQL, events: "write read", wantError: "PR identity", alterRead: func(pr *merge.PullRequest) error {
			pr.HeadSHA = "different"
			return nil
		}},
		{name: "statusless GraphQL wrong head branch", failure: statuslessGraphQL, events: "write read", wantError: "PR identity", alterRead: func(pr *merge.PullRequest) error {
			pr.HeadBranch = "different"
			return nil
		}},
		{name: "statusless GraphQL with HTTP 403 mixed permanent", failure: statuslessGraphQL + " (HTTP 403)", events: "write", wantError: "HTTP 403"},
		{name: "readback cancel at write callback", failure: statuslessGraphQL, events: "write", cancelAtWrite: true, needle: "GraphQL: Something went wrong while executing your query"},
		{name: "cancellation during retry wait", failure: "HTTP 499", events: "write", cancel: true},
		{name: "cancellation during client timeout retry wait", failure: clientTimeout, events: "write", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrictFixture(t, "manual")
			const head = "candidate"
			f.seedMergingAdmission(func(task *store.Task) {
				task.Branch, task.PRBody, task.PRNumber = strictIssueBranch, "New body\n\n- Tests passed", 17
			})
			task := f.claimQueued()
			pr := merge.PullRequest{Number: task.PRNumber, URL: "https://github.com/testorg/project/pull/17",
				HeadSHA: head, HeadBranch: task.Branch, BaseBranch: f.repo.BaseBranch, State: "open", Body: "Old body",
				SameRepositoryHead: true}
			wantBody := buildPRBody(&task)
			intent := "update_pr_body:" + head

			// Exercise the production command error classification and redaction.
			ghDir := t.TempDir()
			script := "#!/bin/sh\nprintf '%s\\n%s\\n' \"$CV_PR_BODY_FAILURE\" \"$CV_PR_BODY_DETAIL\" >&2\nexit 1\n"
			if err := os.WriteFile(filepath.Join(ghDir, "gh"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", ghDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CV_PR_BODY_FAILURE", tc.failure)
			t.Setenv("CV_PR_BODY_DETAIL", "ghp_secretFixture "+strings.Repeat("x", 300))
			client := github.New(nil)
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()

			var events []string
			writes, reads := 0, 0
			f.engine.GitHub = prBodyTestHost{
				get: func(_ context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
					if repo.Repo != f.repo.Repo || number != task.PRNumber {
						t.Fatalf("read used wrong PR identity: %s #%d", repo.Repo, number)
					}
					events = append(events, "read")
					reads++
					if tc.stopDuringRead {
						if err := dialogueReply(ctx, f.db, task.ID, "Stop editing the PR body."); err != nil {
							t.Fatal(err)
						}
					}
					actual := pr
					if tc.lagRead && reads == 1 {
						actual.HeadSHA = strings.Repeat("a", 40)
						actual.Body = "Body from the stale candidate"
					}
					if tc.alterRead != nil {
						err := tc.alterRead(&actual)
						return actual, err
					}
					return actual, nil
				},
				edit: func(ctx context.Context, repo config.Repo, number int, body string) error {
					events = append(events, "write")
					writes++
					stored, err := f.db.Task(ctx, task.ID)
					if err != nil || stored.PendingEffect != intent || repo.Repo != f.repo.Repo ||
						number != task.PRNumber || body != wantBody {
						t.Fatalf("write did not use the journaled delivery: %+v, %v", stored, err)
					}
					if writes == tc.landAt || writes == tc.succeedAt {
						pr.Body = " \r\n" + strings.ReplaceAll(body, "\n", "\r\n") + "\r\n "
					}
					if writes == tc.succeedAt {
						return nil
					}
					writeErr := client.UpdatePRBody(ctx, repo, number, body)
					if tc.failure == "HTTP 499" {
						// Corroboration against the real adapter: a plain HTTP 499
						// PR body edit carries the provider's reconcile-and-retry
						// recovery rule while the generic CLI classifier reads it
						// as deterministic. The runner's authoritative read-back
						// branch must therefore use the read failure's class.
						if got := codehost.BodyWriteRecoveryFor(writeErr); got != codehost.BodyWriteReconcileAndRetry {
							t.Fatalf("real adapter HTTP 499 recovery = %v, want reconcile-and-retry", got)
						}
						if class, ok := gitexec.FailureClassOf(writeErr); !ok || class != gitexec.FailureDeterministic {
							t.Fatalf("real adapter HTTP 499 class = %q, %v; want deterministic", class, ok)
						}
					}
					if tc.cancelAtWrite {
						cancel()
					}
					if tc.cancel {
						timer := time.AfterFunc(20*time.Millisecond, cancel)
						t.Cleanup(func() { timer.Stop() })
					}
					return writeErr
				},
			}
			err := f.engine.syncPRBody(ctx, &task, f.repo, pr, head, true)
			if got := strings.Join(events, " "); got != tc.events {
				t.Fatalf("calls = %q, want %q (err=%v)", got, tc.events, err)
			}
			switch {
			case tc.cancel || tc.cancelAtWrite:
				cause := tc.failure
				if tc.needle != "" {
					cause = tc.needle
				}
				// With a needle (long stderr truncated in the bounded text),
				// the redaction property is the absence of the secret; the
				// [REDACTED] marker itself sits beyond the truncation.
				redacted := tc.needle != "" || strings.Contains(err.Error(), "[REDACTED]")
				if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), cause) ||
					!redacted || strings.Contains(err.Error(), "ghp_secretFixture") {
					t.Fatalf("expected cancellation with the redacted write cause, got %v", err)
				}
			case tc.wantError != "":
				cause := tc.failure
				if tc.needle != "" {
					cause = tc.needle
				}
				redacted := tc.needle != "" || strings.Contains(err.Error(), "[REDACTED]")
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || !strings.Contains(err.Error(), cause) ||
					!redacted || strings.Contains(err.Error(), "ghp_secretFixture") ||
					strings.ContainsAny(err.Error(), "\r\n") || strings.Contains(err.Error(), strings.Repeat("x", 240)) {
					t.Fatalf("expected original bounded and redacted failure %q with %q, got %v", tc.failure, tc.wantError, err)
				}
			case err != nil:
				t.Fatal(err)
			}
			stored, storeErr := f.db.Task(f.ctx, task.ID)
			if storeErr != nil || (err != nil && (stored.PendingEffect != intent || stored.State != store.Running)) ||
				(err == nil && (stored.PendingEffect != "" || stored.State != store.Reviewing)) {
				t.Fatalf("unexpected journal after update: %+v, read error %v, update error %v", stored, storeErr, err)
			}
		})
	}
}

// TestCommitMergedTaskDurablyEnqueuesMergedMilestone pins the issue #224
// durable merged milestone: the CAS-checked terminal write and its validated
// metadata-only milestone commit in ONE SQLite transaction — a deferred
// foreign key to the outbox row fails the terminal commit of any
// two-transaction producer — the pair is durable across reopens, the
// reopened drain POSTs at most once (including an outbound failure) with the
// durable claim suppressing re-enqueue, a local audit failure keeps the task
// progress, and a CAS conflict rolls both back.
func TestCommitMergedTaskDurablyEnqueuesMergedMilestone(t *testing.T) {
	const head = "8f2c41aa8f2c41aa8f2c41aa8f2c41aa8f2c41aa"
	pr := merge.PullRequest{Number: 17, URL: "https://github.com/testorg/project/pull/17", HeadSHA: head}
	mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", pr.Number, head)
	seed := func(t *testing.T, db *store.Store) store.Task {
		t.Helper()
		task := newReconTask(t, db, strictIssueBranch, nil)
		if _, err := db.UpdateTask(t.Context(), task.ID, store.Running, func(current *store.Task) error {
			current.PRNumber = pr.Number
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		latest, err := db.Task(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return latest
	}
	// The deferred foreign key requires the expected marker at the terminal commit.
	requireMergedAudit := func(t *testing.T, db *store.Store) {
		t.Helper()
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			if _, err := tx.Exec(`CREATE TABLE merge_commit_probe (
				task_id TEXT, marker_key TEXT,
				FOREIGN KEY(task_id, marker_key) REFERENCES audit_events(task_id, marker_key)
				DEFERRABLE INITIALLY DEFERRED)`); err != nil {
				return err
			}
			_, err := tx.Exec(`CREATE TRIGGER require_merge_audit_at_commit
				AFTER UPDATE OF state ON tasks WHEN NEW.state = 'merged'
				BEGIN INSERT INTO merge_commit_probe VALUES (NEW.id, '` + mergeKey + `'); END`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	dropMergedAudit := func(t *testing.T, db *store.Store) {
		t.Helper()
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			if _, err := tx.Exec(`DROP TRIGGER require_merge_audit_at_commit`); err != nil {
				return err
			}
			_, err := tx.Exec(`DROP TABLE merge_commit_probe`)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("reopened-drain-posts-at-most-once", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			failPost bool
			attached bool
		}{{name: "post-success", attached: true}, {name: "post-failure", failPost: true}} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "state.sqlite")
				db, err := store.Open(path, 100)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if db != nil {
						_ = db.Close()
					}
				}()
				task := seed(t, db)
				requireMergedAudit(t, db)
				// post-failure also commits without any attached Publisher:
				// persistence depends only on SQLite and the post-commit wake
				// guard stays nil-safe.
				engine := &Engine{Store: db}
				if tc.attached {
					engine.Publisher = audit.NewPublisher(db, nil, nil, nil)
				}
				if err := engine.commitMergedTask(t.Context(), &task, pr); err != nil {
					t.Fatalf("terminal commit with deferred outbox reference: %v", err)
				}
				if task.State != store.Merged || task.PRNumber != pr.Number || task.PRURL != pr.URL || task.PendingEffect != "" {
					t.Fatalf("terminal task on commit return = %+v", task)
				}
				events, err := db.AuditEvents(t.Context(), 10)
				if err != nil || len(events) != 1 || events[0].Kind != store.AuditMerge || events[0].Key != mergeKey ||
					events[0].PRNumber != pr.Number || events[0].HeadSHA != head ||
					events[0].Version != store.AuditEventVersion || events[0].Evidence != "{}" {
					t.Fatalf("outbox on commit return = %+v, %v", events, err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				db, err = store.Open(path, 100)
				if err != nil {
					t.Fatal(err)
				}
				saved, err := db.Task(t.Context(), task.ID)
				if err != nil || saved.State != store.Merged || saved.PRNumber != pr.Number || saved.PRURL != pr.URL ||
					saved.PendingEffect != "" {
					t.Fatalf("reopened terminal task = %+v, %v", saved, err)
				}
				if events, err = db.AuditEvents(t.Context(), 10); err != nil || len(events) != 1 {
					t.Fatalf("outbox after reopen = %+v, %v", events, err)
				}
				dropMergedAudit(t, db)
				// Synchronous bounded drain: the fake POST cancels the ctx, and
				// the claim already retired the row before that POST ran.
				attempts, posted := 0, ""
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				drain := audit.NewPublisher(db, auditCommentEndpoint(func(_ context.Context, got config.Repo, issue int, body string) (github.Comment, error) {
					attempts++
					posted = body
					if got.Repo != task.Repo || issue != task.IssueNumber {
						t.Errorf("reopened POST target = %s#%d", got.Repo, issue)
					}
					cancel()
					if tc.failPost {
						return github.Comment{}, errors.New("synthetic outbound failure")
					}
					return github.Comment{ID: 42}, nil
				}), nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
				drain.Run(ctx)
				cancel()
				if attempts != 1 {
					t.Fatalf("reopened drain made %d POST attempts, want exactly one", attempts)
				}
				if !strings.HasSuffix(strings.TrimSpace(posted), audit.MarkerLine(task.ID, store.AuditMerge, mergeKey)) {
					t.Fatalf("reopened POST did not carry the merge marker: %q", posted)
				}
				if rows, err := db.AuditEvents(t.Context(), 10); err != nil || len(rows) != 0 {
					t.Fatalf("outbox after the single POST = %+v, %v", rows, err)
				}
				// The durable claim suppresses re-enqueue after a further reopen.
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				db, err = store.Open(path, 100)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Change(t.Context(), func(tx *store.Tx) error {
					return tx.EnqueueAuditEvent(store.AuditEvent{TaskID: task.ID, Kind: store.AuditMerge,
						Key: mergeKey, PRNumber: pr.Number, HeadSHA: head, Evidence: "{}", Version: store.AuditEventVersion})
				}); err != nil {
					t.Fatal(err)
				}
				if rows, err := db.AuditEvents(t.Context(), 10); err != nil || len(rows) != 0 {
					t.Fatalf("re-enqueued attempted identity = %+v, %v", rows, err)
				}
			})
		}
	})

	t.Run("best-effort-audit-failure-keeps-task-progress", func(t *testing.T) {
		const secret = "syntheticMergeAuditCredential"
		for _, tc := range []struct {
			name      string
			fixture   string
			head      string
			wantCause string
		}{
			{name: "invalid-head", head: "not-a-valid-head", wantCause: "invalid audit merge metadata"},
			{name: "failed-insert", head: head, wantCause: "fixture insert rejected",
				fixture: "CREATE TRIGGER reject_merge_audit AFTER INSERT ON audit_events " +
					"BEGIN SELECT RAISE(FAIL, 'fixture insert rejected Authorization: Bearer " + secret + "'); END"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				task := seed(t, db)
				if tc.fixture != "" {
					if err := db.Change(t.Context(), func(tx *store.Tx) error {
						_, err := tx.Exec(tc.fixture)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				var logs bytes.Buffer
				previous := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
				t.Cleanup(func() { slog.SetDefault(previous) })
				engine := &Engine{Store: db}
				failing := pr
				failing.HeadSHA = tc.head
				if err := engine.commitMergedTask(t.Context(), &task, failing); err != nil {
					t.Fatalf("a local audit failure must not fail the merge: %v", err)
				}
				if task.State != store.Merged || task.PendingEffect != "" {
					t.Fatalf("merge did not stay durable: %+v", task)
				}
				if rows, err := db.AuditEvents(t.Context(), 10); err != nil || len(rows) != 0 {
					t.Fatalf("failed audit left partial outbox rows: %+v, %v", rows, err)
				}
				out := logs.String()
				if !strings.Contains(out, "audit enqueue failed") || !strings.Contains(out, "milestone=merge") ||
					!strings.Contains(out, tc.wantCause) || strings.Contains(out, secret) {
					t.Fatal("enqueue warning lost the safe cause or leaked the fixture credential")
				}
			})
		}
	})

	t.Run("cas-conflict-rolls-back-merge-and-audit", func(t *testing.T) {
		db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		stale := seed(t, db)
		attempts := make(chan struct{}, 4)
		engine := &Engine{Store: db, Publisher: audit.NewPublisher(db,
			auditCommentEndpoint(func(context.Context, config.Repo, int, string) (github.Comment, error) {
				attempts <- struct{}{}
				return github.Comment{ID: 44}, nil
			}), nil, nil)}
		if _, err := db.UpdateTask(t.Context(), stale.ID, store.Running, func(current *store.Task) error {
			current.ReconcileReason = "重新入队后再核对"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := engine.commitMergedTask(t.Context(), &stale, pr); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("stale snapshot must fail the CAS, got %v", err)
		}
		current, err := db.Task(t.Context(), stale.ID)
		if err != nil || current.State != store.Running || current.PendingEffect != "" {
			t.Fatalf("conflicting task must stay untouched: %+v, %v", current, err)
		}
		if rows, err := db.AuditEvents(t.Context(), 10); err != nil || len(rows) != 0 {
			t.Fatalf("conflicting transition must not enqueue: %+v, %v", rows, err)
		}
		if len(attempts) != 0 {
			t.Fatal("conflicting transition must not reach the transport")
		}
	})
}

func TestDeliveryReplayFrozenBaseChangeWithAncestry(t *testing.T) {
	f := newStrictFixture(t, "manual")
	frozen := f.originBase()
	head := f.commitCandidate("candidate already contains new base")
	f.seedPR17()
	f.host.frozenBase = frozen
	f.git(f.origin, "update-ref", "refs/heads/main", head, frozen)
	intent := "update_pr_body:" + head
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber, task.PRURL = strictIssueBranch, 17, f.host.pr.URL
		task.PRBody, task.ReviewedBaseSHA, task.ReviewRounds = "Body to replay", frozen, 2
		task.PendingEffect = intent
	})
	task := f.claimQueued()
	task, err := f.db.UpdateTask(f.ctx, task.ID, store.Running, func(t *store.Task) error {
		t.ReconcileAction = "resume"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.engine.recoverEffect(f.ctx, &task, f.repo); err != nil {
		t.Fatal(err)
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil || current.State != store.Running || current.PendingEffect != "" ||
		current.ReconcileAction != "" || current.ReviewedBaseSHA != "" || current.ReviewRounds != 2 ||
		current.BaseDriftRounds != 1 || current.PRNumber != 17 || f.host.bodyEdits != 0 {
		t.Fatalf("replay did not retire the stale frozen intent: task=%+v body edits=%d err=%v", current, f.host.bodyEdits, err)
	}
	mail, err := f.db.PendingActorMessages(f.ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(mail) != 1 || mail[0].Kind != store.MailboxBaseBranchStale {
		t.Fatalf("drift mailbox = %+v, error = %v", mail, err)
	}
}
