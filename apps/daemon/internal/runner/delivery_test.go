package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/recovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type fakePRHost struct {
	branchHead func(string) string
	pr         merge.PullRequest
	published  int
	bodyEdits  int
	merged     int
	loseEdit   bool
	loseMerge  bool
	failChecks bool
	issueState string
	issueIsPR  bool
}

func (h *fakePRHost) GetIssue(_ context.Context, r config.Repo, _ string) (discovery.Issue, error) {
	state := h.issueState
	if state == "" {
		state = "open"
	}
	return discovery.Issue{Repo: r.Repo, Number: 1, Title: "Update docs", State: state,
		IsPullRequest: h.issueIsPR}, nil
}

func (h *fakePRHost) GetPR(_ context.Context, _ config.Repo, _ int) (merge.PullRequest, error) {
	actual := h.pr
	actual.HeadSHA = h.branchHead(actual.HeadBranch)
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
	h.pr.Number, h.pr.HeadBranch, h.pr.BaseBranch = 17, head, repo.BaseBranch
	h.pr.URL, h.pr.State, h.pr.ChecksGreen = "https://example.test/pull/17", "open", !h.failChecks
	h.pr.Title, h.pr.Body = title, body
	return h.GetPR(ctx, repo, h.pr.Number)
}

func (h *fakePRHost) UpdatePRBody(_ context.Context, _ config.Repo, number int, body string) error {
	if number != h.pr.Number {
		return fmt.Errorf("PR body edit targets another PR")
	}
	h.pr.Body = body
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

func (h *fakePRHost) MergePR(ctx context.Context, repo config.Repo, n int, sha string) error {
	current, err := h.GetPR(ctx, repo, n)
	if err != nil || current.HeadSHA != sha || current.State != "open" {
		return fmt.Errorf("merge started without the reviewed open PR")
	}
	h.pr.State = "merged"
	h.merged++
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
	d.events <- SessionEvent{Kind: SessionTurnFinished, Text: result.Text, Usage: result.Usage, Err: err, SessionID: d.sessionID}
	return nil
}

func (d *fixtureLeadDriver) SessionID() string           { return d.sessionID }
func (d *fixtureLeadDriver) Events() <-chan SessionEvent { return d.events }
func (d *fixtureLeadDriver) ProcessInfo() (int, string)  { return 0, "" }
func (d *fixtureLeadDriver) Abort(context.Context) error { return nil }
func (d *fixtureLeadDriver) Close() error                { close(d.events); return nil }

func TestDeliveryLocalGit(t *testing.T) {
	for _, scenario := range []struct {
		name, mode    string
		interruptCall int
		reviewCap     bool
		lostMerge     bool
		asks          bool
		manualRework  bool
		setupRetry    bool
		ciAction      string
		reviewWait    bool
		bodyOnly      bool
		lostBodyEdit  bool
	}{
		{name: "manual-approval", mode: "manual"},
		{name: "manual-feedback-resumes-original-pr", mode: "manual", manualRework: true},
		{name: "auto-if-green", mode: "auto-if-green"},
		{name: "recover-interrupted-lead", mode: "auto-if-green", interruptCall: 1},
		{name: "recover-interrupted-review-rework", mode: "auto-if-green", interruptCall: 2},
		{name: "human-reply-resumes-lead", mode: "auto-if-green", asks: true},
		{name: "setup-failure-waits-and-retries-before-lead", mode: "auto-if-green", setupRetry: true},
		{name: "review-round-limit", mode: "auto-if-green", reviewCap: true},
		{name: "review-wait-resumes-review-without-lead", mode: "auto-if-green", reviewWait: true},
		{name: "pr-description-only-rework", mode: "auto-if-green", bodyOnly: true},
		{name: "reconcile-lost-pr-body-edit-response", mode: "auto-if-green", bodyOnly: true, lostBodyEdit: true},
		{name: "failed-ci-reply-resumes-original-lead", mode: "manual", ciAction: "reply"},
		{name: "failed-ci-can-be-cancelled", mode: "manual", ciAction: "cancel"},
		{name: "reconcile-lost-merge-response", mode: "auto-if-green", lostMerge: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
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
				loseMerge:  scenario.lostMerge, loseEdit: scenario.lostBodyEdit, failChecks: scenario.ciAction != ""}
			db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			repo := config.Repo{Repo: "testorg/project", BaseBranch: "main", MergePolicy: scenario.mode, MaxReviewRounds: 3,
				Roles: config.Roles{Lead: config.Role{Backend: "codex"}, Worker: config.Role{Backend: "pi"}, Reviewer: config.Role{Backend: "claude"}}}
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
			var leadCalls, reviews int
			var cleaned int
			var leadDir string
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
						if leadCalls == 1 && (req.Resume || req.SessionID != "") {
							return Result{}, errors.New("a new Lead incorrectly inherited a session")
						}
						if leadCalls > 1 && (!req.Resume || req.SessionID != leadSession) {
							return Result{}, fmt.Errorf("Lead did not resume its actual session: %+v", req)
						}
						if err := hooks.Session(leadSession); err != nil {
							return Result{}, err
						}
						if scenario.asks && leadCalls == 1 {
							return Result{Text: `{"status":"needs_input","question":"Which outcome is expected?"}`}, nil
						}
						if scenario.asks && !strings.Contains(req.Prompt, "Use the fixed outcome") {
							return Result{}, errors.New("the human answer was not supplied to the resumed Lead")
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
						if scenario.ciAction == "reply" && leadCalls == 2 {
							if !strings.Contains(req.Prompt, "Fix the failing check") {
								return Result{}, errors.New("CI repair instructions did not reach the original Lead")
							}
							patch = "CI repaired\n"
							remote.pr.ChecksGreen = true
						}
						if reviews > 0 {
							patch = "fixed\n"
							if !strings.Contains(req.Prompt, "review verdict") {
								return Result{}, errors.New("the review verdict was not supplied to the resumed Lead")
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
						if remote.pr.Body != expectedBody || !strings.Contains(req.Prompt, "PR Title: Update docs\nPR Body:\n"+expectedBody+"\n\nFrozen base SHA:") {
							return Result{}, errors.New("the delivered PR title and body are missing from the frozen review prompt")
						}
						decision := review.ChangesRequired
						if (reviews > 1 || scenario.ciAction == "reply") && !scenario.reviewCap {
							decision = review.Approve
						}
						if scenario.reviewWait && reviews == 1 {
							decision = review.Wait
						}
						data, err := json.Marshal(map[string]any{"decision": decision, "baseline": head,
							"breakerState": "NORMAL", "scopeAudit": "COMPLETE", "summary": "review verdict",
							"decisionBrief": "Restore the external test service"})
						return Result{Text: string(data)}, err
					}
					return Result{}, fmt.Errorf("unexpected role %s", req.Role.Backend)
				})}
			engine.NewDriver = func(config.Role) (SessionDriver, error) {
				return &fixtureLeadDriver{fake: engine.Agent.(fakeRole), sessionID: leadSession, events: make(chan SessionEvent, 4)}, nil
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
				if scenario.asks && leadCalls == 0 {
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
							_, err := hitl.Apply(ctx, tx, task.ID, "reply", "control_api", []byte(`{"text":"Use the fixed outcome"}`))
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
			final := dispatch()
			if scenario.reviewWait || scenario.lostBodyEdit {
				action, payload := "resume", []byte(nil)
				if scenario.reviewWait {
					attention, err := db.OpenAttention(ctx, final.ID)
					if err != nil || !strings.Contains(attention.Prompt, "Restore the external test service") ||
						final.State != store.NeedsInput || final.ResumeState != store.Reviewing || final.ReviewRounds != 0 ||
						leadCalls != 1 || reviews != 1 || remote.merged != 0 {
						t.Fatalf("WAIT did not pause for a direct review retry: %+v, attention: %+v (%v)", final, attention, err)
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
			if scenario.ciAction != "" {
				attention, err := db.OpenAttention(ctx, final.ID)
				slots, slotsErr := db.ActiveCount(ctx)
				if final.State != store.NeedsInput || final.ResumeState != store.Running || final.PRNumber == 0 ||
					err != nil || !strings.Contains(attention.Prompt, "GitHub CI") || slotsErr != nil || slots != 0 || reviews != 0 {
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
				if _, err := db.OpenAttention(ctx, final.ID); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("CI attention remained open: %v", err)
				}
				if scenario.ciAction == "cancel" {
					if resolved.State != store.Cancelled || remote.merged != 0 {
						t.Fatalf("failed CI was not safely cancelled: %+v", resolved)
					}
					return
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
				final = dispatch()
			}
			wantRounds, wantText := 2, "fixed"
			if scenario.reviewWait {
				wantRounds, wantText = 1, "draft"
				if leadCalls != 1 || reviews != 2 {
					t.Fatalf("WAIT restarted the Lead or skipped a review: %d Lead calls, %d reviews", leadCalls, reviews)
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
			wantCleaned := leadCalls
			if scenario.asks {
				wantCleaned--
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

func TestConfirmMergeClearsSeededReconcileBookkeeping(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	const repoName = "testorg/project"
	const head = "cafebabecafebabecafebabecafebabecafebabe"
	legacyReason := "合并交付阶段暂停，需要核对：legacy merge pause"
	if _, err := db.GetOrStartCursor(ctx, repoName, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repoName, now, []store.Task{{IssueKey: repoName + "#9",
		Repo: repoName, IssueNumber: 9, Title: "legacy bookkeeping", State: store.Merging,
		CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	seeded, _, err := db.Tasks(ctx, store.Filter{Repo: repoName, State: store.Merging})
	if err != nil || len(seeded) != 1 {
		t.Fatalf("seeded merging task: %v (%d)", err, len(seeded))
	}
	if _, err := db.UpdateTask(ctx, seeded[0].ID, store.Merging, func(t *store.Task) error {
		t.Branch = "cv/issue-9"
		t.PRNumber, t.ReviewedSHA = 17, head
		t.BaseDriftRounds = 2
		t.PendingEffect = "merge:" + head
		t.ReconcileReason, t.ReconcileAction = legacyReason, "resume"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, seeded[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	pr := merge.PullRequest{Number: 17, State: "merged", HeadSHA: head, HeadBranch: task.Branch,
		URL: "https://example.test/pull/17"}
	engine := &Engine{Store: db}

	// The merge/attention guard must reject a snapshot that does not confirm
	// the merged reviewed head and leave the seeded bookkeeping untouched.
	unmerged := pr
	unmerged.State = "open"
	if err := engine.confirmMerge(ctx, &task, unmerged); err == nil {
		t.Fatal("confirmMerge accepted an unmerged PR snapshot")
	}
	guarded, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if guarded.State != store.Merging || guarded.PendingEffect != "merge:"+head ||
		guarded.ReconcileReason != legacyReason || guarded.ReconcileAction != "resume" {
		t.Fatalf("guard mutated the seeded task: %+v", guarded)
	}

	if err := engine.confirmMerge(ctx, &task, pr); err != nil {
		t.Fatalf("confirmMerge: %v", err)
	}
	// ReconcileAction is not JSON-serialized, so this is a SQLite read-back
	// of the persisted row, not a check of the in-memory copy.
	stored, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.Merged || stored.PRURL != pr.URL || stored.PendingEffect != "" ||
		stored.ReconcileReason != "" || stored.ReconcileAction != "" || stored.BaseDriftRounds != 0 {
		t.Fatalf("merged task retained stale bookkeeping: %+v", stored)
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
		f.seedQueuedTask(func(t *store.Task) {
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
		f.seedQueuedTask(func(t *store.Task) {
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
		final, err := f.db.Task(f.ctx, f.taskID)
		if err != nil {
			t.Fatal(err)
		}
		if final.ReviewedSHA != head || final.ReviewedBaseSHA != f.originBase() {
			t.Fatalf("recovery did not merge with a backfilled baseline: reviewed=%s want=%s base=%q",
				final.ReviewedSHA, head, final.ReviewedBaseSHA)
		}
	})
}

func TestInitialDeliveryChecksBranchOnce(t *testing.T) {
	f := newStrictFixture(t, "manual")
	final := f.dispatch()
	if final.State != store.ReadyToMerge || f.host.published != 1 ||
		f.host.findsAtCreate != 1 || f.host.branchReads != 1 {
		t.Fatalf("initial delivery read counts: state=%s creates=%d lookups before create=%d branch reads=%d",
			final.State, f.host.published, f.host.findsAtCreate, f.host.branchReads)
	}
}

func TestResumeDeliveryEffects(t *testing.T) {
	for _, tc := range []struct {
		name, effect, action, wantReason        string
		remoteBranch, existingPR, bodyLanded    bool
		occupied, staleBase, movedHead, movedPR bool
		wantCreates, wantEdits                  int
	}{
		{name: "push absent", effect: "push", wantCreates: 1},
		{name: "push landed", effect: "push", remoteBranch: true, wantCreates: 1},
		{name: "push externally occupied", effect: "push", occupied: true, wantReason: "different commit now occupies"},
		{name: "push local HEAD moved", effect: "push", movedHead: true, wantReason: "local HEAD differs"},
		{name: "push stale base", effect: "push", staleBase: true},
		{name: "create absent", effect: "create_pr", remoteBranch: true, wantCreates: 1},
		{name: "create branch absent with stale base", effect: "create_pr", staleBase: true, wantReason: "did not confirm the pushed branch"},
		{name: "create stale base", effect: "create_pr", remoteBranch: true, staleBase: true},
		{name: "create landed but body missing after base advances", effect: "create_pr", remoteBranch: true, existingPR: true, staleBase: true},
		{name: "create landed and normalized after base advances", effect: "create_pr", remoteBranch: true, existingPR: true, staleBase: true, bodyLanded: true},
		{name: "create landed and normalized", effect: "create_pr", remoteBranch: true, existingPR: true, bodyLanded: true},
		{name: "create landed with wrong identity", effect: "create_pr", remoteBranch: true, existingPR: true, movedPR: true, wantReason: "PR identity"},
		{name: "body missing", effect: "update_pr_body", remoteBranch: true, existingPR: true, wantEdits: 1},
		{name: "body missing with historical action", effect: "update_pr_body", action: "resolve_unmerged", remoteBranch: true, existingPR: true, wantEdits: 1},
		{name: "body missing after base advances", effect: "update_pr_body", remoteBranch: true, existingPR: true, staleBase: true},
		{name: "body landed and normalized", effect: "update_pr_body", remoteBranch: true, existingPR: true, bodyLanded: true},
		{name: "body PR retargeted", effect: "update_pr_body", remoteBranch: true, existingPR: true, movedPR: true, wantReason: "PR identity"},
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
				ws, err := f.engine.Worktrees.Prepare(f.ctx, f.repo, 1)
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
			f.seedQueuedTask(func(task *store.Task) {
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
			action := tc.action
			if action == "" {
				action = "resume"
			}
			f.hitl(action, "")
			task := f.claimQueued()
			err := f.engine.runPhase(f.ctx, &task, f.repo)
			if f.host.published != tc.wantCreates || f.host.bodyEdits != tc.wantEdits {
				t.Fatalf("writes: creates=%d edits=%d, want %d and %d", f.host.published, f.host.bodyEdits, tc.wantCreates, tc.wantEdits)
			}
			if f.host.published > 0 && f.host.findsAtCreate == 0 {
				t.Fatal("created a PR without looking up its branch")
			}
			stored, storeErr := f.db.Task(f.ctx, task.ID)
			if storeErr != nil {
				t.Fatal(storeErr)
			}
			if tc.staleBase && tc.wantReason == "" && !tc.bodyLanded {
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
			if stored.ReviewedBaseSHA != frozen {
				t.Fatalf("frozen baseline changed: %+v", stored)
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
			f.seedQueuedTask(func(task *store.Task) {
				task.State = store.Merging
				task.Branch, task.PRNumber = strictIssueBranch, 17
				task.ReviewedSHA, task.ApprovedSHA, task.ReviewedBaseSHA = head, head, f.originBase()
				task.PendingEffect = "merge:" + head
			})
			if err := recovery.Startup(f.ctx, f.db); err != nil {
				t.Fatal(err)
			}
			f.hitl("resume", "")
			final := f.dispatch()
			if final.State != store.Reconcile || final.PendingEffect != "merge:"+head ||
				!strings.Contains(final.ReconcileReason, "/retry-merge") || strings.Contains(final.ReconcileReason, "resolve_unmerged") ||
				f.host.mergeCalls != 0 {
				t.Fatalf("resume must check without merging: task=%+v merge calls=%d", final, f.host.mergeCalls)
			}
			if moved {
				f.commitCandidate("external change")
			}
			f.hitl("resolve_unmerged", "")
			final = f.dispatch()
			if moved {
				if final.State != store.Reconcile || !strings.Contains(final.ReconcileReason, "PR moved") || f.host.mergeCalls != 0 {
					t.Fatalf("explicit retry ignored PR movement: task=%+v merge calls=%d", final, f.host.mergeCalls)
				}
			} else if final.State != store.Merged || final.PendingEffect != "" || f.host.mergeCalls != 1 {
				t.Fatalf("explicit retry did not merge once: task=%+v merge calls=%d", final, f.host.mergeCalls)
			}
		})
	}
}

type prBodyTestHost struct {
	GitHub
	get  func(context.Context, config.Repo, int) (merge.PullRequest, error)
	edit func(context.Context, config.Repo, int, string) error
}

func (h prBodyTestHost) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return h.get(ctx, repo, number)
}

func (h prBodyTestHost) UpdatePRBody(ctx context.Context, repo config.Repo, number int, body string) error {
	return h.edit(ctx, repo, number, body)
}

func TestPRBodyWriteReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name, failure, events, wantError string
		succeedAt, landAt                int
		alterRead                        func(*merge.PullRequest) error
		cancel                           bool
	}{
		{name: "network error and landed write", failure: "connection reset by peer", events: "write read", landAt: 1},
		{name: "transient 503 verified still needed", failure: "HTTP 503", events: "write read write read", succeedAt: 2},
		{name: "499 exhaustion", failure: "HTTP 499", events: "write read write read write read", wantError: "HTTP 499"},
		{name: "499 landed on third failed response", failure: "HTTP 499", events: "write read write read write read", landAt: 3},
		{name: "403", failure: "HTTP 403", events: "write", wantError: "HTTP 403"},
		{name: "404", failure: "HTTP 404", events: "write", wantError: "HTTP 404"},
		{name: "422", failure: "HTTP 422", events: "write", wantError: "HTTP 422"},
		{name: "read fails", failure: "HTTP 502", events: "write read", wantError: "PR read failed: fixture read failure", alterRead: func(_ *merge.PullRequest) error {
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
		{name: "cancellation during retry wait", failure: "HTTP 499", events: "write", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrictFixture(t, "manual")
			const head = "candidate"
			f.seedQueuedTask(func(task *store.Task) {
				task.Branch, task.PRBody, task.PRNumber = strictIssueBranch, "New body\n\n- Tests passed", 17
			})
			task := f.claimQueued()
			pr := merge.PullRequest{Number: task.PRNumber, URL: "https://github.com/testorg/project/pull/17",
				HeadSHA: head, HeadBranch: task.Branch, BaseBranch: f.repo.BaseBranch, State: "open", Body: "Old body"}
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
			writes := 0
			f.engine.GitHub = prBodyTestHost{
				get: func(_ context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
					if repo.Repo != f.repo.Repo || number != task.PRNumber {
						t.Fatalf("read used wrong PR identity: %s #%d", repo.Repo, number)
					}
					events = append(events, "read")
					actual := pr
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
					if tc.cancel {
						timer := time.AfterFunc(20*time.Millisecond, cancel)
						t.Cleanup(func() { timer.Stop() })
					}
					return writeErr
				},
			}
			err := f.engine.syncPRBody(ctx, &task, f.repo, pr, head)
			if got := strings.Join(events, " "); got != tc.events {
				t.Fatalf("calls = %q, want %q (err=%v)", got, tc.events, err)
			}
			switch {
			case tc.cancel:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation, got %v", err)
				}
			case tc.wantError != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || !strings.Contains(err.Error(), tc.failure) ||
					!strings.Contains(err.Error(), "[REDACTED]") || strings.Contains(err.Error(), "ghp_secretFixture") ||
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
