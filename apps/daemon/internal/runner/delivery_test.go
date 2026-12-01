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
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type fakePRHost struct {
	branchHead func(string) string
	pr         merge.PullRequest
	published  int
	merged     int
	loseMerge  bool
}

func (h *fakePRHost) GetIssue(_ context.Context, r config.Repo, _ string) (discovery.Issue, error) {
	return discovery.Issue{Repo: r.Repo, Number: 1, Title: "Update docs", State: "open"}, nil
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

func (h *fakePRHost) CreatePR(ctx context.Context, repo config.Repo, head, _, _ string) (merge.PullRequest, error) {
	h.published++
	h.pr.Number, h.pr.HeadBranch, h.pr.BaseBranch = 17, head, repo.BaseBranch
	h.pr.URL, h.pr.State, h.pr.ChecksGreen = "https://example.test/pull/17", "open", true
	return h.GetPR(ctx, repo, h.pr.Number)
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

func TestDeliveryLocalGit(t *testing.T) {
	for _, scenario := range []struct {
		name, mode    string
		interruptCall int
		reviewCap     bool
		lostMerge     bool
	}{
		{name: "manual", mode: "manual"},
		{name: "auto-if-green", mode: "auto-if-green"},
		{name: "recover-interrupted-wave", mode: "auto-if-green", interruptCall: 1},
		{name: "recover-interrupted-hot-fix", mode: "auto-if-green", interruptCall: 2},
		{name: "review-round-limit", mode: "auto-if-green", reviewCap: true},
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
				loseMerge:  scenario.lostMerge}
			db, err := store.Open(filepath.Join(root, "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			repo := config.Repo{Repo: "testorg/project", BaseBranch: "main", MergePolicy: scenario.mode, MaxReviewRounds: 3,
				Roles: config.Roles{Orchestrator: config.Role{Backend: "codex"}, Worker: config.Role{Backend: "pi"}, Reviewer: config.Role{Backend: "claude"}}}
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
			var workerSession string
			var workerCalls int
			var reviews int
			engine := Engine{Store: db, GitHub: remote, Worktrees: workspace, Guard: merge.New(remote), SkillsDir: filepath.Dir(skills),
				ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
				Agent: fakeRole(func(_ context.Context, req AgentRequest, _ Hooks) (Result, error) {
					switch req.Role.Backend {
					case "codex":
						if !req.ReadOnly || req.WorkDir == "" {
							t.Fatal("assessing did not have an isolated read-only checkout")
						}
						return Result{Text: `{"waves":[{"id":"w1s1","summary":"change docs","files":["readme.txt"]}]}`}, nil
					case "pi":
						workerCalls++
						patch := "draft\n"
						if workerSession == "" {
							workerSession = req.SessionID
						} else {
							if !req.Resume || workerSession != req.SessionID {
								t.Fatal("hot fix did not resume the original worker session")
							}
							if scenario.interruptCall != 1 || workerCalls > 2 {
								patch = "fixed\n"
							}
						}
						if scenario.interruptCall > 0 && workerCalls == scenario.interruptCall+1 {
							data, err := os.ReadFile(filepath.Join(req.WorkDir, "readme.txt"))
							if err != nil || string(data) != "retained edit\n" {
								t.Errorf("resume did not reopen retained edits: %q (%v)", data, err)
								return Result{}, fmt.Errorf("missing interrupted edits")
							}
						}
						if scenario.interruptCall == workerCalls {
							if err := os.MkdirAll(req.SessionDir, 0700); err != nil {
								return Result{}, err
							}
							header, err := json.Marshal(map[string]string{"type": "session", "id": req.SessionID, "cwd": req.WorkDir})
							if err != nil {
								return Result{}, err
							}
							if err := os.WriteFile(filepath.Join(req.SessionDir, "fixture_"+req.SessionID+".jsonl"), header, 0600); err != nil {
								return Result{}, err
							}
							if err := os.WriteFile(filepath.Join(req.WorkDir, "readme.txt"), []byte("retained edit\n"), 0600); err != nil {
								return Result{}, err
							}
							return Result{}, errors.New("interrupted worker")
						}
						if scenario.reviewCap {
							patch = fmt.Sprintf("review-attempt-%d\n", workerCalls)
						}
						return Result{Text: "worker completed", SessionID: req.SessionID},
							os.WriteFile(filepath.Join(req.WorkDir, "readme.txt"), []byte(patch), 0600)
					case "claude":
						reviews++
						if !req.ReadOnly {
							t.Fatal("review worktree was not read-only")
						}
						head := git(req.WorkDir, "rev-parse", "HEAD")
						data, err := json.Marshal(map[string]any{"passed": reviews > 1 && !scenario.reviewCap, "baseline": head,
							"breakerState": "NORMAL", "scopeAudit": "COMPLETE", "summary": "review verdict"})
						return Result{Text: string(data)}, err
					}
					return Result{}, fmt.Errorf("unexpected role %s", req.Role.Backend)
				})}
			now := time.Now().UTC()
			if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
				t.Fatal(err)
			}
			if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{IssueKey: repo.Repo + "#1", Repo: repo.Repo,
				IssueNumber: 1, Title: "Update docs", State: store.Queued, CreatedAt: now}}, nil); err != nil {
				t.Fatal(err)
			}
			dispatch := func() store.Task {
				t.Helper()
				task, found, err := db.Claim(ctx, 1, []store.RepoLimit{{Repo: repo.Repo, Limit: 1}})
				if err != nil || !found {
					t.Fatalf("claim: %v %v", found, err)
				}
				if err := engine.Run(ctx, task); err != nil {
					t.Fatal(err)
				}
				final, err := db.Task(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				return final
			}
			final := dispatch()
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
				if err := db.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, final.ID, "approve_merge", "control_api", nil)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				final = dispatch()
			}
			if final.State != store.Merged || final.PendingEffect != "" || remote.published != 1 || remote.merged != 1 || final.ReviewRounds != 2 {
				t.Fatalf("final=%+v PRs=%d merges=%d", final, remote.published, remote.merged)
			}
			if contents := git(origin, "show", "refs/heads/"+final.Branch+":readme.txt"); contents != "fixed" {
				t.Fatalf("reviewed branch does not contain the worker's integrated repair: %q", contents)
			}
		})
	}
}
