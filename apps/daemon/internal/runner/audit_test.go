package runner

// Integration coverage for the audit.Publisher side channel wired into the
// production Engine: every accepted review verdict, every confirmed merge,
// and every committed reconcile_required pause posts exactly one milestone
// comment after the main state persisted, and an audit outage never blocks
// the lifecycle or rolls back its state.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// recordingAudit is the audit.GitHub test double: it counts attempts (each
// milestone is claimed, then posted at most once) and keeps accepted bodies.
type recordingAudit struct {
	mu     sync.Mutex
	tries  int
	bodies []string
	err    error
}

func (a *recordingAudit) PostComment(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tries++
	if a.err != nil {
		return github.Comment{}, a.err
	}
	a.bodies = append(a.bodies, body)
	return github.Comment{ID: int64(len(a.bodies)), Body: body}, nil
}

func (a *recordingAudit) attempts() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.tries
}

func (a *recordingAudit) posts() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.bodies...)
}

// auditMarker parses the hidden marker's kind and key out of a posted body.
func auditMarker(body string) (kind, key string) {
	start := strings.Index(body, audit.MarkerPrefix)
	if start < 0 {
		return "", ""
	}
	for _, field := range strings.Fields(strings.TrimSuffix(body[start+len(audit.MarkerPrefix):], "-->")) {
		if value, ok := strings.CutPrefix(field, "kind="); ok {
			kind = value
		}
		if value, ok := strings.CutPrefix(field, "key="); ok {
			key = value
		}
	}
	return kind, key
}

func requireContains(t *testing.T, body string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
}

// auditFlow drives the full local delivery through a real bare origin with a
// parameterized reviewer, reusing the shared fakePRHost and driver fixtures.
type auditFlow struct {
	t         *testing.T
	ctx       context.Context
	db        *store.Store
	host      *fakePRHost
	audit     *recordingAudit
	engine    *Engine
	repo      config.Repo
	leadCalls int
	reviews   int
	leadDir   string
	taskID    string
	// decide returns the reviewer decision for the nth review call.
	decide func(call int) string
	// reviewSHAs records the exact detached candidate HEAD per review call.
	reviewSHAs []string
}

func newAuditFlow(t *testing.T, mutate func(*config.Repo)) *auditFlow {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	f := &auditFlow{t: t, ctx: ctx}
	root := t.TempDir()
	seed := filepath.Join(root, "seed")
	origin := filepath.Join(root, "origin.git")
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
	git(root, "init", "-b", "main", seed)
	if err := os.WriteFile(filepath.Join(seed, "readme.txt"), []byte("seed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(seed, "add", ".")
	git(seed, "commit", "-m", "seed")
	git(root, "clone", "--bare", seed, origin)
	configText := fmt.Sprintf("[url %q]\n\tinsteadOf = https://github.com/testorg/project.git\n", origin)
	if err := os.WriteFile(filepath.Join(root, ".gitconfig"), []byte(configText), 0600); err != nil {
		t.Fatal(err)
	}
	f.host = &fakePRHost{
		pr: merge.PullRequest{BaseSHA: git(origin, "rev-parse", "refs/heads/main")},
		branchHead: func(branch string) string {
			return git(origin, "rev-parse", "refs/heads/"+branch)
		},
	}
	db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f.db = db
	f.repo = config.Repo{Repo: "testorg/project", BaseBranch: "main", MergePolicy: "auto-if-green",
		MaxReviewRounds: 3,
		Roles:           config.Roles{Lead: config.Role{Backend: "codex"}, Worker: config.Role{Backend: "pi"}, Reviewer: config.Role{Backend: "claude"}}}
	if mutate != nil {
		mutate(&f.repo)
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
	f.audit = &recordingAudit{}
	f.engine = &Engine{Store: db, GitHub: f.host, Worktrees: workspace, Guard: merge.New(f.host),
		SkillsDir: filepath.Dir(skills), LogRoot: filepath.Join(root, "logs"),
		CIPollInterval: time.Millisecond, CIWaitLimit: 5 * time.Second,
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return f.repo, nil },
		Audit:       &audit.Publisher{Store: db, GitHub: f.audit},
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
				return Result{Text: string(data)}, os.WriteFile(filepath.Join(req.WorkDir, "readme.txt"), []byte(patch), 0600)
			case "claude":
				f.reviews++
				if req.ReadOnly || req.Resume || len(req.Env) != 0 || req.WorkDir == f.leadDir {
					return Result{}, errors.New("review must be an independent writable session")
				}
				// The published audit fields need privacy constraints, while
				// the reviewer keeps its full context and protocol.
				requireContains(t, req.Prompt, "public GitHub issue as an audit trail",
					"repo-relative paths", "Never quote the private human reply",
					"Human response for this task:", "Current steering:", "Frozen base SHA:")
				head := git(req.WorkDir, "rev-parse", "HEAD")
				if head != f.host.branchHead(f.host.pr.HeadBranch) ||
					git(req.WorkDir, "rev-parse", "--abbrev-ref", "HEAD") != "HEAD" {
					return Result{}, errors.New("review worktree does not have the exact detached candidate")
				}
				f.reviewSHAs = append(f.reviewSHAs, head)
				decision := f.decide(f.reviews)
				data, err := json.Marshal(map[string]any{"decision": decision, "baseline": head,
					"breakerState": "NORMAL", "scopeAudit": "COMPLETE", "summary": "review verdict summary",
					"decisionBrief": "Restore the external test service",
					"findings":      []string{"Fix the readme wording"}})
				if err != nil {
					return Result{}, err
				}
				return Result{Text: string(data)}, nil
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
	if err := db.CommitDiscovery(ctx, f.repo.Repo, now, []store.Task{{IssueKey: f.repo.Repo + "#1",
		Repo: f.repo.Repo, IssueNumber: 1, Title: "Update docs", State: store.Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *auditFlow) dispatch() store.Task {
	f.t.Helper()
	task, found, err := f.db.Claim(f.ctx, 1, []string{f.repo.Repo})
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
	return final
}

func (f *auditFlow) hitl(action, text string) store.Task {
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

// reviewRunIDs returns the durable reviewer run IDs in execution order; the
// review audit keys on them, so they pin the once-per-result dedupe.
func (f *auditFlow) reviewRunIDs() []int64 {
	f.t.Helper()
	runs, err := f.db.Runs(f.ctx, f.taskID, false)
	if err != nil {
		f.t.Fatal(err)
	}
	var ids []int64
	for _, run := range runs {
		if run.Role == roleReview && run.Label != "review worktree setup" {
			ids = append(ids, run.ID)
		}
	}
	return ids
}

// requireReviewPost asserts one review milestone body: its decision, the
// human-facing round captured before the verdict applied, the verified PR
// snapshot, and the durable reviewer-run key.
func requireReviewPost(t *testing.T, body, decision string, round int, runID int64, head string) {
	t.Helper()
	kind, key := auditMarker(body)
	if kind != "review" || key != fmt.Sprintf("review/run=%d", runID) {
		t.Fatalf("review marker = %q/%q, want review/run=%d", kind, key, runID)
	}
	requireContains(t, body,
		fmt.Sprintf("Decision: %s (round %d)", decision, round),
		"PR: https://github.com/testorg/project/pull/17",
		"Reviewed HEAD: "+head,
		"Restore the external test service")
}

func requireMergedPost(t *testing.T, body, head string) {
	t.Helper()
	kind, key := auditMarker(body)
	if kind != "merged" || key != fmt.Sprintf("merge/pr=17:head=%s", head) {
		t.Fatalf("merged marker = %q/%q, want merge/pr=17:head=%s", kind, key, head)
	}
	requireContains(t, body, "PR: https://github.com/testorg/project/pull/17",
		"Merged HEAD: "+head, "awaiting acceptance")
}

// externalDecisionLabel maps the internal reviewer vocabulary to GitHub's
// review decision names, mirroring the audit body's Decision line.
func externalDecisionLabel(decision string) string {
	switch decision {
	case review.Approve:
		return "APPROVE"
	case review.ChangesRequired:
		return "REQUEST_CHANGES"
	case review.Wait:
		return "WAIT"
	}
	return "UNKNOWN"
}

// TestReviewAuditPublishesOncePerAcceptedResult covers all three reviewer
// decisions and both approval policies: each accepted result posts its
// milestone exactly once (keyed on the durable reviewer run), no verdict is
// audited before its state persistence commits, and the merged milestone
// closes the trail with the verified PR snapshot.
func TestReviewAuditPublishesOncePerAcceptedResult(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mode          string
		maxRounds     int
		decisions     []string // internal decision per review call
		pausedState   string   // state after the first dispatch
		resumeAction  string   // hitl action resuming the paused task, if any
		resumeText    string
		wantReviewNum int // review audit posts: (external decision, round) pairs
		wantRounds    []int
	}{
		{name: "wait-pauses-then-approve-merges", decisions: []string{review.Wait, review.Approve},
			pausedState: store.NeedsInput, resumeAction: "reply", resumeText: "External test service restored",
			wantReviewNum: 2, wantRounds: []int{1, 1}},
		{name: "approve-manual-waits-for-human-merge", mode: "manual", decisions: []string{review.Approve},
			pausedState: store.ReadyToMerge, resumeAction: "approve_merge",
			wantReviewNum: 1, wantRounds: []int{1}},
		{name: "approve-auto-merges", decisions: []string{review.Approve},
			pausedState:   store.Merged,
			wantReviewNum: 1, wantRounds: []int{1}},
		{name: "changes-required-reworks-then-merges", decisions: []string{review.ChangesRequired, review.Approve},
			pausedState:   store.Merged,
			wantReviewNum: 2, wantRounds: []int{1, 2}},
		{name: "changes-required-round-cap-pauses", maxRounds: 1,
			decisions:   []string{review.ChangesRequired, review.Approve},
			pausedState: store.NeedsInput, resumeAction: "reply", resumeText: "accept as-is",
			wantReviewNum: 2, wantRounds: []int{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuditFlow(t, func(r *config.Repo) {
				if tc.mode != "" {
					r.MergePolicy = tc.mode
				}
				if tc.maxRounds > 0 {
					r.MaxReviewRounds = tc.maxRounds
				}
			})
			f.decide = func(call int) string {
				if call <= len(tc.decisions) {
					return tc.decisions[call-1]
				}
				return tc.decisions[len(tc.decisions)-1]
			}
			final := f.dispatch()
			if final.State != tc.pausedState {
				f.t.Fatalf("first dispatch ended in %s, want %s (reason %q)", final.State, tc.pausedState, final.ReconcileReason)
			}
			wantAfterFirst := 1
			if tc.pausedState == store.Merged {
				// The whole auto delivery completed within the first dispatch.
				wantAfterFirst = tc.wantReviewNum + 1
			}
			if f.audit.attempts() != wantAfterFirst {
				f.t.Fatalf("audit attempts after the first dispatch = %d, want %d", f.audit.attempts(), wantAfterFirst)
			}
			if tc.resumeAction != "" {
				f.hitl(tc.resumeAction, tc.resumeText)
				if final = f.dispatch(); final.State != store.Merged {
					f.t.Fatalf("resumed delivery ended in %s, want merged", final.State)
				}
			}
			ids := f.reviewRunIDs()
			if len(ids) != tc.wantReviewNum {
				f.t.Fatalf("reviewer runs = %v, want %d", ids, tc.wantReviewNum)
			}
			bodies := f.audit.posts()
			if f.audit.attempts() != tc.wantReviewNum+1 || len(bodies) != tc.wantReviewNum+1 {
				f.t.Fatalf("audit attempts=%d bodies=%d, want exactly %d reviews + 1 merged",
					f.audit.attempts(), len(bodies), tc.wantReviewNum+1)
			}
			for i, round := range tc.wantRounds {
				requireReviewPost(t, bodies[i], externalDecisionLabel(tc.decisions[i]), round, ids[i], f.reviewSHAs[i])
			}
			requireMergedPost(t, bodies[len(bodies)-1], f.reviewSHAs[len(f.reviewSHAs)-1])
			if final.ReviewRounds != tc.wantRounds[len(tc.wantRounds)-1] {
				f.t.Fatalf("ReviewRounds = %d, want %d", final.ReviewRounds, tc.wantRounds[len(tc.wantRounds)-1])
			}
		})
	}
}

// TestReviewAuditApprovalPersistsThroughAfterReviewCheckFailure stages the
// failure the other way around: the approval IS persisted and audited, and
// only the subsequent afterReview pre-merge check times out. The audit must
// already be out (the persisted verdict qualifies), and the resulting pause
// records its own reconcile milestone with the review phase and redacted
// cause.
func TestReviewAuditApprovalPersistsThroughAfterReviewCheckFailure(t *testing.T) {
	f := newAuditFlow(t, nil)
	f.decide = func(int) string { return review.Approve }
	// The second GetPR fetched after the reviewer turn is afterReview's
	// pre-merge re-check: from there the PR host reports never-green pending
	// checks until the wait limit expires.
	postReview := 0
	f.host.onGetPR = func(int) {
		if f.reviews >= 1 && f.leadCalls == 1 {
			postReview++
			if postReview >= 2 {
				f.host.pr.ChecksGreen, f.host.pr.ChecksPending = false, true
			}
		}
	}
	f.engine.CIWaitLimit = 50 * time.Millisecond
	final := f.dispatch()
	if final.State != store.Reconcile || final.ResumeState != store.Reviewing {
		f.t.Fatalf("failed pre-merge check did not pause for reconciliation: %+v", final)
	}
	// Auto approval records only the reviewed HEAD (manual policy owns
	// ApprovedSHA), so the persisted verdict is exactly this reviewed SHA.
	if final.ReviewedSHA != f.reviewSHAs[0] || final.ApprovedSHA != "" {
		f.t.Fatalf("the persisted approval was disturbed: reviewed=%q approved=%q",
			final.ReviewedSHA, final.ApprovedSHA)
	}
	if f.host.merged != 0 {
		f.t.Fatalf("a timed-out pre-merge check must not merge: %d", f.host.merged)
	}
	bodies := f.audit.posts()
	if f.audit.attempts() != 2 || len(bodies) != 2 {
		f.t.Fatalf("audit attempts=%d bodies=%d, want the review verdict + the reconcile pause", f.audit.attempts(), len(bodies))
	}
	ids := f.reviewRunIDs()
	if len(ids) != 1 {
		f.t.Fatalf("reviewer runs = %v, want one", ids)
	}
	requireReviewPost(t, bodies[0], "APPROVE", 1, ids[0], f.reviewSHAs[0])
	kind, key := auditMarker(bodies[1])
	_, _, attention, err := f.db.TaskDetails(f.ctx, final.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	if kind != "reconcile" || key != fmt.Sprintf("reconcile/rev=%d", attention.Revision) {
		f.t.Fatalf("reconcile marker = %q/%q, want reconcile/rev=%d", kind, key, attention.Revision)
	}
	requireContains(t, bodies[1], "Phase: independent review",
		"Cause: required GitHub checks still pending")
}

// TestAuditOutageDoesNotBlockDelivery runs the happy auto-approval delivery
// with every audit POST failing: the review continues, the merge still
// commits, each milestone is attempted exactly once (claims are kept, nothing
// retries), and no body is ever recorded.
func TestAuditOutageDoesNotBlockDelivery(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	posts := &recordingAudit{err: errors.New("GitHub comments are down")}
	f.engine.Audit = &audit.Publisher{Store: f.db, GitHub: posts}
	final := f.dispatch()
	if final.State != store.Merged || f.host.merged != 1 || f.reviews != 1 {
		f.t.Fatalf("audit outage blocked delivery: state=%s merged=%d reviews=%d",
			final.State, f.host.merged, f.reviews)
	}
	if posts.attempts() != 2 || len(posts.posts()) != 0 {
		f.t.Fatalf("audit attempts=%d bodies=%d, want one failed attempt per milestone and no bodies",
			posts.attempts(), len(posts.posts()))
	}
}

// TestEngineFailReconcileAudit covers the reconcile milestone after
// Engine.fail commits reconcile_required: the POST carries the persisted
// revision (the same one as the open attention), the original phase, and the
// underlying cause; the GitHub comment feedback channel suppresses it, and an
// unresolved repo config never triggers a POST.
func TestEngineFailReconcileAudit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		feedback   bool
		resolveErr error
		wantPosts  int
	}{
		{name: "feedback-off-posts-once", wantPosts: 1},
		{name: "feedback-on-suppressed", feedback: true},
		{name: "unresolved-repo-stays-silent", resolveErr: errors.New("credentials unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			if err := db.CommitDiscovery(ctx, repoName, now, []store.Task{{IssueKey: repoName + "#7",
				Repo: repoName, IssueNumber: 7, Title: "reconcile audit", State: store.Merging,
				CreatedAt: now}}, nil); err != nil {
				t.Fatal(err)
			}
			seeded, _, err := db.Tasks(ctx, store.Filter{Repo: repoName, State: store.Merging})
			if err != nil || len(seeded) != 1 {
				t.Fatalf("seeded merging task: %v (%d)", err, len(seeded))
			}
			posts := &recordingAudit{}
			engine := &Engine{Store: db, Audit: &audit.Publisher{Store: db, GitHub: posts}}
			if tc.resolveErr != nil {
				engine.ResolveRepo = func(context.Context, string) (config.Repo, error) {
					return config.Repo{}, tc.resolveErr
				}
			} else {
				engine.ResolveRepo = func(context.Context, string) (config.Repo, error) {
					return config.Repo{Repo: repoName, BaseBranch: "main",
						GitHubCommentFeedback: tc.feedback}, nil
				}
			}
			// Merging without a reviewed HEAD fails fast, before any remote
			// access, so Run parks the task as reconcile_required.
			if err := engine.Run(ctx, seeded[0]); err != nil {
				t.Fatalf("Run: %v", err)
			}
			stored, _, attention, err := db.TaskDetails(ctx, seeded[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.State != store.Reconcile || stored.ResumeState != store.Merging {
				t.Fatalf("task did not pause for reconciliation: %+v", stored)
			}
			if attention == nil || attention.Revision != stored.Revision {
				t.Fatalf("attention revision %+v does not match the task revision %d", attention, stored.Revision)
			}
			if posts.attempts() != tc.wantPosts || len(posts.posts()) != tc.wantPosts {
				t.Fatalf("audit attempts=%d bodies=%d, want %d", posts.attempts(), len(posts.posts()), tc.wantPosts)
			}
			if tc.wantPosts == 0 {
				return
			}
			kind, key := auditMarker(posts.posts()[0])
			if kind != "reconcile" || key != fmt.Sprintf("reconcile/rev=%d", attention.Revision) {
				t.Fatalf("reconcile marker = %q/%q, want reconcile/rev=%d", kind, key, attention.Revision)
			}
			requireContains(t, posts.posts()[0], "Phase: merge delivery",
				"Cause: merge requires an approved review at the exact HEAD",
				"no reply is needed in this thread")
		})
	}
}
