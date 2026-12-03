package runner

// Strict baseline gates (daemon.md §6.3–§6.4):
//   - Done Gate: before entering review, the task branch must contain the
//     latest origin/<base_branch>; otherwise the PR delivery is withheld and
//     the Lead receives a base_branch_stale payload with the new head.
//   - APPROVE Gate: an approval is only applied when the live origin base
//     still equals the frozen reviewed_base_sha; a stale approval is rejected
//     and never reaches approval or merge.
//   - Merge Gate: during the manual approval wait, origin base drift invalidates
//     the approval; the merge endpoint must not be called for the stale candidate.
//   - Anti-livelock: consecutive Done drifts are counted in base_drift_rounds
//     (independent of ReviewRounds) and pause for a human at the limit.
//
// These tests exercise the real Engine with a local bare origin and a PR host
// whose BaseSHA always reflects the real current origin (read via git).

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
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// strictPRHost is a PR host whose BaseSHA/HeadSHA are always read from the
// local bare origin, so an origin advance is immediately observable.
type strictPRHost struct {
	t      *testing.T
	origin string
	git    func(dir string, args ...string) string

	pr merge.PullRequest
	// frozenBase, when non-empty, makes GetPR report this stale BaseSHA
	// instead of the live origin head (a fake stand-in for a PR host that
	// caches a stale base). Cleared on Lead resync.
	frozenBase string

	published  int
	bodyEdits  int
	mergeCalls int // MergePR invocations, including refused ones
	merged     int
}

func (h *strictPRHost) branchHead(branch string) string {
	return h.git(h.origin, "rev-parse", "refs/heads/"+branch)
}

func (h *strictPRHost) GetIssue(_ context.Context, r config.Repo, _ string) (discovery.Issue, error) {
	return discovery.Issue{Repo: r.Repo, Number: 1, Title: "Update docs", State: "open"}, nil
}

func (h *strictPRHost) GetPR(_ context.Context, _ config.Repo, _ int) (merge.PullRequest, error) {
	pr := h.pr
	pr.HeadSHA = h.branchHead(pr.HeadBranch)
	pr.BaseSHA = h.branchHead(pr.BaseBranch)
	if h.frozenBase != "" {
		pr.BaseSHA = h.frozenBase
	}
	return pr, nil
}

func (h *strictPRHost) FindPR(_ context.Context, _ config.Repo, _ string) (merge.PullRequest, bool, error) {
	if h.pr.Number == 0 {
		return h.pr, false, nil
	}
	pr, err := h.GetPR(context.Background(), config.Repo{}, h.pr.Number)
	return pr, true, err
}

func (h *strictPRHost) CreatePR(_ context.Context, repo config.Repo, head, title, body string) (merge.PullRequest, error) {
	h.published++
	h.pr.Number, h.pr.HeadBranch, h.pr.BaseBranch = 17, head, repo.BaseBranch
	h.pr.URL, h.pr.State, h.pr.ChecksGreen = "https://example.test/pull/17", "open", true
	h.pr.Title, h.pr.Body = title, body
	return h.GetPR(context.Background(), repo, h.pr.Number)
}

func (h *strictPRHost) UpdatePRBody(_ context.Context, _ config.Repo, number int, body string) error {
	if number != h.pr.Number {
		return fmt.Errorf("PR body edit targets another PR")
	}
	h.pr.Body = body
	h.bodyEdits++
	return nil
}

func (h *strictPRHost) GetBranchSHA(_ context.Context, _ config.Repo, branch string) (string, bool, error) {
	sha := h.branchHead(branch)
	return sha, sha != "", nil
}

func (h *strictPRHost) MergePR(_ context.Context, repo config.Repo, n int, sha string) error {
	h.mergeCalls++
	current, err := h.GetPR(context.Background(), repo, n)
	if err != nil || current.HeadSHA != sha || current.State != "open" {
		return fmt.Errorf("merge started without the reviewed open PR")
	}
	h.pr.State = "merged"
	h.merged++
	return nil
}

type strictObs struct {
	leadCalls, reviews, published int
	originBase                    string
	candidateHead                 string
	reviewDir                     string
	candidateContainsBase         bool
	baseDriftRounds               int
	reviewRounds                  int
}

type strictFixture struct {
	t      *testing.T
	ctx    context.Context
	root   string
	origin string
	editor string
	git    func(dir string, args ...string) string

	host   *strictPRHost
	db     *store.Store
	engine *Engine
	repo   config.Repo

	leadCalls int
	reviews   int
	prompts   []string
	leadDir   string
	taskID    string

	// driftOnLead returns true when the Lead's nth call should advance
	// origin/<base> before reporting done.
	driftOnLead func(call int) bool
	// driftOnReview returns true when the reviewer's nth call should advance
	// origin/<base> before approving.
	driftOnReview func(call int) bool
	// freezeOnReview freezes the fake PR host's reported BaseSHA at the
	// pre-drift value during the reviewer's nth call (before driftOnReview
	// advances origin), so the APPROVE observation sees a lying host.
	freezeOnReview func(call int) bool
	obs            []strictObs
}

func (f *strictFixture) advanceOrigin(label string) {
	f.t.Helper()
	file := filepath.Join(f.editor, fmt.Sprintf("base-%s.txt", label))
	if err := os.WriteFile(file, []byte(label+"\n"), 0600); err != nil {
		f.t.Fatal(err)
	}
	f.git(f.editor, "add", ".")
	f.git(f.editor, "commit", "-m", "base advance "+label)
	f.git(f.editor, "push", "origin", "main")
}

func (f *strictFixture) originBase() string { return f.host.branchHead("main") }

// syncBase mirrors what a real Lead must do when told the base is stale:
// merge the newest origin base into its main worktree task branch.
func (f *strictFixture) syncBase() {
	f.t.Helper()
	f.git(f.leadDir, "fetch", "origin", "main")
	f.git(f.leadDir, "merge", "--no-edit", "FETCH_HEAD")
}

func newStrictFixture(t *testing.T, mode string) *strictFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	f := &strictFixture{t: t, ctx: ctx}
	root := t.TempDir()
	f.root = root
	seed := filepath.Join(root, "seed")
	origin := filepath.Join(root, "origin.git")
	f.origin = origin
	git := func(where string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = where
		cmd.Env = append(os.Environ(), "HOME="+root,
			"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.test",
			"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.test")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	f.git = git
	gitOK := func(where string, args ...string) bool {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = where
		cmd.Env = append(os.Environ(), "HOME="+root)
		return cmd.Run() == nil
	}
	git(root, "init", "-b", "main", seed)
	if err := os.WriteFile(filepath.Join(seed, "readme.txt"), []byte("seed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(seed, "add", ".")
	git(seed, "commit", "-m", "seed")
	git(root, "clone", "--bare", seed, origin)
	editor := filepath.Join(root, "editor")
	git(root, "clone", origin, editor)
	f.editor = editor
	configText := fmt.Sprintf("[url %q]\n\tinsteadOf = https://github.com/testorg/project.git\n", origin)
	if err := os.WriteFile(filepath.Join(root, ".gitconfig"), []byte(configText), 0600); err != nil {
		t.Fatal(err)
	}
	f.host = &strictPRHost{t: t, origin: origin, git: git,
		pr: merge.PullRequest{BaseSHA: git(origin, "rev-parse", "refs/heads/main")}}
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f.db = db
	f.repo = config.Repo{Repo: "testorg/project", BaseBranch: "main", MergePolicy: mode, MaxReviewRounds: 3,
		Roles: config.Roles{Lead: config.Role{Backend: "codex"}, Worker: config.Role{Backend: "pi"}, Reviewer: config.Role{Backend: "claude"}}}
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
	f.engine = &Engine{Store: db, GitHub: f.host, Worktrees: workspace, Guard: merge.New(f.host),
		SkillsDir: filepath.Dir(skills), LogRoot: filepath.Join(root, "logs"),
		CIPollInterval: time.Millisecond, CIWaitLimit: 5 * time.Second,
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return f.repo, nil },
		TaskEnvironment: func(_ context.Context, task store.Task, ws Workspace, ctl *TaskController) (map[string]string, func() error, error) {
			if ws.Dir == "" || ctl == nil {
				return nil, nil, fmt.Errorf("Lead environment received an invalid run")
			}
			return map[string]string{"FIXTURE_LEAD_RUN": "registered", "FIXTURE_TASK_ID": task.ID}, func() error { return nil }, nil
		},
		Agent: fakeRole(func(_ context.Context, req AgentRequest, hooks Hooks) (Result, error) {
			switch req.Role.Backend {
			case "codex":
				f.leadCalls++
				f.leadDir = req.WorkDir
				f.prompts = append(f.prompts, req.Prompt)
				if req.ReadOnly || req.WorkDir == "" || req.Env["FIXTURE_LEAD_RUN"] == "" {
					return Result{}, errors.New("Lead does not have a writable checkout and worker environment")
				}
				if f.leadCalls == 1 && (req.Resume || req.SessionID != "") {
					return Result{}, errors.New("a new Lead incorrectly inherited a session")
				}
				if f.leadCalls > 1 && (!req.Resume || req.SessionID != leadSession) {
					return Result{}, fmt.Errorf("Lead did not resume its actual session: %+v", req)
				}
				if err := hooks.Session(leadSession); err != nil {
					return Result{}, err
				}
				path := filepath.Join(req.WorkDir, "readme.txt")
				patch := "draft\n"
				if f.reviews > 0 {
					patch = "fixed\n"
				}
				verdict := leadResult{Status: "done", Summary: "Lead completed and tested the change",
					PRBody: "## 修改说明\n\nFixture body"}
				data, err := json.Marshal(verdict)
				if err != nil {
					return Result{}, err
				}
				// The fixture Lead obeys a base_branch_stale instruction before
				// reporting done again (the daemon cannot do the merge for it).
				if f.leadCalls > 1 {
					f.host.frozenBase = "" // fake override clears on Lead resync
					f.syncBase()
				}
				// An external base advance lands AFTER the Lead's last base sync,
				// so the gate sees a genuinely stale candidate when it inspects
				// origin at done time. On the first call this preserves the
				// original behavior (sync is skipped anyway).
				if f.driftOnLead != nil && f.driftOnLead(f.leadCalls) {
					f.advanceOrigin(fmt.Sprintf("drift-lead-%d", f.leadCalls))
				}
				return Result{Text: string(data)}, os.WriteFile(path, []byte(patch), 0600)
			case "claude":
				f.reviews++
				if req.ReadOnly || req.Resume || req.WorkDir == f.leadDir {
					return Result{}, errors.New("review must be an independent writable session")
				}
				head := git(req.WorkDir, "rev-parse", "HEAD")
				if head != f.host.branchHead(f.host.pr.HeadBranch) ||
					git(req.WorkDir, "rev-parse", "--abbrev-ref", "HEAD") != "HEAD" {
					return Result{}, errors.New("review worktree does not have the exact detached candidate")
				}
				containsBase := gitOK(req.WorkDir, "merge-base", "--is-ancestor", "origin/main", "HEAD")
				baseDriftRounds, reviewRounds := 0, 0
				if task, err := f.db.Task(f.ctx, f.taskID); err == nil {
					baseDriftRounds, reviewRounds = task.BaseDriftRounds, task.ReviewRounds
				}
				f.obs = append(f.obs, strictObs{leadCalls: f.leadCalls, reviews: f.reviews,
					published: f.host.published, originBase: f.originBase(),
					candidateHead: head, reviewDir: req.WorkDir, candidateContainsBase: containsBase,
					baseDriftRounds: baseDriftRounds, reviewRounds: reviewRounds})
				if err := os.WriteFile(filepath.Join(req.WorkDir, "fixture.tsbuildinfo"), []byte("typecheck cache"), 0600); err != nil {
					return Result{}, err
				}
				if f.freezeOnReview != nil && f.freezeOnReview(f.reviews) {
					f.host.frozenBase = f.originBase()
				}
				if f.driftOnReview != nil && f.driftOnReview(f.reviews) {
					f.advanceOrigin(fmt.Sprintf("drift-review-%d", f.reviews))
				}
				data, err := json.Marshal(map[string]any{"decision": review.Approve, "baseline": head,
					"breakerState": "NORMAL", "scopeAudit": "COMPLETE", "summary": "review verdict",
					"decisionBrief": "Restore the external test service"})
				return Result{Text: string(data)}, err
			}
			return Result{}, fmt.Errorf("unexpected role %s", req.Role.Backend)
		})}
	f.engine.NewDriver = func(config.Role) (SessionDriver, error) {
		return &fixtureLeadDriver{fake: f.engine.Agent.(fakeRole), sessionID: leadSession, events: make(chan SessionEvent, 4)}, nil
	}
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, f.repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, f.repo.Repo, now, []store.Task{{IssueKey: f.repo.Repo + "#1", Repo: f.repo.Repo,
		IssueNumber: 1, Title: "Update docs", State: store.Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	return f
}

// dispatch claims and runs the task, re-admitting whenever the implementation
// parks it back in queued between gate retries.
func (f *strictFixture) dispatch() store.Task {
	f.t.Helper()
	limits := []string{f.repo.Repo}
	for i := 0; i < 8; i++ {
		task, found, err := f.db.Claim(f.ctx, 1, limits)
		if err != nil || !found {
			f.t.Fatalf("claim: %v %v", found, err)
		}
		f.taskID = task.ID
		if err := f.engine.Run(f.ctx, task); err != nil {
			f.t.Fatalf("engine run: %v", err)
		}
		final, err := f.db.Task(f.ctx, task.ID)
		if err != nil {
			f.t.Fatal(err)
		}
		if final.State != store.Queued {
			return final
		}
	}
	f.t.Fatal("task kept returning to queued without progressing")
	return store.Task{}
}

func (f *strictFixture) hitl(action, text string) store.Task {
	f.t.Helper()
	var payload []byte
	if text != "" {
		payload = []byte(fmt.Sprintf(`{"text":%q}`, text))
	}
	var final store.Task
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		var err error
		final, err = hitl.Apply(f.ctx, tx, f.taskID, action, "control_api", payload)
		return err
	}); err != nil {
		f.t.Fatalf("hitl %s: %v", action, err)
	}
	return final
}

func requireNoPRYet(t *testing.T, f *strictFixture, final store.Task, why string) {
	t.Helper()
	if f.host.published != 0 || f.host.merged != 0 || final.PRNumber != 0 {
		t.Fatalf("%s: PR was delivered despite a stale baseline: published=%d merged=%d task=%+v",
			why, f.host.published, f.host.merged, final)
	}
}

// TestStrictBaseGateDoneGate covers the pre-review gate: an origin base
// advance during the Lead turn must withhold the PR delivery, notify the Lead
// with base_branch_stale (carrying the new head), and only deliver after the
// Lead merged the newest base. A normal no-drift path is included.
func TestStrictBaseGateDoneGate(t *testing.T) {
	t.Run("normal-path", func(t *testing.T) {
		f := newStrictFixture(t, "auto-if-green")
		f.driftOnLead = func(int) bool { return false }
		final := f.dispatch()
		if final.State != store.Merged || f.host.published != 1 || f.host.merged != 1 ||
			f.leadCalls != 1 || f.reviews != 1 || final.ReviewRounds != 1 {
			t.Fatalf("normal path broken: state=%s published=%d merged=%d lead=%d reviews=%d rounds=%d",
				final.State, f.host.published, f.host.merged, f.leadCalls, f.reviews, final.ReviewRounds)
		}
		if final.ReviewedBaseSHA != f.originBase() {
			t.Fatalf("frozen base %q does not match the real origin base %q", final.ReviewedBaseSHA, f.originBase())
		}
	})
	t.Run("base-advanced-during-lead-turn", func(t *testing.T) {
		f := newStrictFixture(t, "auto-if-green")
		f.driftOnLead = func(call int) bool { return call == 1 }
		final := f.dispatch()
		staleBase := f.originBase()
		// The first done must not have delivered any PR: no create/update call.
		if f.host.published != 1 || f.host.merged != 1 {
			t.Fatalf("strict Done Gate did not withhold the stale candidate and then deliver after sync: published=%d merged=%d",
				f.host.published, f.host.merged)
		}
		if f.leadCalls != 2 {
			t.Fatalf("Lead was not redelivered after the stale baseline: lead calls=%d", f.leadCalls)
		}
		if !strings.Contains(f.prompts[1], "base_branch_stale") || !strings.Contains(f.prompts[1], staleBase) {
			t.Fatalf("Lead prompt after the gate lacks base_branch_stale + new head %s: %.400q", staleBase, f.prompts[1])
		}
		if len(f.obs) == 0 {
			t.Fatal("review never ran")
		}
		first := f.obs[0]
		if first.baseDriftRounds != 1 || first.reviewRounds != 0 {
			t.Fatalf("first review ran with wrong gate counters: drift=%d rounds=%d", first.baseDriftRounds, first.reviewRounds)
		}
		if first.leadCalls != 2 || first.published != 1 || !first.candidateContainsBase {
			t.Fatalf("first review ran against an unsynced candidate or an early PR: %+v", first)
		}
		if final.State != store.Merged || final.ReviewRounds != 1 || f.reviews != 1 {
			t.Fatalf("synced delivery did not complete a proper review/merge: state=%s rounds=%d reviews=%d",
				final.State, final.ReviewRounds, f.reviews)
		}
	})
}

// TestStrictBaseGateApproveGate covers the post-review gate: origin advances
// during the reviewer turn, before APPROVE. The stale verdict must never
// reach approval or merge; the Lead is redelivered and the rejected verdict
// must not count as a review round. The second variant models a PR host
// whose GetPR reports a frozen stale BaseSHA at the APPROVE observation even
// though the real origin advanced: the gate must still reject, and the fake
// freeze clears on the Lead resync so recovery uses the dynamic real origin.
func TestStrictBaseGateApproveGate(t *testing.T) {
	t.Run("origin-advances-during-review", func(t *testing.T) {
		f := newStrictFixture(t, "auto-if-green")
		f.driftOnLead = func(int) bool { return false }
		f.driftOnReview = func(call int) bool { return call == 1 }
		final := f.dispatch()
		staleBase := f.originBase()
		if f.host.merged != 1 || f.host.mergeCalls != 1 || final.State != store.Merged {
			t.Fatalf("stale approval did not trigger strict rejection + recovery: state=%s merged=%d merge calls=%d task=%+v",
				final.State, f.host.merged, f.host.mergeCalls, final)
		}
		if f.leadCalls != 2 {
			t.Fatalf("Lead was not redelivered after the stale approval: lead calls=%d", f.leadCalls)
		}
		if !strings.Contains(f.prompts[1], "base_branch_stale") || !strings.Contains(f.prompts[1], staleBase) {
			t.Fatalf("Lead prompt after the APPROVE gate lacks base_branch_stale + new head %s: %.400q", staleBase, f.prompts[1])
		}
		if f.reviews != 2 {
			t.Fatalf("independent review was not rerun after the base sync: reviews=%d", f.reviews)
		}
		if final.State != store.Merged {
			t.Fatalf("task did not recover to merged after the re-review: %+v", final)
		}
		if final.ReviewRounds != 1 {
			t.Fatalf("the rejected stale verdict consumed a review round: rounds=%d", final.ReviewRounds)
		}
		if final.ReviewedBaseSHA != staleBase {
			t.Fatalf("frozen base %q is not the real current origin base %q", final.ReviewedBaseSHA, staleBase)
		}
		if len(f.obs) != 2 || f.obs[0].leadCalls != 1 || f.obs[1].leadCalls != 2 || f.obs[1].published != 1 {
			t.Fatalf("unexpected review observations: %+v", f.obs)
		}
	})
	t.Run("frozen-pr-host-hides-origin-advance", func(t *testing.T) {
		f := newStrictFixture(t, "auto-if-green")
		f.driftOnLead = func(int) bool { return false }
		// The fake PR host reports the pre-drift BaseSHA at the first APPROVE
		// observation while the real origin advances underneath it.
		f.freezeOnReview = func(call int) bool { return call == 1 }
		f.driftOnReview = func(call int) bool { return call == 1 }
		final := f.dispatch()
		staleBase := f.originBase()
		if f.obs[0].originBase == staleBase {
			t.Fatalf("fixture did not actually advance origin during the first review: %q", f.obs[0].originBase)
		}
		if f.leadCalls >= 2 && f.host.frozenBase != "" {
			t.Fatalf("fake frozen base was not cleared after the Lead resync: %q", f.host.frozenBase)
		}
		if f.host.merged != 1 || f.host.mergeCalls != 1 || final.State != store.Merged {
			t.Fatalf("approval accepted against a lying PR host did not trigger strict rejection + recovery: state=%s merged=%d merge calls=%d task=%+v",
				final.State, f.host.merged, f.host.mergeCalls, final)
		}
		if f.leadCalls != 2 {
			t.Fatalf("Lead was not redelivered after the stale approval: lead calls=%d", f.leadCalls)
		}
		if !strings.Contains(f.prompts[1], "base_branch_stale") || !strings.Contains(f.prompts[1], staleBase) {
			t.Fatalf("Lead prompt after the APPROVE gate lacks base_branch_stale + new head %s: %.400q", staleBase, f.prompts[1])
		}
		if f.reviews != 2 {
			t.Fatalf("independent re-review did not run after the base sync: reviews=%d", f.reviews)
		}
		if final.ReviewRounds != 1 {
			t.Fatalf("the rejected stale verdict consumed a review round: rounds=%d", final.ReviewRounds)
		}
		if final.ReviewedBaseSHA != staleBase {
			t.Fatalf("final merge was not guarded at the real current origin base: %q want %q", final.ReviewedBaseSHA, staleBase)
		}
		if len(f.obs) != 2 || f.obs[0].leadCalls != 1 || f.obs[1].leadCalls != 2 ||
			f.obs[1].published != 1 || f.obs[1].originBase != staleBase {
			t.Fatalf("unexpected review observations: %+v", f.obs)
		}
	})
}

// TestStrictBaseGateMergeGateManual covers the merge guard during the manual
// approval wait: origin advances after ready_to_merge; the human approves;
// the stale approval must be invalidated and the merge endpoint must not be
// called for the stale candidate.
func TestStrictBaseGateMergeGateManual(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.driftOnLead = func(int) bool { return false }
	f.driftOnReview = func(int) bool { return false }
	final := f.dispatch()
	if final.State != store.ReadyToMerge || f.host.merged != 0 {
		t.Fatalf("manual mode did not stop at approval: %+v merges=%d", final, f.host.merged)
	}
	approvalBase := f.originBase()
	f.advanceOrigin("manual-drift")
	drifted := f.originBase()
	f.hitl("approve_merge", "")
	final = f.dispatch()
	if f.host.mergeCalls != 0 || f.host.merged != 0 {
		t.Fatalf("merge endpoint was invoked for the stale candidate: calls=%d merged=%d", f.host.mergeCalls, f.host.merged)
	}
	if final.State == store.Merged {
		t.Fatalf("stale candidate was merged: %+v", final)
	}
	if final.State == store.NeedsInput {
		// Pausing for a human is an acceptable intentional outcome.
		attention, err := f.db.OpenAttention(f.ctx, final.ID)
		if err != nil || attention.Kind != store.NeedsInput {
			t.Fatalf("needs_input pause lacks a durable attention: %+v (%v)", attention, err)
		}
		f.hitl("reply", "sync the newest base and re-review")
		final = f.dispatch()
	} else if f.leadCalls < 2 {
		t.Fatalf("Lead was neither re-entered nor paused: lead calls=%d state=%s", f.leadCalls, final.State)
	}
	if f.leadCalls >= 2 && !strings.Contains(f.prompts[1], "base_branch_stale") {
		t.Fatalf("Lead prompt after the merge gate lacks base_branch_stale: %.400q", f.prompts[1])
	}
	// After the invalidation the task must still complete at the new baseline.
	if final.State == store.ReadyToMerge {
		f.hitl("approve_merge", "")
		final = f.dispatch()
	}
	if final.State != store.Merged || f.host.merged != 1 || f.host.mergeCalls != 1 {
		t.Fatalf("task did not complete after re-sync: state=%s merged=%d calls=%d", final.State, f.host.merged, f.host.mergeCalls)
	}
	if final.ReviewedBaseSHA != drifted {
		t.Fatalf("final merge was not guarded at the new origin base: %q want %q", final.ReviewedBaseSHA, drifted)
	}
	if approvalBase == drifted {
		t.Fatalf("fixture did not actually advance origin during the approval wait: base=%q", drifted)
	}
}

// TestStrictBaseGateDoneDriftRounds covers the anti-livelock counter: three
// consecutive Done drifts must reach needs_input with a durable Attention,
// base_drift_rounds=3, ReviewRounds untouched and no PR delivered; a real
// human reply resets the counter and the Lead still gets what it needs to sync.
func TestStrictBaseGateDoneDriftRounds(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	f.driftOnLead = func(call int) bool { return call <= 3 }
	final := f.dispatch()
	if final.State != store.NeedsInput {
		t.Fatalf("three consecutive drifts did not pause for a human: state=%s task=%+v", final.State, final)
	}
	attention, err := f.db.OpenAttention(f.ctx, final.ID)
	if err != nil || attention.Kind != store.NeedsInput {
		f.t.Fatalf("no durable Attention after drift limit: %+v (%v)", attention, err)
	}
	if final.BaseDriftRounds != 3 {
		t.Fatalf("base_drift_rounds=%d, want 3 (lead calls=%d)", final.BaseDriftRounds, f.leadCalls)
	}
	if final.ReviewRounds != 0 || f.reviews != 0 {
		t.Fatalf("drift rework consumed review rounds: rounds=%d reviews=%d", final.ReviewRounds, f.reviews)
	}
	requireNoPRYet(f.t, f, final, "drift limit")
	if len(f.obs) != 0 {
		t.Fatalf("a review ran although every done drifted: %+v", f.obs)
	}
	if f.leadCalls != 3 {
		t.Fatalf("Lead was not given a sync chance per drift: lead calls=%d", f.leadCalls)
	}
	// Real human reply: the drift counter resets and the Lead gets the reply.
	replied := f.hitl("reply", "please sync the newest base and finish")
	if replied.BaseDriftRounds != 0 {
		t.Fatalf("human reply did not reset the drift counter: %+v", replied)
	}
	final = f.dispatch()
	if final.State != store.Merged || f.host.published != 1 || f.host.merged != 1 {
		t.Fatalf("post-reply delivery failed: state=%s published=%d merged=%d", final.State, f.host.published, f.host.merged)
	}
	if final.BaseDriftRounds != 0 || final.ReviewRounds != 1 || f.reviews != 1 {
		t.Fatalf("post-reply counters wrong: drift=%d rounds=%d reviews=%d", final.BaseDriftRounds, final.ReviewRounds, f.reviews)
	}
	if !strings.Contains(f.prompts[3], "please sync the newest base and finish") {
		t.Fatalf("the human reply did not reach the resumed Lead: %.400q", f.prompts[3])
	}
	if len(f.obs) != 1 || !f.obs[0].candidateContainsBase {
		t.Fatalf("post-reply delivery must run exactly one synced review: obs=%+v", f.obs)
	}
}

// ---------------------------------------------------------------------------
// Seeded persisted-merging fixture: models a daemon restart that resumes a
// persisted active task row directly through Engine.Run, so the scheduler is
// not involved until the task itself parks. It shares the strict fixture's
// real local origin, live PR host and real guarded merge path.
// ---------------------------------------------------------------------------

const seededLeadSession = "8fbce9cb-bff9-4c5e-8aa2-b08809daf18c"

const seededBranch = "clickvibe/issue-1"

type seededMergeFixture struct {
	t      *testing.T
	ctx    context.Context
	root   string
	origin string
	editor string
	git    func(dir string, args ...string) string

	host   *strictPRHost
	db     *store.Store
	engine *Engine
	repo   config.Repo

	leadCalls, reviews, agentRuns int
	leadDir                       string
	prompts                       []string
	taskID                        string
	// syncOnLead makes the fake Lead merge origin/<base> into its branch
	// before reporting done, mirroring a real base_branch_stale recovery.
	syncOnLead bool
}

func newSeededMergeFixture(t *testing.T) *seededMergeFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	f := &seededMergeFixture{t: t, ctx: ctx}
	root := t.TempDir()
	f.root = root
	seed := filepath.Join(root, "seed")
	origin := filepath.Join(root, "origin.git")
	f.origin = origin
	git := func(where string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = where
		cmd.Env = append(os.Environ(), "HOME="+root,
			"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.test",
			"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.test")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	f.git = git
	git(root, "init", "-b", "main", seed)
	if err := os.WriteFile(filepath.Join(seed, "readme.txt"), []byte("seed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(seed, "add", ".")
	git(seed, "commit", "-m", "seed")
	git(root, "clone", "--bare", seed, origin)
	editor := filepath.Join(root, "editor")
	git(root, "clone", origin, editor)
	f.editor = editor
	configText := fmt.Sprintf("[url %q]\n\tinsteadOf = https://github.com/testorg/project.git\n", origin)
	if err := os.WriteFile(filepath.Join(root, ".gitconfig"), []byte(configText), 0600); err != nil {
		t.Fatal(err)
	}
	f.host = &strictPRHost{t: t, origin: origin, git: git,
		pr: merge.PullRequest{BaseSHA: git(origin, "rev-parse", "refs/heads/main")}}
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f.db = db
	f.repo = config.Repo{Repo: "testorg/project", BaseBranch: "main", MergePolicy: "auto-if-green", MaxReviewRounds: 3,
		Roles: config.Roles{Lead: config.Role{Backend: "codex"}, Worker: config.Role{Backend: "pi"}, Reviewer: config.Role{Backend: "claude"}}}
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
	f.engine = &Engine{Store: db, GitHub: f.host, Worktrees: workspace, Guard: merge.New(f.host),
		SkillsDir: filepath.Dir(skills), LogRoot: filepath.Join(root, "logs"),
		CIPollInterval: time.Millisecond, CIWaitLimit: 5 * time.Second,
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return f.repo, nil },
		TaskEnvironment: func(_ context.Context, task store.Task, ws Workspace, ctl *TaskController) (map[string]string, func() error, error) {
			if ws.Dir == "" || ctl == nil {
				return nil, nil, fmt.Errorf("Lead environment received an invalid run")
			}
			return map[string]string{"FIXTURE_LEAD_RUN": "registered", "FIXTURE_TASK_ID": task.ID}, func() error { return nil }, nil
		},
		Agent: fakeRole(func(_ context.Context, req AgentRequest, hooks Hooks) (Result, error) {
			f.agentRuns++
			switch req.Role.Backend {
			case "codex":
				f.leadCalls++
				f.leadDir = req.WorkDir
				f.prompts = append(f.prompts, req.Prompt)
				if req.ReadOnly || req.WorkDir == "" || req.Env["FIXTURE_LEAD_RUN"] == "" {
					return Result{}, errors.New("Lead does not have a writable checkout and worker environment")
				}
				if f.leadCalls == 1 && (req.Resume || req.SessionID != "") {
					return Result{}, errors.New("a recovered Lead incorrectly inherited a session")
				}
				if f.leadCalls > 1 && (!req.Resume || req.SessionID != seededLeadSession) {
					return Result{}, fmt.Errorf("Lead did not resume its actual session: %+v", req)
				}
				if err := hooks.Session(seededLeadSession); err != nil {
					return Result{}, err
				}
				if f.syncOnLead {
					f.syncBase()
				}
				verdict, err := json.Marshal(leadResult{Status: "done", Summary: "Lead completed and tested the change",
					PRBody: "## 修改说明\n\nFixture body"})
				if err != nil {
					return Result{}, err
				}
				return Result{Text: string(verdict)}, os.WriteFile(filepath.Join(req.WorkDir, "readme.txt"), []byte("synced\n"), 0600)
			case "claude":
				f.reviews++
				if req.ReadOnly || req.Resume || req.WorkDir == f.leadDir {
					return Result{}, errors.New("review must be an independent writable session")
				}
				head := git(req.WorkDir, "rev-parse", "HEAD")
				if head != f.host.branchHead(f.host.pr.HeadBranch) ||
					git(req.WorkDir, "rev-parse", "--abbrev-ref", "HEAD") != "HEAD" {
					return Result{}, errors.New("review worktree does not have the exact detached candidate")
				}
				data, err := json.Marshal(map[string]any{"decision": review.Approve, "baseline": head,
					"breakerState": "NORMAL", "scopeAudit": "COMPLETE", "summary": "review verdict",
					"decisionBrief": "Fixture approval"})
				return Result{Text: string(data)}, err
			}
			return Result{}, fmt.Errorf("unexpected role %s", req.Role.Backend)
		})}
	f.engine.NewDriver = func(config.Role) (SessionDriver, error) {
		return &fixtureLeadDriver{fake: f.engine.Agent.(fakeRole), sessionID: seededLeadSession, events: make(chan SessionEvent, 4)}, nil
	}
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, f.repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *seededMergeFixture) advanceOrigin(label string) {
	f.t.Helper()
	file := filepath.Join(f.editor, fmt.Sprintf("base-%s.txt", label))
	if err := os.WriteFile(file, []byte(label+"\n"), 0600); err != nil {
		f.t.Fatal(err)
	}
	f.git(f.editor, "add", ".")
	f.git(f.editor, "commit", "-m", "base advance "+label)
	f.git(f.editor, "push", "origin", "main")
}

func (f *seededMergeFixture) baseHead() string { return f.host.branchHead("main") }

// syncBase mirrors the real Lead reaction to a base_branch_stale event.
func (f *seededMergeFixture) syncBase() {
	f.t.Helper()
	f.git(f.leadDir, "fetch", "origin", "main")
	f.git(f.leadDir, "merge", "--no-edit", "FETCH_HEAD")
}

// seedCandidate prepares the retained Lead worktree for issue 1 exactly like
// a live run would, commits a candidate on its branch and pushes it, so the
// persisted row can resume from real state. Returns the candidate head.
func (f *seededMergeFixture) seedCandidate() string {
	f.t.Helper()
	ws, err := f.engine.Worktrees.Prepare(f.ctx, f.repo, 1)
	if err != nil {
		f.t.Fatal(err)
	}
	if ws.Branch != seededBranch {
		f.t.Fatalf("prepared branch %q, want %q", ws.Branch, seededBranch)
	}
	return f.commitAndPush(ws.Dir, "candidate")
}

func (f *seededMergeFixture) commitAndPush(dir, message string) string {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "readme.txt"), []byte(message+"\n"), 0600); err != nil {
		f.t.Fatal(err)
	}
	f.git(dir, "add", ".")
	f.git(dir, "commit", "-m", message)
	head := f.git(dir, "rev-parse", "HEAD")
	f.git(dir, "push", "origin", "refs/heads/"+seededBranch+":refs/heads/"+seededBranch)
	return head
}

func (f *seededMergeFixture) seedPR() {
	f.t.Helper()
	f.host.pr.Number, f.host.pr.HeadBranch, f.host.pr.BaseBranch = 17, seededBranch, f.repo.BaseBranch
	f.host.pr.URL, f.host.pr.State, f.host.pr.ChecksGreen, f.host.pr.Title =
		"https://example.test/pull/17", "open", true, "Update docs"
}

// seedTask persists a task row in the given state and applies extra
// bookkeeping fields, modeling the durable state a daemon restart resumes.
func (f *seededMergeFixture) seedTask(state string, apply func(*store.Task)) store.Task {
	f.t.Helper()
	now := time.Now().UTC()
	if err := f.db.CommitDiscovery(f.ctx, f.repo.Repo, now, []store.Task{{IssueKey: f.repo.Repo + "#1",
		Repo: f.repo.Repo, IssueNumber: 1, Title: "Update docs", State: state, CreatedAt: now}}, nil); err != nil {
		f.t.Fatal(err)
	}
	seeded, _, err := f.db.Tasks(f.ctx, store.Filter{Repo: f.repo.Repo, State: state})
	if err != nil || len(seeded) != 1 {
		f.t.Fatalf("seeded %s task: %v (%d)", state, err, len(seeded))
	}
	if apply != nil {
		if _, err := f.db.UpdateTask(f.ctx, seeded[0].ID, state, func(t *store.Task) error {
			apply(t)
			return nil
		}); err != nil {
			f.t.Fatal(err)
		}
	}
	task, err := f.db.Task(f.ctx, seeded[0].ID)
	if err != nil {
		f.t.Fatal(err)
	}
	f.taskID = task.ID
	return task
}

// occupySlot persists a second running task so the single coding slot is
// already taken by a heavy task when the parked task wants back in.
func (f *seededMergeFixture) occupySlot() {
	f.t.Helper()
	now := time.Now().UTC()
	if err := f.db.CommitDiscovery(f.ctx, f.repo.Repo, now.Add(time.Second), []store.Task{{IssueKey: f.repo.Repo + "#2",
		Repo: f.repo.Repo, IssueNumber: 2, Title: "Slot holder", State: store.Running, CreatedAt: now}}, nil); err != nil {
		f.t.Fatal(err)
	}
}

func (f *seededMergeFixture) releaseSlot() {
	f.t.Helper()
	holders, _, err := f.db.Tasks(f.ctx, store.Filter{Repo: f.repo.Repo, State: store.Running})
	if err != nil {
		f.t.Fatal(err)
	}
	for _, holder := range holders {
		if holder.ID == f.taskID {
			continue
		}
		if _, err := f.db.UpdateTask(f.ctx, holder.ID, store.Running, func(t *store.Task) error {
			t.State = store.Cancelled
			return nil
		}); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *seededMergeFixture) claim(capacity int, want bool) store.Task {
	f.t.Helper()
	task, found, err := f.db.Claim(f.ctx, capacity, []string{f.repo.Repo})
	if err != nil {
		f.t.Fatalf("claim: %v", err)
	}
	if found != want {
		f.t.Fatalf("claim found=%v, want %v", found, want)
	}
	return task
}

func (f *seededMergeFixture) storedTask() store.Task {
	f.t.Helper()
	task, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		f.t.Fatal(err)
	}
	return task
}

// TestSeededMergingDriftRequeuesUnderCapacity covers the failure path of the
// slot-free merging claim: a persisted merging task whose guarded merge hits
// BaseBranchStaleError must park as queued with resume_state=running and exit
// Engine.Run without any agent run, wait while the only coding slot is held
// by another task, and only re-enter the heavy Lead after the slot is
// released — completing the merge at the new baseline.
func TestSeededMergingDriftRequeuesUnderCapacity(t *testing.T) {
	f := newSeededMergeFixture(t)
	head := f.seedCandidate()
	frozenBase := f.baseHead()
	f.seedPR()
	f.syncOnLead = true
	task := f.seedTask(store.Merging, func(t *store.Task) {
		t.Branch = seededBranch
		t.PRNumber = 17
		t.ReviewedSHA = head
		t.ReviewedBaseSHA = frozenBase
	})
	f.occupySlot()
	f.advanceOrigin("merge-drift")
	newBase := f.baseHead()

	// A daemon restart re-runs the persisted active merging task directly.
	// The merge guard must detect the drift, route the transition through
	// handleBaseDrift, and park the slot-free merging row for re-admission.
	if err := f.engine.Run(f.ctx, task); err != nil {
		f.t.Fatalf("engine run: %v", err)
	}
	parked := f.storedTask()
	if parked.State != store.Queued || parked.ResumeState != store.Running {
		f.t.Fatalf("merging drift did not requeue for slot admission: state=%s resume=%s",
			parked.State, parked.ResumeState)
	}
	if parked.ReviewedSHA != "" || parked.ApprovedSHA != "" || parked.ReviewedBaseSHA != "" ||
		parked.PendingEffect != "" || parked.ReconcileReason != "" || parked.ReconcileAction != "" {
		f.t.Fatalf("drift transition did not clear the frozen candidate and bookkeeping atomically: %+v", parked)
	}
	if parked.BaseDriftRounds != 1 || parked.ReviewRounds != 0 {
		f.t.Fatalf("drift counters wrong: drift=%d rounds=%d", parked.BaseDriftRounds, parked.ReviewRounds)
	}
	if f.agentRuns != 0 || f.host.mergeCalls != 0 || f.host.merged != 0 {
		f.t.Fatalf("heavy work ran before re-admission: agent runs=%d merge calls=%d merged=%d",
			f.agentRuns, f.host.mergeCalls, f.host.merged)
	}
	messages, err := f.db.PendingActorMessages(f.ctx, f.taskID, store.LeadActorID(f.taskID))
	if err != nil || len(messages) != 1 || messages[0].Kind != store.MailboxBaseBranchStale ||
		!strings.Contains(string(messages[0].Payload), newBase) {
		f.t.Fatalf("atomic stale mailbox event missing: %v %+v", err, messages)
	}

	// With the only slot occupied by a heavy task, the queued sync turn must
	// strictly wait: no claim, no agent.
	f.claim(1, false)
	if f.agentRuns != 0 {
		f.t.Fatalf("an agent ran while the task was queued behind a full slot: %d", f.agentRuns)
	}
	if still := f.storedTask(); still.State != store.Queued || still.ResumeState != store.Running {
		f.t.Fatalf("queued task was disturbed while capacity was full: %+v", still)
	}

	// Releasing the slot admits the parked task; the Lead receives the stale
	// event, syncs the new base, and the task merges at the new baseline.
	f.releaseSlot()
	admitted := f.claim(1, true)
	if admitted.State != store.Running || admitted.ResumeState != "" {
		f.t.Fatalf("re-admission did not consume resume_state: %+v", admitted)
	}
	if err := f.engine.Run(f.ctx, admitted); err != nil {
		f.t.Fatalf("recovery run: %v", err)
	}
	final := f.storedTask()
	if final.State != store.Merged || f.host.merged != 1 || final.ReviewedBaseSHA != newBase ||
		final.BaseDriftRounds != 0 {
		f.t.Fatalf("recovery did not merge at the new baseline: state=%s merged=%d frozen=%s want=%s drift=%d",
			final.State, f.host.merged, final.ReviewedBaseSHA, newBase, final.BaseDriftRounds)
	}
	if f.leadCalls != 1 || f.reviews != 1 || f.agentRuns != 2 {
		f.t.Fatalf("unexpected recovery work: agent runs=%d lead=%d reviews=%d", f.agentRuns, f.leadCalls, f.reviews)
	}
	if !strings.Contains(f.prompts[0], "base_branch_stale") || !strings.Contains(f.prompts[0], newBase) {
		f.t.Fatalf("re-admitted Lead did not receive the stale base event with head %s: %.400q", newBase, f.prompts[0])
	}
}

// TestSeededReviewingDriftKeepsHeldSlotRecovery pins the contrast to the
// merging case: a drift detected while the task is in Reviewing still holds
// its coding slot, so the below-cap transition must park directly as running
// and the very same Engine.Run continues into the Lead and through merge —
// no queued parking, no claim, no Engine.Run exit.
func TestSeededReviewingDriftKeepsHeldSlotRecovery(t *testing.T) {
	f := newSeededMergeFixture(t)
	f.seedCandidate()
	frozenBase := f.baseHead()
	f.seedPR()
	f.syncOnLead = true
	task := f.seedTask(store.Reviewing, func(t *store.Task) {
		t.Branch = seededBranch
		t.PRNumber = 17
		t.ReviewedBaseSHA = frozenBase
	})
	f.advanceOrigin("review-drift")
	newBase := f.baseHead()

	if err := f.engine.Run(f.ctx, task); err != nil {
		f.t.Fatalf("engine run: %v", err)
	}
	final := f.storedTask()
	if final.State != store.Merged || f.host.merged != 1 || final.ReviewedBaseSHA != newBase {
		f.t.Fatalf("held-slot drift recovery did not complete in one run: state=%s merged=%d frozen=%s want=%s",
			final.State, f.host.merged, final.ReviewedBaseSHA, newBase)
	}
	if f.leadCalls != 1 || f.reviews != 1 || f.host.mergeCalls != 1 {
		f.t.Fatalf("unexpected held-slot recovery work: lead=%d reviews=%d merge calls=%d",
			f.leadCalls, f.reviews, f.host.mergeCalls)
	}
	if !strings.Contains(f.prompts[0], "base_branch_stale") || !strings.Contains(f.prompts[0], newBase) {
		f.t.Fatalf("Lead prompt lacks the base_branch_stale event with head %s: %.400q", newBase, f.prompts[0])
	}
}
