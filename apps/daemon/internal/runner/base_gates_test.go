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
//   - Lead session rotation (controller_sessions.go leadSessionResetDue): a
//     seeded Design Reset launch — the full reset brief in the seed prompt,
//     never a merely quoted report fragment — must start a fresh backend
//     session, and the fake backend mints and reports a distinct identity
//     for it; every ordinary launch resumes the latest minted identity.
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

	published       int
	finds           int
	findsAtCreate   int
	branchReads     int
	bodyEdits       int
	mergeCalls      int // MergePR invocations, including refused ones
	merged          int
	issueClosed     bool
	issueReads      int
	issueCloseCalls int
	deletedBranches []string
	onDeleteBranch  func(context.Context, config.Repo, string) error
	// onMerge, when set, runs inside MergePR after the PUT has been
	// acknowledged (the PR is already reported merged), modelling an external
	// actor mutating the PR during the acknowledged merge.
	onMerge func()
	// readErrAfterMerge makes GetPR fail for a merged PR, modelling evidence
	// that is unavailable exactly when the guard verifies the acknowledged
	// merge. It never affects reads of an open PR.
	readErrAfterMerge error
	// dropMergeOID makes GetPR omit the merged commit OID, modelling a host
	// that does not report mergeCommit for a merged PR.
	dropMergeOID bool
	// commitErr makes GetCommit fail outright (unavailable proof evidence).
	commitErr error
	// commitOverride, when set, can reshape the served commit evidence
	// (identity, parent order, parent count) before it reaches the engine.
	commitOverride func(*merge.Commit)
	// commitReads counts the exact merged-commit GETs the engine performed.
	commitReads int
	// driftBeforeMaterialize, when set, advances origin main inside MergePR
	// just before the merge parents are recorded, so the real merge commit
	// lands on a drifted base although the guard verified the frozen one.
	driftBeforeMaterialize bool
	// loseMergePutResponse, when set, is returned by MergePR after the merge
	// was materialized and acknowledged internally: an indeterminate write
	// outcome the daemon can only resolve by reconciliation.
	loseMergePutResponse error
}

func (h *strictPRHost) branchHead(branch string) string {
	return h.git(h.origin, "rev-parse", "refs/heads/"+branch)
}

func (h *strictPRHost) GetIssue(_ context.Context, r config.Repo, _ string) (discovery.Issue, error) {
	h.issueReads++
	state := "open"
	if h.issueClosed {
		state = "closed"
	}
	return discovery.Issue{Repo: r.Repo, Number: 1, Title: "Update docs", State: state}, nil
}

func (h *strictPRHost) CloseIssue(_ context.Context, _ config.Repo, number int) error {
	h.issueCloseCalls++
	if number != 1 || h.merged != 1 || h.issueClosed {
		return fmt.Errorf("unexpected source issue closure")
	}
	h.issueClosed = true
	return nil
}

func (h *strictPRHost) DeleteBranch(ctx context.Context, repo config.Repo, branch string) error {
	h.deletedBranches = append(h.deletedBranches, branch)
	if h.onDeleteBranch != nil {
		return h.onDeleteBranch(ctx, repo, branch)
	}
	return nil
}

func (h *strictPRHost) GetPRLifecycle(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return h.GetPR(ctx, repo, number)
}

func (h *strictPRHost) GetPR(_ context.Context, _ config.Repo, _ int) (merge.PullRequest, error) {
	pr := h.pr
	pr.SameRepositoryHead = true
	pr.HeadSHA = h.branchHead(pr.HeadBranch)
	pr.BaseSHA = h.branchHead(pr.BaseBranch)
	if h.frozenBase != "" {
		pr.BaseSHA = h.frozenBase
	}
	if h.dropMergeOID {
		pr.MergeCommitOID = ""
	}
	if h.readErrAfterMerge != nil && pr.State == "merged" {
		return merge.PullRequest{}, h.readErrAfterMerge
	}
	return pr, nil
}

// GetCommit reads the exact commit OID from the real local origin with
// git rev-list --parents -n 1: the commit's own identity and its ordered
// parent list in Git's order, never a ref or a show-format projection.
// Injection points model unavailable evidence and a lying post-merge shape.
func (h *strictPRHost) GetCommit(_ context.Context, _ config.Repo, oid string) (merge.Commit, error) {
	h.commitReads++
	if h.commitErr != nil {
		return merge.Commit{}, h.commitErr
	}
	if !merge.ValidCommitOID(oid) {
		return merge.Commit{}, fmt.Errorf("invalid merged commit identifier")
	}
	fields := strings.Fields(h.git(h.origin, "rev-list", "--parents", "-n", "1", oid))
	commit := merge.Commit{SHA: fields[0], Parents: fields[1:]}
	if h.commitOverride != nil {
		h.commitOverride(&commit)
	}
	return commit, nil
}

func (h *strictPRHost) FindPR(_ context.Context, _ config.Repo, _ string) (merge.PullRequest, bool, error) {
	h.finds++
	if h.pr.Number == 0 {
		return h.pr, false, nil
	}
	pr, err := h.GetPR(context.Background(), config.Repo{}, h.pr.Number)
	return pr, true, err
}

func (h *strictPRHost) CreatePR(_ context.Context, repo config.Repo, head, title, body string) (merge.PullRequest, error) {
	h.published++
	h.findsAtCreate = h.finds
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

func (h *strictPRHost) GetBranchSHA(ctx context.Context, _ config.Repo, branch string) (string, bool, error) {
	h.branchReads++
	cmd := exec.CommandContext(ctx, "git", "-C", h.origin, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	return h.branchHead(branch), true, nil
}

func (h *strictPRHost) MergePR(_ context.Context, repo config.Repo, n int, sha string) error {
	h.mergeCalls++
	if h.driftBeforeMaterialize {
		h.advanceOriginDirect("proof-drift")
	}
	current, err := h.GetPR(context.Background(), repo, n)
	if err != nil || current.HeadSHA != sha || current.State != "open" {
		return fmt.Errorf("merge started without the reviewed open PR")
	}
	// GitHub models the merge result as a real two-parent commit appended to
	// the base branch: first parent the pre-merge origin base, second parent
	// the merged PR head. The commit-tree CAS update keeps the origin base
	// consistent with what the guard verified under its lock.
	base := current.BaseSHA
	tree := h.git(h.origin, "rev-parse", "refs/heads/"+current.BaseBranch+"^{tree}")
	oid := h.git(h.origin, "commit-tree", tree, "-p", base, "-p", sha,
		"-m", fmt.Sprintf("Merge PR #%d", n))
	h.git(h.origin, "update-ref", "refs/heads/"+current.BaseBranch, oid, base)
	h.pr.MergeCommitOID, h.pr.State = oid, "merged"
	h.merged++
	if h.onMerge != nil {
		h.onMerge()
	}
	if h.loseMergePutResponse != nil {
		return h.loseMergePutResponse
	}
	return nil
}

// advanceOriginDirect appends a base commit to origin main through the bare
// repository, without any worktree clone: a maintainer push that never
// touches the daemon's clones.
func (h *strictPRHost) advanceOriginDirect(label string) {
	h.t.Helper()
	tree := h.git(h.origin, "rev-parse", "refs/heads/main^{tree}")
	parent := h.branchHead("main")
	oid := h.git(h.origin, "commit-tree", tree, "-p", parent, "-m", "base advance "+label)
	h.git(h.origin, "update-ref", "refs/heads/main", oid, parent)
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
	// Most fixture tests leave WAIT blockers to a human. Tests exercising
	// automatic coordination can handle the intermediate Lead turn themselves.
	handleReviewWait bool
	// leadLaunches records the session contract of every fake Lead call so
	// flows can pin rotation expectations explicitly.
	leadLaunches []leadLaunch
	// mintedLeadSessions drives mintLeadSession's distinct identities, and
	// leadSessionLatest is the identity ordinary launches must resume.
	mintedLeadSessions int
	leadSessionLatest  string
	// agentRuns counts every Agent.Run invocation; heavy work must only
	// happen after capacity readmission.
	agentRuns int
	// syncOnLead makes the fake Lead also merge origin/<base> into its
	// branch on its first call (a re-admitted base_branch_stale recovery).
	syncOnLead bool
	// queuedParks counts dispatch() iterations parked back to queued, so
	// tests can pin whether a gate transition re-queued the task.
	queuedParks int
	// onLeadEntry, when set, observes the persisted task at the start of the
	// Lead's nth call, before the fake Lead syncs or reports done. Tests pin
	// the strict-gate counters (e.g. the drift budget) exactly when the Lead
	// turn begins, without intercepting the engine.
	onLeadEntry func(call int, task store.Task)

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
	// A completed merge advanced origin main through the bare repo without
	// the editor clone knowing; sync before appending the next base commit.
	f.git(f.editor, "fetch", "origin", "main")
	f.git(f.editor, "reset", "--hard", "FETCH_HEAD")
	file := filepath.Join(f.editor, fmt.Sprintf("base-%s.txt", label))
	if err := os.WriteFile(file, []byte(label+"\n"), 0600); err != nil {
		f.t.Fatal(err)
	}
	f.git(f.editor, "add", ".")
	f.git(f.editor, "commit", "-m", "base advance "+label)
	f.git(f.editor, "push", "origin", "main")
}

func (f *strictFixture) originBase() string { return f.host.branchHead("main") }

// mergedParents returns the real ordered parents of the recorded two-parent
// merge commit — git rev-list --parents on the exact OID, never a ref: index
// 0 the pre-merge origin base, index 1 the merged PR head. Assertions read
// the merge commit by its exact OID (as the proof gate does), not by origin
// main's position, since a later base advance can build on top of it.
func (f *strictFixture) mergedParents() (string, string) {
	oid := f.host.pr.MergeCommitOID
	if oid == "" {
		f.t.Fatalf("fixture recorded no merged commit oid")
	}
	fields := strings.Fields(f.git(f.origin, "rev-list", "--parents", "-n", "1", oid))
	if len(fields) != 3 {
		f.t.Fatalf("recorded merge commit %s does not have two parents: %v", oid, fields)
	}
	return fields[1], fields[2]
}

// syncBase mirrors what a real Lead must do when told the base is stale:
// merge the newest origin base into its main worktree task branch.
func (f *strictFixture) syncBase() {
	f.t.Helper()
	f.git(f.leadDir, "fetch", "origin", "main")
	f.git(f.leadDir, "merge", "--no-edit", "FETCH_HEAD")
}

// leadLaunch is one fake Lead call's session contract: a resume carries the
// persisted identity, a fresh Start passes an empty one and the driver mints
// the new backend identity afterwards.
type leadLaunch struct {
	resume  bool
	session string
}

// mintLeadSession fabricates the next distinct backend session identity,
// records it as the latest, and returns it: the fake backend reports it for
// the fresh launch, so ordinary launches must resume exactly this one.
func (f *strictFixture) mintLeadSession() string {
	f.mintedLeadSessions++
	f.leadSessionLatest = fmt.Sprintf("9f%08d-4c5e-8aa2-b088-%012d", f.mintedLeadSessions, f.mintedLeadSessions)
	return f.leadSessionLatest
}

// sessionRotatingDriver adapts the shared fixture Lead driver to Lead
// session rotation: a real backend mints and reports a fresh identity
// whenever the daemon starts it without one (the first launch, or a seeded
// Design Reset after the atomic ResetActorSession), and a resumed start
// adopts the persisted identity so saveDriverIdentity keeps confirming it.
// Every fresh Start mints a distinct identity, so an ordinary follow-up
// launch always resumes the latest minted session.
type sessionRotatingDriver struct {
	fixtureLeadDriver
	mint func() string
}

func (d *sessionRotatingDriver) Start(ctx context.Context, cfg SessionConfig) error {
	switch {
	case cfg.Resume && cfg.SessionID != "":
		d.sessionID = cfg.SessionID
	case !cfg.Resume && cfg.SessionID == "":
		d.sessionID = d.mint()
	default:
		return fmt.Errorf("inconsistent Lead session launch: resume=%v session=%q", cfg.Resume, cfg.SessionID)
	}
	return d.fixtureLeadDriver.Start(ctx, cfg)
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
					return Result{}, errors.New("a new Lead incorrectly inherited a session")
				}
				// Lead session rotation (controller_sessions.go): a seeded
				// Design Reset launch drops the previous backend session and
				// must arrive as a fresh Start, while an ordinary launch
				// resumes the latest minted identity. The full reset brief is
				// the marker: a quoted DESIGN_TRIPPED report alone (an ordinary
				// rework seed) must keep resuming.
				f.leadLaunches = append(f.leadLaunches, leadLaunch{resume: req.Resume, session: req.SessionID})
				if f.leadCalls > 1 {
					if strings.Contains(req.Prompt, designResetBrief) {
						if req.Resume || req.SessionID != "" {
							return Result{}, fmt.Errorf("a seeded Design Reset launch must start a fresh backend session: %+v", req)
						}
					} else if !req.Resume || req.SessionID != f.leadSessionLatest {
						return Result{}, fmt.Errorf("Lead did not resume its latest session %q: %+v", f.leadSessionLatest, req)
					}
				}
				if err := hooks.Session(f.leadSessionLatest); err != nil {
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
				if f.leadCalls > 1 || f.syncOnLead {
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
				if f.onLeadEntry != nil {
					entry, err := f.db.Task(f.ctx, f.taskID)
					if err != nil {
						return Result{}, err
					}
					f.onLeadEntry(f.leadCalls, entry)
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
		lead := fakeRole(func(ctx context.Context, req AgentRequest, hooks Hooks) (Result, error) {
			if !f.handleReviewWait && strings.Contains(req.Prompt, `"lead_coordination":true`) {
				return jsonLeadVerdict(map[string]any{"status": "answer", "summary": "The reviewer blocker still needs a human."})
			}
			return f.engine.Agent.Run(ctx, req, hooks)
		})
		return &sessionRotatingDriver{
			fixtureLeadDriver: fixtureLeadDriver{fake: lead, sessionID: leadSession, events: make(chan SessionEvent, 4)},
			mint:              f.mintLeadSession,
		}, nil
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
		f.queuedParks++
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
		frozenBase := f.originBase()
		final := f.dispatch()
		if final.State != store.Merged || f.host.published != 1 || f.host.merged != 1 ||
			f.leadCalls != 1 || f.reviews != 1 || final.ReviewRounds != 1 {
			t.Fatalf("normal path broken: state=%s published=%d merged=%d lead=%d reviews=%d rounds=%d",
				final.State, f.host.published, f.host.merged, f.leadCalls, f.reviews, final.ReviewRounds)
		}
		if final.ReviewedBaseSHA != frozenBase {
			t.Fatalf("frozen base %q does not match the real origin base %q", final.ReviewedBaseSHA, frozenBase)
		}
		if f.host.commitReads != 1 {
			t.Fatalf("finalization proof fetched the merged commit %d times, want exactly 1", f.host.commitReads)
		}
	})
	t.Run("base-advanced-during-lead-turn", func(t *testing.T) {
		f := newStrictFixture(t, "auto-if-green")
		f.driftOnLead = func(call int) bool { return call == 1 }
		final := f.dispatch()
		// The merge itself advanced origin main; the drifted base the gates
		// guarded is its real first parent.
		staleBase, mergedHead := f.mergedParents()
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
		if f.queuedParks != 0 {
			t.Fatalf("a Running-origin drift keeps its held slot and must never park queued: parks=%d", f.queuedParks)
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
		if mergedHead != final.ReviewedSHA {
			t.Fatalf("the real merge commit does not carry the reviewed head as second parent: %s vs %s", mergedHead, final.ReviewedSHA)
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
		// The merge itself advanced origin main; the drifted base the gates
		// guarded is its real first parent.
		staleBase, _ := f.mergedParents()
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
		if f.queuedParks != 0 {
			t.Fatalf("a Reviewing-origin drift keeps its held slot and must never park queued: parks=%d", f.queuedParks)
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
		// The merge itself advanced origin main; the drifted base the gates
		// guarded is its real first parent.
		staleBase, _ := f.mergedParents()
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
		if f.queuedParks != 0 {
			t.Fatalf("a Reviewing-origin drift keeps its held slot and must never park queued: parks=%d", f.queuedParks)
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
	if f.queuedParks != 1 {
		t.Fatalf("the merging-origin drift must park exactly once for slot re-admission: parks=%d", f.queuedParks)
	}
	if final.ReviewRounds != 2 {
		t.Fatalf("merge-gate drift rework must not consume review rounds: rounds=%d", final.ReviewRounds)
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
	if final.BaseDriftRounds != 0 {
		t.Fatalf("the confirmed merge did not reset the drift counter: %d", final.BaseDriftRounds)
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
	if f.queuedParks != 0 {
		t.Fatalf("a Running-origin drift keeps its held slot and must never park queued: parks=%d", f.queuedParks)
	}
	if f.leadCalls != 3 {
		t.Fatalf("Lead was not given a sync chance per drift: lead calls=%d", f.leadCalls)
	}
	// The drift counter survives dialogue and resets when Lead acts on it.
	replied := f.hitl("reply", "please sync the newest base and finish")
	if replied.BaseDriftRounds != 3 {
		t.Fatalf("dialogue changed the drift counter: %+v", replied)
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

// TestStrictBaseGateReplyDriftRestartsBudget pins the Done-gate decision
// admission ordering after an accepted human recovery: the cap pause (three
// consecutive Done drifts) is answered by a human reply, and a further
// external base advance lands after the post-reply Done — before the
// candidate is delivered. The admitted decision's human reset must land
// strictly before the drift transition accounts that advance, so the new
// budget starts at 1 (never 4), the Lead gets exactly one synchronization
// for it, and no extra pause, review round or premature push happens before
// the final synced delivery reviews and merges as the fixture permits.
func TestStrictBaseGateReplyDriftRestartsBudget(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	f.driftOnLead = func(call int) bool { return call <= 4 }
	type entry struct {
		drift    int
		pushed   int
		reviewed int
	}
	var entries []entry
	f.onLeadEntry = func(call int, task store.Task) {
		entries = append(entries, entry{drift: task.BaseDriftRounds,
			pushed: f.host.published, reviewed: f.reviews})
	}
	paused := f.dispatch()
	if paused.State != store.NeedsInput || paused.BaseDriftRounds != 3 || f.leadCalls != 3 {
		t.Fatalf("three consecutive drifts must pause at the cap with the budget intact: state=%s drift=%d lead=%d",
			paused.State, paused.BaseDriftRounds, f.leadCalls)
	}
	requireNoPRYet(f.t, f, paused, "drift cap pause")
	if f.reviews != 0 || len(f.obs) != 0 || f.queuedParks != 0 {
		t.Fatalf("the cap pause must not review or park: reviews=%d obs=%d parks=%d",
			f.reviews, len(f.obs), f.queuedParks)
	}
	replied := f.hitl("reply", "please sync the newest base and finish")
	if replied.BaseDriftRounds != 3 {
		t.Fatalf("the reply itself must not change the drift budget: drift=%d", replied.BaseDriftRounds)
	}
	result := f.dispatch()
	if result.State != store.Merged || result.BaseDriftRounds != 0 || result.ReviewRounds != 1 ||
		f.leadCalls != 5 || f.reviews != 1 || f.host.published != 1 || f.host.merged != 1 || f.host.mergeCalls != 1 {
		t.Fatalf("one further target advance after the reply must leave one sync turn and a delivered merge: "+
			"state=%s drift=%d rounds=%d lead=%d reviews=%d published=%d merged=%d mergeCalls=%d",
			result.State, result.BaseDriftRounds, result.ReviewRounds, f.leadCalls, f.reviews,
			f.host.published, f.host.merged, f.host.mergeCalls)
	}
	// Lead call 4 acted on the human reply and drifted again; its budget was
	// still the paused one at entry. Call 5 is the single synchronization for
	// that post-reply drift: the admitted human reset landed first, so the
	// budget restarts at exactly 1, with no premature push, review or merge.
	if len(entries) != 5 || entries[3].drift != 3 || entries[4].drift != 1 ||
		entries[4].pushed != 0 || entries[4].reviewed != 0 || entries[4].drift != f.obs[0].baseDriftRounds {
		t.Fatalf("drift budget did not restart at 1 for exactly one sync turn: entries=%+v obs=%+v",
			entries, f.obs)
	}
	if len(f.obs) != 1 || f.obs[0].leadCalls != 5 || f.obs[0].published != 1 || !f.obs[0].candidateContainsBase {
		t.Fatalf("the only review must observe the synced candidate after the restart: obs=%+v", f.obs)
	}
	if !strings.Contains(f.prompts[3], "please sync the newest base and finish") {
		t.Fatalf("the human reply did not reach the resumed Lead: %.400q", f.prompts[3])
	}
	if !strings.Contains(f.prompts[4], "base_branch_stale") || !strings.Contains(f.prompts[4], "please sync the newest base and finish") {
		t.Fatalf("the post-reply drift must reach the Lead as a base_branch_stale synchronization coalesced with the reply: %.400q", f.prompts[4])
	}
	if f.queuedParks != 0 {
		t.Fatalf("a Running-origin drift keeps its held slot and must never park queued: parks=%d", f.queuedParks)
	}
}

// ---------------------------------------------------------------------------
// Slot-free merging failure path: strictFixture helpers that seed the durable
// approve_merge result (queued + resume_state=merging) over a real candidate,
// so the guarded-merge failure routing can be observed against real Claim
// admission and a full coding slot.
// ---------------------------------------------------------------------------

const strictIssueBranch = "clickvibe/issue-1"

// commitCandidate commits and pushes the given content on the retained issue
// 1 branch and returns the new head.
func (f *strictFixture) commitCandidate(label string) string {
	f.t.Helper()
	ws, err := f.engine.Worktrees.Prepare(f.ctx, f.repo, 1, 1)
	if err != nil {
		f.t.Fatal(err)
	}
	if ws.Branch != strictIssueBranch {
		f.t.Fatalf("prepared branch %q, want %q", ws.Branch, strictIssueBranch)
	}
	if err := os.WriteFile(filepath.Join(ws.Dir, "readme.txt"), []byte(label+"\n"), 0600); err != nil {
		f.t.Fatal(err)
	}
	f.git(ws.Dir, "add", ".")
	f.git(ws.Dir, "commit", "-m", label)
	head := f.git(ws.Dir, "rev-parse", "HEAD")
	f.git(ws.Dir, "push", "origin", "refs/heads/"+strictIssueBranch+":refs/heads/"+strictIssueBranch)
	return head
}

// seedPR17 freezes the pushed candidate into open PR 17 on the live host.
func (f *strictFixture) seedPR17() {
	f.t.Helper()
	f.host.pr.Number, f.host.pr.HeadBranch, f.host.pr.BaseBranch = 17, strictIssueBranch, f.repo.BaseBranch
	f.host.pr.URL, f.host.pr.State, f.host.pr.ChecksGreen, f.host.pr.Title =
		"https://example.test/pull/17", "open", true, "Update docs"
}

// seedMergingAdmission turns the fixture's queued discovery row into the
// durable state an approve_merge reply leaves behind.
func (f *strictFixture) seedMergingAdmission(apply func(*store.Task)) {
	f.t.Helper()
	queued, _, err := f.db.Tasks(f.ctx, store.Filter{Repo: f.repo.Repo, State: store.Queued})
	if err != nil || len(queued) != 1 {
		f.t.Fatalf("queued discovery row: %v (%d)", err, len(queued))
	}
	if _, err := f.db.UpdateTask(f.ctx, queued[0].ID, store.Queued, func(t *store.Task) error {
		apply(t)
		return nil
	}); err != nil {
		f.t.Fatal(err)
	}
	f.taskID = queued[0].ID
}

// claimMerging admits the queued merge hand-off; callers seed a slot
// holder only afterwards, since M2 claims enforce the global cap.
func (f *strictFixture) claimMerging() store.Task {
	f.t.Helper()
	task, found, err := f.db.Claim(f.ctx, 1, []string{f.repo.Repo})
	if err != nil || !found {
		f.t.Fatalf("claim merging: found=%v err=%v", found, err)
	}
	if task.State != store.Merging {
		f.t.Fatalf("claim produced state %s, want merging", task.State)
	}
	return task
}

func (f *strictFixture) claimQueued() store.Task {
	f.t.Helper()
	task, found, err := f.db.Claim(f.ctx, 1, []string{f.repo.Repo})
	if err != nil || !found {
		f.t.Fatalf("claim queued: found=%v err=%v", found, err)
	}
	return task
}

// occupySlot persists a second running task so the single global slot is
// held by a heavy task when the parked task wants back in. Callers must
// claim the merging hand-off first: M2 claims enforce the global cap, so a
// merge can no longer be admitted while the slot is held.
func (f *strictFixture) occupySlot() {
	f.t.Helper()
	now := time.Now().UTC()
	if err := f.db.CommitDiscovery(f.ctx, f.repo.Repo, now.Add(time.Second), []store.Task{{IssueKey: f.repo.Repo + "#2",
		Repo: f.repo.Repo, IssueNumber: 2, Title: "Slot holder", State: store.Running, CreatedAt: now}}, nil); err != nil {
		f.t.Fatal(err)
	}
}

func (f *strictFixture) releaseSlot() {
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

// TestStrictMergingDriftWaitsForSlot covers the slot-free merging drift
// failure path end to end: the merge is admitted first (M2 claims enforce
// the global cap, so the holder is seeded only afterwards) and the guarded
// merge's BaseBranchStaleError must
// park the task as queued/running with zero agent runs and one pending
// base_branch_stale mailbox event, stay unclaimable while the slot is full,
// and merge at the new baseline only after the slot is released.
func TestStrictMergingDriftWaitsForSlot(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	head := f.commitCandidate("candidate")
	f.seedPR17()
	f.seedMergingAdmission(func(t *store.Task) {
		t.Branch = strictIssueBranch
		t.PRNumber = 17
		t.ReviewedSHA = head
		t.ReviewedBaseSHA = f.originBase()
		t.ResumeState = store.Merging
	})
	task := f.claimMerging()
	f.occupySlot()
	f.advanceOrigin("merge-drift")
	newBase := f.originBase()

	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("engine run: %v", err)
	}
	parked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if parked.State != store.Queued || parked.ResumeState != store.Running {
		t.Fatalf("merging drift did not requeue for slot admission: state=%s resume=%s",
			parked.State, parked.ResumeState)
	}
	if parked.ReviewedSHA != "" || parked.ApprovedSHA != "" || parked.ReviewedBaseSHA != "" ||
		parked.PendingEffect != "" {
		t.Fatalf("drift transition did not clear the frozen candidate atomically: %+v", parked)
	}
	if parked.BaseDriftRounds != 1 || parked.ReviewRounds != 0 {
		t.Fatalf("drift counters wrong: drift=%d rounds=%d", parked.BaseDriftRounds, parked.ReviewRounds)
	}
	if f.agentRuns != 0 || f.host.mergeCalls != 0 || f.host.merged != 0 {
		t.Fatalf("heavy work ran before re-admission: agent=%d merge calls=%d merged=%d",
			f.agentRuns, f.host.mergeCalls, f.host.merged)
	}
	messages, err := f.db.PendingActorMessages(f.ctx, f.taskID, store.LeadActorID(f.taskID))
	if err != nil || len(messages) != 1 || messages[0].Kind != store.MailboxBaseBranchStale ||
		!strings.Contains(string(messages[0].Payload), newBase) {
		t.Fatalf("atomic stale mailbox event missing: %v %+v", err, messages)
	}

	// The only slot is occupied: the queued return must wait unclaimable.
	if _, found, err := f.db.Claim(f.ctx, 1, []string{f.repo.Repo}); err != nil || found {
		t.Fatalf("queued drift return was claimed while the slot was full: found=%v err=%v", found, err)
	}
	if f.agentRuns != 0 {
		t.Fatalf("an agent ran while queued behind a full slot: %d", f.agentRuns)
	}

	// Release admits the parked sync turn; the Lead merges at the new base.
	f.releaseSlot()
	admitted := f.claimQueued()
	if admitted.State != store.Running || admitted.ResumeState != "" {
		t.Fatalf("re-admission did not consume resume_state: %+v", admitted)
	}
	f.syncOnLead = true
	if err := f.engine.Run(f.ctx, admitted); err != nil {
		t.Fatalf("recovery run: %v", err)
	}
	final, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != store.Merged || f.host.merged != 1 || final.ReviewedBaseSHA != newBase ||
		final.BaseDriftRounds != 0 {
		t.Fatalf("recovery did not merge at the new baseline: state=%s merged=%d frozen=%s want=%s drift=%d",
			final.State, f.host.merged, final.ReviewedBaseSHA, newBase, final.BaseDriftRounds)
	}
	if f.leadCalls != 1 || f.reviews != 1 || f.agentRuns != 2 {
		t.Fatalf("unexpected recovery work: agent=%d lead=%d reviews=%d", f.agentRuns, f.leadCalls, f.reviews)
	}
	if !strings.Contains(f.prompts[0], "base_branch_stale") || !strings.Contains(f.prompts[0], newBase) {
		t.Fatalf("re-admitted Lead missed the stale event with head %s: %.400q", newBase, f.prompts[0])
	}
}

// TestStrictMergingReadbackKeepsMergePending covers the blocking guard
// readback on the real state machine: an acknowledged merge PUT whose fresh
// snapshot does not prove merged state at the exact number, reviewed HEAD and
// configured base — or whose verification read fails outright — must never
// finalize. The task parks for reconciliation with the journaled merge
// intent intact, zero Issue I/O and exactly one merge PUT.
func TestStrictMergingReadbackKeepsMergePending(t *testing.T) {
	readOutage := errors.New("fixture GitHub read outage: token [REDACTED]")
	for _, tc := range []struct {
		name   string
		setup  func(f *strictFixture)
		wantIn []string // substrings the reconcile prompt must carry
	}{
		{
			name: "head-retargeted-to-another-base-during-acknowledged-put",
			setup: func(f *strictFixture) {
				// The retarget target must exist so the fake host can resolve
				// its BaseSHA from the real origin.
				f.git(f.editor, "push", "origin", "main:refs/heads/release")
				f.host.onMerge = func() { f.host.pr.BaseBranch = "release" }
			},
			wantIn: []string{"readback observed a different base branch"},
		},
		{
			name: "readback-evidence-unavailable",
			setup: func(f *strictFixture) {
				f.host.readErrAfterMerge = readOutage
			},
			wantIn: []string{"verifying the merged PR failed", readOutage.Error()},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrictFixture(t, "auto-if-green")
			head := f.commitCandidate("candidate")
			frozen := f.originBase()
			f.seedPR17()
			f.seedMergingAdmission(func(t *store.Task) {
				t.Branch = strictIssueBranch
				t.PRNumber = 17
				t.ReviewedSHA, t.ReviewedBaseSHA = head, frozen
				t.ResumeState = store.Merging
			})
			tc.setup(f)
			task := f.claimMerging()

			if err := f.engine.Run(f.ctx, task); err != nil {
				t.Fatalf("engine run: %v", err)
			}
			parked, err := f.db.Task(f.ctx, f.taskID)
			if err != nil {
				t.Fatal(err)
			}
			if parked.State != store.Reconcile || parked.ResumeState != store.Merging {
				t.Fatalf("unproven merge did not park for reconciliation: state=%s resume=%s",
					parked.State, parked.ResumeState)
			}
			if parked.PendingEffect != "merge:"+head || parked.ReconcileAction != "" {
				t.Fatalf("the journaled merge intent was not preserved: %+v", parked)
			}
			if parked.ReviewedSHA != head || parked.ReviewedBaseSHA != frozen {
				t.Fatalf("the frozen candidate was disturbed by an unproven merge: %+v", parked)
			}
			attention, err := f.db.OpenAttention(f.ctx, parked.ID)
			if err != nil || attention.Kind != hitl.KindReconcileRequired {
				t.Fatalf("reconciliation lacks a durable attention: %+v (%v)", attention, err)
			}
			for _, want := range tc.wantIn {
				if !strings.Contains(attention.Prompt, want) {
					t.Fatalf("reconcile prompt lacks the actionable cause %q: %s", want, attention.Prompt)
				}
			}
			if f.host.mergeCalls != 1 || f.host.merged != 1 {
				t.Fatalf("merge endpoint calls=%d confirmed=%d, want exactly one acknowledged PUT",
					f.host.mergeCalls, f.host.merged)
			}
			if f.host.issueReads != 1 || f.host.issueCloseCalls != 0 {
				t.Fatalf("expected only the pre-merge Issue contract read before merge proof: reads=%d close calls=%d",
					f.host.issueReads, f.host.issueCloseCalls)
			}
			if f.agentRuns != 0 {
				t.Fatalf("an agent ran on the unproven merge path: %d", f.agentRuns)
			}
		})
	}
}

type completionBaseWorktrees struct {
	WorktreeManager
	base     string
	fetchErr error
	fetches  int
}

func (w *completionBaseWorktrees) FetchBase(context.Context, config.Repo, Workspace) (string, error) {
	w.fetches++
	return w.base, w.fetchErr
}

func TestCompleteReviewPRBaseMismatchRerunsFrozenGate(t *testing.T) {
	cause := errors.New("connection reset during Git fetch")
	const secret = "ghp_fetchFixtureSecret"
	fetchErr := fmt.Errorf("%w\ntoken=%s %s", cause, secret, strings.Repeat("padding ", 400))
	verdict := approvingVerdict(t)

	for _, tc := range []struct {
		name                               string
		prBase, gitBase                    string
		draft, poll, changesRequired       bool
		fetchErr, wantErr                  error
		fetches, driftRounds, reviewRounds int
		state                              string
	}{
		{name: "Git moves during PR read", prBase: reviewMovedBase, gitBase: reviewMovedBase,
			fetches: 2, driftRounds: 1, reviewRounds: 2, state: store.Running},
		{name: "Git still matches frozen base", prBase: reviewMovedBase, gitBase: reviewFrozenBase,
			wantErr: merge.ErrStaleReview, fetches: 2, reviewRounds: 2, state: store.Reviewing},
		{name: "Git refresh fails", prBase: reviewMovedBase, fetchErr: fetchErr,
			wantErr: merge.ErrFetchBase, fetches: 2, reviewRounds: 2, state: store.Reviewing},
		{name: "matching PR refetches frozen base before approval", prBase: reviewFrozenBase, gitBase: reviewFrozenBase,
			fetches: 2, reviewRounds: 3, state: store.ReadyToMerge},
		{name: "Draft mismatch takes no extra fetch", prBase: reviewMovedBase, gitBase: reviewMovedBase, draft: true,
			wantErr: merge.ErrStaleReview, fetches: 1, reviewRounds: 2, state: store.Reviewing},
		{name: "Git advances during a matching green PR read", prBase: reviewFrozenBase, gitBase: reviewMovedBase,
			fetches: 2, driftRounds: 1, reviewRounds: 2, state: store.Running},
		{name: "green PR approval fetch fails", prBase: reviewFrozenBase, fetchErr: fetchErr,
			wantErr: merge.ErrFetchBase, fetches: 2, reviewRounds: 2, state: store.Reviewing},
		{name: "Git advances during the CI poll", poll: true, prBase: reviewFrozenBase, gitBase: reviewMovedBase,
			fetches: 2, driftRounds: 1, reviewRounds: 2, state: store.Running},
		{name: "matching green CI poll shares the approval fetch", poll: true, prBase: reviewFrozenBase, gitBase: reviewFrozenBase,
			fetches: 2, reviewRounds: 3, state: store.ReadyToMerge},
		{name: "Git advances before changes-required verdict commits", changesRequired: true, prBase: reviewFrozenBase, gitBase: reviewMovedBase,
			fetches: 2, driftRounds: 1, reviewRounds: 2, state: store.Running},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			engine, task, repo, worktrees, dir := newReviewerFixture(t)
			task, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
				current.ReviewedBaseSHA, current.ReviewRounds = reviewFrozenBase, 2
				current.CIRepairRounds = 1
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			revision := task.Revision
			git := &completionBaseWorktrees{WorktreeManager: worktrees, base: reviewFrozenBase}
			pr := engine.GitHub.(*fakeReviewGitHub).pr
			pr.BaseSHA, pr.IsDraft = tc.prBase, tc.draft
			wantPRReads := 1
			if tc.poll {
				wantPRReads = 2
				engine.CIPollInterval = time.Millisecond
			}
			prReads := 0
			engine.Worktrees = git
			engine.GitHub = snapshotTestHost{
				review: func(_ context.Context, _ config.Repo, number int) (merge.PullRequest, error) {
					prReads++
					if number != task.PRNumber || git.fetches != 1 {
						t.Fatalf("PR read #%d followed %d base fetches", number, git.fetches)
					}
					if tc.poll && prReads == 1 {
						pending := pr
						pending.ChecksGreen, pending.ChecksPending = false, true
						return pending, nil
					}
					git.base, git.fetchErr = tc.gitBase, tc.fetchErr
					return pr, nil
				},
			}

			outcome := *verdict
			if tc.changesRequired {
				outcome.Decision = review.ChangesRequired
			}
			err = engine.completeReview(ctx, &task, repo, Workspace{Dir: dir},
				reviewCandidateHEAD, reviewFrozenBase, reviewPRDigest, &outcome, "report")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("completion error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == merge.ErrStaleReview && !strings.Contains(err.Error(), snapshotSHA(reviewMovedBase)) {
				t.Fatalf("missing observed PR base: %v", err)
			}
			if tc.fetchErr != nil && (!errors.Is(err, cause) || !strings.Contains(err.Error(), cause.Error()) ||
				strings.Contains(err.Error(), secret) || strings.ContainsAny(err.Error(), "\r\n") || len(err.Error()) > 300) {
				t.Fatalf("unexpected fetch diagnostic: %v", err)
			}
			if git.fetches != tc.fetches || prReads != wantPRReads {
				t.Fatalf("base fetches=%d PR reads=%d, want %d and %d", git.fetches, prReads, tc.fetches, wantPRReads)
			}

			current, err := engine.Store.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if current.State != tc.state || current.BaseDriftRounds != tc.driftRounds || current.ReviewRounds != tc.reviewRounds {
				t.Fatalf("state=%s drift rounds=%d review rounds=%d, want %s/%d/%d",
					current.State, current.BaseDriftRounds, current.ReviewRounds, tc.state, tc.driftRounds, tc.reviewRounds)
			}
			if tc.fetchErr != nil && current.CIRepairRounds != 1 {
				t.Fatalf("final fetch failure mutated CI repair rounds: %d, want 1", current.CIRepairRounds)
			}
			mail, err := engine.Store.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
			wantMail := tc.driftRounds
			if tc.state == store.ReadyToMerge {
				wantMail++
			}
			if err != nil || len(mail) != wantMail {
				t.Fatalf("Lead mailbox = %+v (%v), want %d events", mail, err, wantMail)
			}
			if tc.state == store.ReadyToMerge && mail[0].Kind != store.MailboxReviewOutcome {
				t.Fatalf("Lead mailbox = %+v, want review outcome", mail)
			}
			if tc.driftRounds == 1 {
				var event baseDriftEvent
				if err := json.Unmarshal(mail[0].Payload, &event); err != nil || mail[0].Kind != store.MailboxBaseBranchStale ||
					event.FrozenSHA != reviewFrozenBase || event.LatestSHA != reviewMovedBase || current.ReviewedBaseSHA != "" ||
					current.ResumeState != "" || current.ReviewedSHA != "" || current.ApprovedSHA != "" || current.ReviewReport != "" {
					t.Fatalf("invalid Lead handoff: event=%+v (%v), task=%+v", event, err, current)
				}
			}
			if tc.wantErr != nil && (current.Revision != revision || current.ReviewedBaseSHA != reviewFrozenBase ||
				current.ReviewedSHA != "" || current.ApprovedSHA != "" || current.ReviewReport != "") {
				t.Fatalf("failed completion wrote task state: %+v", current)
			}
			if tc.wantErr != nil || tc.driftRounds != 0 {
				if _, err := engine.Store.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("unexpected attention after blocked approval: %v", err)
				}
			}
		})
	}
}

type boundaryReadHost struct {
	*strictPRHost
	afterPR, afterIssue, onConverge func()
	staleLifecycleHead              string
	lifecycleReads                  int
}

func (h *boundaryReadHost) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	pr, err := h.strictPRHost.GetPR(ctx, repo, number)
	if h.afterPR != nil {
		h.afterPR()
		h.afterPR = nil
	}
	return pr, err
}

func (h *boundaryReadHost) GetIssue(ctx context.Context, repo config.Repo, key string) (discovery.Issue, error) {
	issue, err := h.strictPRHost.GetIssue(ctx, repo, key)
	if h.afterIssue != nil {
		h.afterIssue()
		h.afterIssue = nil
	}
	return issue, err
}

func (h *boundaryReadHost) GetPRLifecycle(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	h.lifecycleReads++
	pr, err := h.GetPR(ctx, repo, number)
	if h.lifecycleReads == 1 && h.staleLifecycleHead != "" {
		pr.HeadSHA = h.staleLifecycleHead
	}
	if h.lifecycleReads == 2 && h.onConverge != nil {
		h.onConverge()
	}
	return pr, err
}

// requireBoundaryDrift checks the durable result without dispatching the
// queued Lead message or allowing a new review to mask the original outcome.
func (f *strictFixture) requireBoundaryDrift(before store.Task, frozen, state string) {
	f.t.Helper()
	current, err := f.db.Task(f.ctx, before.ID)
	if err != nil || current.State != state || current.ReviewRounds != before.ReviewRounds ||
		current.BaseDriftRounds != before.BaseDriftRounds+1 || current.ReviewedBaseSHA != "" ||
		current.ReviewedSHA != "" || current.ApprovedSHA != "" || current.PendingEffect != "" || f.reviews != 0 {
		f.t.Fatalf("unexpected drift outcome: task=%+v reviewer calls=%d err=%v", current, f.reviews, err)
	}
	if state == store.Queued && current.ResumeState != store.Running {
		f.t.Fatalf("queued drift resume state=%s", current.ResumeState)
	}
	mail, err := f.db.PendingActorMessages(f.ctx, before.ID, store.LeadActorID(before.ID))
	if err != nil || len(mail) != 1 || mail[0].Kind != store.MailboxBaseBranchStale {
		f.t.Fatalf("expected one durable Lead drift message, got %+v (%v)", mail, err)
	}
	var event baseDriftEvent
	live := f.originBase()
	if err := json.Unmarshal(mail[0].Payload, &event); err != nil || live == frozen ||
		event.FrozenSHA != frozen || event.LatestSHA != live {
		f.t.Fatalf("drift event=%+v (%v), want %s -> %s", event, err, frozen, live)
	}
}

func TestIssue375ReviewEntryBoundary(t *testing.T) {
	for _, phase := range []string{"PR read", "Issue read"} {
		t.Run(phase, func(t *testing.T) {
			f := newStrictFixture(t, "manual")
			f.commitCandidate("candidate")
			f.seedPR17()
			frozen := f.originBase()
			f.host.frozenBase = frozen
			f.seedMergingAdmission(func(task *store.Task) {
				task.Branch, task.PRNumber = strictIssueBranch, 17
				task.ReviewedBaseSHA, task.ResumeState, task.ReviewRounds = frozen, store.Reviewing, 2
			})
			task := f.claimQueued()
			before := task
			host := &boundaryReadHost{strictPRHost: f.host}
			advance := func() { f.advanceOrigin(phase) }
			if phase == "PR read" {
				host.afterPR = advance
			} else {
				host.afterIssue = advance
			}
			f.engine.GitHub = host
			if err := f.engine.review(f.ctx, &task, f.repo); err != nil {
				t.Fatal(err)
			}
			f.requireBoundaryDrift(before, frozen, store.Running)
		})
	}
}

type finalFetchFailureWorktrees struct {
	WorktreeManager
	failure error
	fetches int
}

func (w *finalFetchFailureWorktrees) FetchBase(ctx context.Context, repo config.Repo, ws Workspace) (string, error) {
	w.fetches++
	if w.failure != nil {
		return "", w.failure
	}
	return w.WorktreeManager.FetchBase(ctx, repo, ws)
}

type reviewEntrySnapshotHost struct {
	*strictPRHost
	read func(context.Context, config.Repo, int) (merge.PullRequest, error)
}

func (h reviewEntrySnapshotHost) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return h.read(ctx, repo, number)
}

func TestIssue375ReviewEntrySnapshotMismatch(t *testing.T) {
	const secret = "ghp_issue375EntryFixtureSecret"
	cause := errors.New("connection reset during review entry base fetch")
	fetchErr := fmt.Errorf("%w\r\ntoken=%s %s", cause, secret, strings.Repeat("padding ", 400))
	for _, tc := range []struct {
		name                     string
		advance, draft, missing  bool
		mismatch, conflict, fail bool
		wantFetches              int
	}{
		{name: "fresh snapshot after target advances", advance: true, wantFetches: 2},
		{name: "Git still matches frozen base", mismatch: true, wantFetches: 2},
		{name: "Git refresh fails", mismatch: true, fail: true, wantFetches: 2},
		{name: "Draft mismatch", advance: true, draft: true, wantFetches: 1},
		{name: "missing base", advance: true, missing: true, wantFetches: 1},
		{name: "real conflict on frozen base", conflict: true, wantFetches: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrictFixture(t, "manual")
			head := f.commitCandidate("candidate")
			f.seedPR17()
			frozen := f.originBase()
			f.seedMergingAdmission(func(task *store.Task) {
				task.Branch, task.PRNumber = strictIssueBranch, 17
				task.ReviewedBaseSHA, task.ResumeState, task.ReviewRounds = frozen, store.Reviewing, 2
				task.CIRepairRounds = 1
			})
			task := f.claimQueued()
			before := task
			worktrees := &finalFetchFailureWorktrees{WorktreeManager: f.engine.Worktrees}
			f.engine.Worktrees = worktrees
			var observed merge.PullRequest
			prReads := 0
			f.engine.GitHub = reviewEntrySnapshotHost{strictPRHost: f.host,
				read: func(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
					prReads++
					if number != before.PRNumber || prReads != 1 || worktrees.fetches != 1 {
						t.Fatalf("PR #%d read %d after %d base checks", number, prReads, worktrees.fetches)
					}
					if tc.advance {
						f.host.advanceOriginDirect("entry-pr-read")
					}
					pr, err := f.host.GetPR(ctx, repo, number)
					pr.IsDraft, pr.Conflicting = tc.draft, tc.conflict
					if tc.mismatch {
						pr.BaseSHA = head
					}
					if tc.missing {
						pr.BaseSHA = ""
					}
					if tc.fail {
						worktrees.failure = fetchErr
					}
					observed = pr
					return pr, err
				},
			}

			err := f.engine.review(f.ctx, &task, f.repo)
			writes := f.host.published + f.host.bodyEdits + f.host.mergeCalls + f.host.issueCloseCalls + len(f.host.deletedBranches)
			t.Logf("base checks=%d PR reads=%d Issue reads=%d branch reads=%d host writes=%d Reviewer calls=%d",
				worktrees.fetches, prReads, f.host.issueReads, f.host.branchReads, writes, f.reviews)
			if worktrees.fetches != tc.wantFetches || prReads != 1 || f.host.issueReads != 0 ||
				f.host.branchReads != 0 || f.host.finds != 0 || f.host.commitReads != 0 || writes != 0 || f.reviews != 0 {
				t.Fatalf("unexpected review-entry calls, want %d base checks, one PR read and zero other host calls or reviewers", tc.wantFetches)
			}

			switch {
			case tc.advance && !tc.draft && !tc.missing:
				if err != nil || observed.BaseSHA != f.originBase() || observed.BaseSHA == frozen {
					t.Fatalf("review returned %v using PR base %s, frozen %s", err, observed.BaseSHA, frozen)
				}
				f.requireBoundaryDrift(before, frozen, store.Running)
				t.Logf("Lead base_branch_stale=1 frozen=%s latest=%s review rounds=%d drift rounds=%d (+1)",
					frozen, observed.BaseSHA, task.ReviewRounds, task.BaseDriftRounds)
				return
			case tc.fail:
				if !errors.Is(err, cause) || !errors.Is(err, merge.ErrFetchBase) || !strings.Contains(err.Error(), cause.Error()) ||
					strings.Contains(err.Error(), secret) || strings.ContainsAny(err.Error(), "\r\n") || len(err.Error()) > 300 {
					t.Fatalf("recheck lost bounded and redacted cause: %v", err)
				}
				t.Logf("recheck diagnostic retained original cause, length=%d", len(err.Error()))
			case tc.conflict:
				if err == nil || err.Error() != "the PR is no longer eligible for review or merge" {
					t.Fatalf("real conflict returned %v", err)
				}
			default:
				want := reviewBaseMismatch(observed, frozen)
				if !errors.Is(err, merge.ErrStaleReview) || err.Error() != want.Error() {
					t.Fatalf("review returned %v, want %v", err, want)
				}
			}
			current, readErr := f.db.Task(f.ctx, before.ID)
			if readErr != nil || current.Revision != before.Revision || current.State != store.Reviewing ||
				current.ReviewRounds != before.ReviewRounds || current.BaseDriftRounds != before.BaseDriftRounds ||
				current.ReviewedBaseSHA != frozen || current.CIRepairRounds != before.CIRepairRounds || current.PendingEffect != "" {
				t.Fatalf("rejected review changed task=%+v (%v)", current, readErr)
			}
			mail, readErr := f.db.PendingActorMessages(f.ctx, before.ID, store.LeadActorID(before.ID))
			if readErr != nil || len(mail) != 0 {
				t.Fatalf("rejected review enqueued Lead mail: %+v (%v)", mail, readErr)
			}
			t.Log("Lead messages=0 and task revision unchanged")
		})
	}
}

func TestIssue375ReviewEntryFinalFetchFailure(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.commitCandidate("candidate")
	f.seedPR17()
	frozen := f.originBase()
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ReviewedBaseSHA, task.ResumeState, task.ReviewRounds = frozen, store.Reviewing, 2
		task.CIRepairRounds = 1
	})
	task := f.claimQueued()
	before := task
	cause := errors.New("connection reset on final Git fetch")
	const secret = "ghp_issue375FixtureSecret"
	worktrees := &finalFetchFailureWorktrees{WorktreeManager: f.engine.Worktrees}
	f.engine.Worktrees = worktrees
	f.engine.GitHub = &boundaryReadHost{strictPRHost: f.host, afterIssue: func() {
		worktrees.failure = fmt.Errorf("%w\r\ntoken=%s %s", cause, secret, strings.Repeat("padding ", 400))
	}}
	err := f.engine.review(f.ctx, &task, f.repo)
	if !errors.Is(err, cause) || !errors.Is(err, merge.ErrFetchBase) || !strings.Contains(err.Error(), cause.Error()) ||
		strings.Contains(err.Error(), secret) || strings.ContainsAny(err.Error(), "\r\n") || len(err.Error()) > 300 {
		t.Fatalf("final fetch lost bounded and redacted cause: %v", err)
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil || current.Revision != before.Revision || current.State != store.Reviewing ||
		current.ReviewedBaseSHA != frozen || current.CIRepairRounds != 1 || current.PendingEffect != "" || f.reviews != 0 {
		t.Fatalf("failed final fetch changed task=%+v or started %d reviewers (%v)", current, f.reviews, err)
	}
	mail, err := f.db.PendingActorMessages(f.ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(mail) != 0 {
		t.Fatalf("failed fetch enqueued Lead mail: %+v (%v)", mail, err)
	}
}

func TestIssue375ExplicitReviewConvergenceBoundary(t *testing.T) {
	f := newStrictFixture(t, "manual")
	staleHead := f.commitCandidate("previous")
	head := f.commitCandidate("current")
	f.seedPR17()
	frozen := f.originBase()
	f.host.frozenBase = frozen
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ResumeState, task.ReviewRounds = store.Running, 2
	})
	task := f.claimQueued()
	before := task
	ws, err := f.engine.Worktrees.Prepare(f.ctx, f.repo, task.IssueNumber, 1)
	if err != nil {
		t.Fatal(err)
	}
	host := &boundaryReadHost{strictPRHost: f.host, staleLifecycleHead: staleHead,
		onConverge: func() { f.advanceOrigin("convergence") }}
	f.engine.GitHub = host
	if err := f.engine.enterExplicitReview(f.ctx, &task, f.repo, ws, head, ""); err != nil {
		t.Fatal(err)
	}
	if host.lifecycleReads != 2 || f.host.branchReads != 1 {
		t.Fatalf("expected one convergent re-read and branch proof, got %d and %d", host.lifecycleReads, f.host.branchReads)
	}
	f.requireBoundaryDrift(before, frozen, store.Running)
}

func TestIssue375SavedReviewBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, policy string
		resumeSaved  bool
	}{
		{name: "automatic continuation", policy: "auto-if-green", resumeSaved: true},
		{name: "manual continuation", policy: "manual", resumeSaved: true},
		{name: "manual detached finish", policy: "manual"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrictFixture(t, tc.policy)
			head := f.commitCandidate("candidate")
			f.seedPR17()
			frozen := f.originBase()
			f.host.frozenBase = frozen
			f.seedMergingAdmission(func(task *store.Task) {
				task.Branch, task.PRNumber = strictIssueBranch, 17
				task.ReviewedBaseSHA, task.ResumeState, task.ReviewRounds = frozen, store.Reviewing, 2
				task.ReviewedSHA, task.ReviewReport = head, "saved verdict"
				task.ReviewedIssueDigest = issueReviewDigest("")
			})
			task := f.claimQueued()
			before := task
			host := &boundaryReadHost{strictPRHost: f.host}
			f.engine.GitHub = host
			if tc.policy == "manual" {
				host.afterIssue = func() { f.advanceOrigin("saved contract") }
			} else {
				// afterReview has already read the contract and passed its
				// early Git gate before this second PR snapshot.
				host.afterIssue = func() {
					host.afterPR = func() { f.advanceOrigin("saved evidence") }
				}
			}
			if tc.resumeSaved {
				if err := f.engine.review(f.ctx, &task, f.repo); err != nil {
					t.Fatal(err)
				}
			} else {
				ws, err := f.engine.Worktrees.Prepare(f.ctx, f.repo, task.IssueNumber, 1)
				if err != nil {
					t.Fatal(err)
				}
				if err := f.engine.afterReview(f.ctx, &task, f.repo, ws); err != nil {
					t.Fatal(err)
				}
			}
			f.requireBoundaryDrift(before, frozen, store.Running)
			if _, err := f.db.OpenAttention(f.ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("stale outcome opened an approval: %v", err)
			}
		})
	}
}

func TestIssue375LockedMergeContractBoundary(t *testing.T) {
	for _, name := range []string{"bound", "legacy unbound"} {
		t.Run(name, func(t *testing.T) {
			f := newStrictFixture(t, "auto-if-green")
			head := f.commitCandidate("candidate")
			f.seedPR17()
			frozen := f.originBase()
			f.host.frozenBase = frozen
			f.seedMergingAdmission(func(task *store.Task) {
				task.Branch, task.PRNumber = strictIssueBranch, 17
				task.ReviewedBaseSHA, task.ResumeState, task.ReviewRounds = frozen, store.Merging, 2
				task.ReviewedSHA, task.ReviewReport = head, "saved verdict"
				if name == "bound" {
					task.ReviewedIssueDigest = issueReviewDigest("")
				}
			})
			task := f.claimMerging()
			before := task
			f.engine.GitHub = &boundaryReadHost{strictPRHost: f.host, afterIssue: func() {
				f.advanceOrigin("locked contract")
			}}
			if err := f.engine.merge(f.ctx, &task, f.repo); err != nil {
				t.Fatal(err)
			}
			f.requireBoundaryDrift(before, frozen, store.Queued)
			runs, err := f.db.Runs(f.ctx, task.ID, false)
			if err != nil || len(runs) != 0 || f.host.mergeCalls != 0 ||
				f.host.issueCloseCalls != 0 || len(f.host.deletedBranches) != 0 {
				t.Fatalf("stale merge opened runs=%+v or wrote remotely (merges=%d closes=%d deletes=%v): %v",
					runs, f.host.mergeCalls, f.host.issueCloseCalls, f.host.deletedBranches, err)
			}
		})
	}
}

func TestIssue375QueueKeepsPinnedReviewBoundary(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.repo.GitMergeQueue = &config.GitMergeQueue{}
	head := f.commitCandidate("candidate")
	f.seedPR17()
	f.host.pr.ChecksGreen, f.host.pr.ChecksPending = false, true
	frozen := f.originBase()
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ReviewedBaseSHA, task.ResumeState, task.ReviewRounds = frozen, store.Reviewing, 2
	})
	task := f.claimQueued()
	f.engine.GitHub = &boundaryReadHost{strictPRHost: f.host, afterIssue: func() {
		f.advanceOrigin("queue target moves")
		f.host.pr.ChecksGreen, f.host.pr.ChecksPending = true, false
	}}
	if err := f.engine.review(f.ctx, &task, f.repo); err != nil {
		t.Fatal(err)
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil || f.originBase() == frozen || current.State != store.ReadyToMerge ||
		current.ReviewedBaseSHA != frozen || current.ReviewedSHA != head ||
		current.BaseDriftRounds != 0 || current.ReviewRounds != 3 || f.reviews != 1 || f.host.mergeCalls != 0 {
		t.Fatalf("queue review lost its pinned candidate: task=%+v reviewers=%d merge calls=%d err=%v",
			current, f.reviews, f.host.mergeCalls, err)
	}
}

// The base mismatch verdict keeps the ErrStaleReview classification but its
// wording must name the base SHAs only, never the HEAD mismatch text the
// sentinel carries.
func TestReviewBaseMismatchNamesTheMovedBaseOnly(t *testing.T) {
	pr := merge.PullRequest{Number: 17, BaseSHA: reviewMovedBase}
	err := reviewBaseMismatch(pr, reviewFrozenBase)
	if !errors.Is(err, merge.ErrStaleReview) {
		t.Fatalf("base mismatch lost the stale review classification: %v", err)
	}
	want := fmt.Sprintf("review base moved: PR #%d base SHA expected %s, got %s",
		17, snapshotSHA(reviewFrozenBase), snapshotSHA(reviewMovedBase))
	if err.Error() != want {
		t.Fatalf("base mismatch wording = %q, want %q", err.Error(), want)
	}
	if strings.Contains(err.Error(), "head") {
		t.Fatalf("base mismatch wording still claims a HEAD difference: %q", err.Error())
	}
	if !strings.Contains(err.Error(), snapshotSHA(reviewFrozenBase)) ||
		!strings.Contains(err.Error(), snapshotSHA(reviewMovedBase)) {
		t.Fatalf("base mismatch lost the expected/actual base SHA summaries: %q", err.Error())
	}
}
