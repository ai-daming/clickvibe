package runner

// Local-origin coverage for the task target binding lifecycle (daemon.md
// §3.3): an explicit Issue target must bind from an exact origin fetch before
// any actor starts and stay immutable across resume after the repository
// default changes, while a declared target missing from the origin must
// pause the claimed task before any actor or Issue activity and leave the
// target unbound for a later, human-approved retry.

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// baseBranchIssueHost counts Issue reads: binding and its pause must happen
// before any Lead or remote Issue activity.
type baseBranchIssueHost struct {
	GitHub
	reads int
}

func (h *baseBranchIssueHost) GetIssue(_ context.Context, _ config.Repo, _ string) (issue.Issue, error) {
	h.reads++
	return issue.Issue{}, errors.New("unexpected issue read during target binding")
}

func TestBaseBranchTargetBinding(t *testing.T) {
	origin := newOriginRepo(t)
	releaseTip := originTip(t, origin)
	gitT(t, origin, "update-ref", "refs/heads/release/9.x", releaseTip)
	// Advance main past the release tip so the bound fetch is provably the
	// declared target's tip, never the repository default's.
	seed := filepath.Join(filepath.Dir(origin), "seed")
	gitT(t, seed, "commit", "--allow-empty", "-m", "advance main")
	gitT(t, seed, "push", "-q", origin, "refs/heads/main")
	if mainTip := originTip(t, origin); mainTip == releaseTip {
		t.Fatalf("main did not advance past the release tip")
	}

	// newTask discovers one task with an explicit Base Branch declaration and
	// claims it the way the scheduler does, so the engine observes the same
	// freshly claimed Running row as production.
	newTask := func(t *testing.T, db *store.Store, number int, declared string) store.Task {
		t.Helper()
		ctx := context.Background()
		repo := config.Repo{Repo: "octo/demo", BaseBranch: "main"}
		now := time.Now().UTC()
		if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
			t.Fatal(err)
		}
		if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{
			IssueKey: repo.Repo + "#" + strconv.Itoa(number), Repo: repo.Repo, IssueNumber: number,
			Title: "target", State: store.Queued, BaseBranch: declared, CreatedAt: now,
		}}, nil); err != nil {
			t.Fatal(err)
		}
		claimed, found, err := db.Claim(ctx, 1, []string{repo.Repo})
		if err != nil || !found {
			t.Fatalf("claim: %v %v", found, err)
		}
		if claimed.State != store.Running {
			t.Fatalf("claimed state = %q, want running", claimed.State)
		}
		return claimed
	}

	t.Run("explicit target binds from the origin fetch and survives a default change", func(t *testing.T) {
		db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		w := newWorktrees(t, origin)
		engine := &Engine{Store: db, Worktrees: w}
		repo := config.Repo{Repo: "octo/demo", BaseBranch: "main"}

		claimed := newTask(t, db, 11, "release/9.x")
		if _, err := engine.resolveTaskTarget(context.Background(), &claimed, repo, true); err != nil {
			t.Fatalf("bind explicit target: %v", err)
		}
		if claimed.EffectiveBaseBranch != "release/9.x" {
			t.Fatalf("effective target = %q, want release/9.x", claimed.EffectiveBaseBranch)
		}
		if fetched := gitT(t, filepath.Join(w.Root, "octo__demo", "repo.git"),
			"rev-parse", "refs/remotes/origin/release/9.x"); fetched != releaseTip {
			t.Fatalf("bound fetch = %q, want the declared origin tip %q", fetched, releaseTip)
		}

		// A daemon restart and a changed repository default must not rebind:
		// the resumed entry resolves the stored target without consulting the
		// new default, which does not even exist on the origin.
		resumed, err := db.Task(context.Background(), claimed.ID)
		if err != nil {
			t.Fatal(err)
		}
		changed := repo
		changed.BaseBranch = "develop"
		bound, err := engine.resolveTaskTarget(context.Background(), &resumed, changed, true)
		if err != nil {
			t.Fatalf("resume after default change: %v", err)
		}
		if bound.BaseBranch != "release/9.x" || resumed.EffectiveBaseBranch != "release/9.x" {
			t.Fatalf("resumed target = %q / %q, want the immutable release/9.x binding",
				bound.BaseBranch, resumed.EffectiveBaseBranch)
		}
	})

	t.Run("missing declared target pauses before actors", func(t *testing.T) {
		db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		w := newWorktrees(t, origin)
		repo := config.Repo{Repo: "octo/demo", BaseBranch: "main"}
		host := &baseBranchIssueHost{}
		leadRuns := 0
		engine := &Engine{
			Store: db, Worktrees: w, GitHub: host,
			ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
			Agent: fakeRole(func(context.Context, AgentRequest, Hooks) (Result, error) {
				leadRuns++
				return Result{}, errors.New("unexpected actor start")
			}),
		}

		// A tag with the requested name must not satisfy a branch lookup.
		gitT(t, origin, "update-ref", "refs/tags/ghost", releaseTip)
		claimed := newTask(t, db, 12, "ghost")
		if err := engine.Run(context.Background(), claimed); err != nil {
			t.Fatalf("run with missing target: %v", err)
		}
		final, err := db.Task(context.Background(), claimed.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.State != store.Reconcile || final.ResumeState != store.Running {
			t.Fatalf("pause state = %q resume %q, want reconcile awaiting a human resume", final.State, final.ResumeState)
		}
		if final.BaseBranch != "ghost" || final.EffectiveBaseBranch != "" {
			t.Fatalf("target after failed fetch = %q / %q, want declaration kept and binding withheld",
				final.BaseBranch, final.EffectiveBaseBranch)
		}
		if host.reads != 0 || leadRuns != 0 {
			t.Fatalf("actors ran before a valid target: issue reads %d, lead runs %d", host.reads, leadRuns)
		}
		if !strings.Contains(final.ReconcileReason, "开发执行阶段暂停") ||
			!strings.Contains(final.ReconcileReason, "couldn't find remote ref") ||
			strings.ContainsAny(final.ReconcileReason, "\r\n") {
			t.Fatalf("pause prompt lost the stage or the bounded redacted cause: %q", final.ReconcileReason)
		}
	})

	t.Run("invalid declaration pauses before actors", func(t *testing.T) {
		for _, body := range []string{"Base Branch: \n", "Base Branch: refs/heads/main", "Base Branch: bad..name"} {
			t.Run(strings.TrimSpace(body), func(t *testing.T) {
				db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				declared, diagnostic := issue.ParseBaseBranch(body)
				claimed := newTask(t, db, 13, declared)
				if diagnostic != "" {
					// Seed the parser's fixed diagnostic as discovery would.
					if err := db.Change(context.Background(), func(tx *store.Tx) error {
						_, err := tx.Exec("UPDATE tasks SET base_branch_error=? WHERE id=?", diagnostic, claimed.ID)
						return err
					}); err != nil {
						t.Fatal(err)
					}
					claimed.BaseBranchError = diagnostic
				}
				host := &baseBranchIssueHost{}
				engine := &Engine{Store: db, Worktrees: newWorktrees(t, origin), GitHub: host,
					ResolveRepo: func(context.Context, string) (config.Repo, error) {
						return config.Repo{Repo: "octo/demo", BaseBranch: "main"}, nil
					}}
				if err := engine.Run(context.Background(), claimed); err != nil {
					t.Fatal(err)
				}
				final, err := db.Task(context.Background(), claimed.ID)
				if err != nil || final.State != store.Reconcile || final.EffectiveBaseBranch != "" ||
					final.PendingEffect != "" || host.reads != 0 || !strings.Contains(final.ReconcileReason, "invalid target branch") {
					t.Fatalf("invalid target escaped the execution gate: %+v, issue reads=%d, %v", final, host.reads, err)
				}
			})
		}
	})
}

func TestTaskTargetDrivesCheckoutDeliveryAndApprovalResume(t *testing.T) {
	f := newStrictFixture(t, "manual")
	const target = "release/9.x"
	defaultTip := f.originBase()
	f.host.advanceOriginDirect("release-only")
	targetTip := f.originBase()
	f.git(f.origin, "update-ref", "refs/heads/"+target, targetTip)
	f.git(f.origin, "update-ref", "refs/heads/main", defaultTip)
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET base_branch=? WHERE issue_key=?", target, f.repo.Repo+"#1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ready := f.dispatch()
	if ready.State != store.ReadyToMerge || ready.EffectiveBaseBranch != target ||
		ready.ReviewedBaseSHA != targetTip || f.host.pr.BaseBranch != target || f.repo.BaseBranch != "main" ||
		len(f.prompts) != 1 || !strings.Contains(f.prompts[0], "You are the Lead for "+f.repo.Repo+" on "+target+".") {
		t.Fatalf("task target did not propagate to checkout, Lead, delivery and review: %+v, PR base=%q", ready, f.host.pr.BaseBranch)
	}
	f.git(f.origin, "merge-base", "--is-ancestor", targetTip, ready.ReviewedSHA)
	// Reload the durable state through a new connection and runner, after
	// the configured default changes and the Issue is rescanned.
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(f.root, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	if err := db.CommitDiscovery(f.ctx, f.repo.Repo, now, []store.Task{{
		IssueKey: ready.IssueKey, Repo: ready.Repo, IssueNumber: ready.IssueNumber,
		Title: ready.Title, State: store.Queued, CreatedAt: ready.CreatedAt, BaseBranch: "main",
	}}, nil); err != nil {
		t.Fatal(err)
	}
	next := *f.engine
	next.Store, next.Guard = db, merge.New(f.host)
	f.db, f.engine, f.repo.BaseBranch = db, &next, "absent-default"
	f.hitl("approve_merge", "")
	final := f.dispatch()
	if final.State != store.Merged || final.EffectiveBaseBranch != target || f.host.pr.BaseBranch != target ||
		f.originBase() != defaultTip || f.host.branchHead(target) == targetTip || f.host.mergeCalls != 1 {
		t.Fatalf("restart retargeted the task or did not land its approved candidate: %+v, writes=%d", final, f.host.mergeCalls)
	}
}

func TestDeletedTargetAtDonePausesBeforeDelivery(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	f.driftOnLead = func(int) bool {
		f.git(f.origin, "update-ref", "-d", "refs/heads/main")
		return false
	}
	final := f.dispatch()
	if final.EffectiveBaseBranch != "main" || final.State != store.Reconcile || final.ResumeState != store.Running ||
		final.PendingEffect != "" || !strings.Contains(final.ReconcileReason, "couldn't find remote ref") ||
		f.host.published != 0 || f.reviews != 0 || f.host.mergeCalls != 0 {
		t.Fatalf("missing default bound at Lead start did not pause at Done: %+v, PR writes=%d, reviews=%d",
			final, f.host.published, f.reviews)
	}
}
