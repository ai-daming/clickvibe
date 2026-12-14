package runner_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type continueLabelClient struct {
	mu          sync.Mutex
	repoLabels  map[string][]string
	issueLabels map[string][]string
	changed     chan struct{}
}

func newContinueLabelClient() *continueLabelClient {
	return &continueLabelClient{
		repoLabels:  map[string][]string{},
		issueLabels: map[string][]string{},
		changed:     make(chan struct{}, 1),
	}
}

func (c *continueLabelClient) notify() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

func (c *continueLabelClient) setIssueLabels(repo string, number int, names ...string) {
	c.mu.Lock()
	c.issueLabels[strings.ToLower(repo)+"#"+strconv.Itoa(number)] = append([]string(nil), names...)
	c.mu.Unlock()
	c.notify()
}

func (c *continueLabelClient) currentIssueLabels(repo string, number int) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	got := append([]string(nil), c.issueLabels[strings.ToLower(repo)+"#"+strconv.Itoa(number)]...)
	slices.Sort(got)
	return got
}

func (c *continueLabelClient) ListRepositoryLabels(_ context.Context, repo config.Repo) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.repoLabels[strings.ToLower(repo.Repo)]...), nil
}

func (c *continueLabelClient) EnsureLabel(_ context.Context, repo config.Repo, name, _, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := strings.ToLower(repo.Repo)
	for _, existing := range c.repoLabels[key] {
		if strings.EqualFold(existing, name) {
			return nil
		}
	}
	c.repoLabels[key] = append(c.repoLabels[key], name)
	return nil
}

func (c *continueLabelClient) ListIssueLabels(_ context.Context, repo config.Repo, number int) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.issueLabels[strings.ToLower(repo.Repo)+"#"+strconv.Itoa(number)]...), nil
}

func (c *continueLabelClient) AddIssueLabel(_ context.Context, repo config.Repo, number int, label string) error {
	c.mu.Lock()
	key := strings.ToLower(repo.Repo) + "#" + strconv.Itoa(number)
	c.issueLabels[key] = append(c.issueLabels[key], label)
	c.mu.Unlock()
	c.notify()
	return nil
}

func (c *continueLabelClient) RemoveIssueLabel(_ context.Context, repo config.Repo, number int, label string) error {
	c.mu.Lock()
	key := strings.ToLower(repo.Repo) + "#" + strconv.Itoa(number)
	kept := c.issueLabels[key][:0]
	for _, name := range c.issueLabels[key] {
		if !strings.EqualFold(name, label) {
			kept = append(kept, name)
		}
	}
	c.issueLabels[key] = kept
	c.mu.Unlock()
	c.notify()
	return nil
}

func awaitProjectedLabels(t *testing.T, ctx context.Context, client *continueLabelClient, repo string, number int, want ...string) {
	t.Helper()
	expected := append([]string(nil), want...)
	slices.Sort(expected)
	for {
		got := client.currentIssueLabels(repo, number)
		if slices.Equal(got, expected) {
			return
		}
		select {
		case <-client.changed:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for labels %s#%d = %v (last saw %v): %v", repo, number, expected, got, ctx.Err())
		}
	}
}

type closedIssueGitHub struct {
	issueReads int
}

func (g *closedIssueGitHub) GetIssue(_ context.Context, repo config.Repo, _ string) (issue.Issue, error) {
	g.issueReads++
	return issue.Issue{Repo: repo.Repo, Number: 1, Title: "Update docs", State: "closed"}, nil
}

func (g *closedIssueGitHub) CloseIssue(context.Context, config.Repo, int) error {
	return errors.New("unexpected CloseIssue on closed source issue")
}

func (g *closedIssueGitHub) GetPR(context.Context, config.Repo, int) (merge.PullRequest, error) {
	return merge.PullRequest{}, errors.New("unexpected GetPR on continued round without PR")
}

func (g *closedIssueGitHub) GetCommit(context.Context, config.Repo, string) (merge.Commit, error) {
	return merge.Commit{}, errors.New("unexpected GetCommit")
}

func (g *closedIssueGitHub) GetPRLifecycle(context.Context, config.Repo, int) (merge.PullRequest, error) {
	return merge.PullRequest{}, errors.New("unexpected GetPRLifecycle on continued round without PR")
}

func (g *closedIssueGitHub) FindPR(context.Context, config.Repo, string) (merge.PullRequest, bool, error) {
	return merge.PullRequest{}, false, errors.New("unexpected FindPR")
}

func (g *closedIssueGitHub) CreatePR(context.Context, config.Repo, string, string, string) (merge.PullRequest, error) {
	return merge.PullRequest{}, errors.New("unexpected CreatePR")
}

func (g *closedIssueGitHub) UpdatePRBody(context.Context, config.Repo, int, string) error {
	return errors.New("unexpected UpdatePRBody")
}

func (g *closedIssueGitHub) GetBranchSHA(context.Context, config.Repo, string) (string, bool, error) {
	return "", false, errors.New("unexpected GetBranchSHA")
}

func (g *closedIssueGitHub) DeleteBranch(context.Context, config.Repo, string) error {
	return errors.New("unexpected DeleteBranch")
}

// TestContinueRoundLabelProjection verifies the production LabelProjector
// across both continued-round outcomes from issue #478: an ordinary round 2
// merge replaces clickvibe:partial with clickvibe:merged, and a round 2
// cancelled because the source Issue closed removes every managed label
// (including clickvibe:partial) while keeping DeliveryHistory intact.
// This lives in package runner_test because internal/service imports
// internal/runner, so package runner tests cannot import service directly.
func TestContinueRoundLabelProjection(t *testing.T) {
	newRepo := func() config.Repo {
		return config.Repo{
			Repo:                     "testorg/project",
			Enabled:                  true,
			BaseBranch:               "main",
			MergePolicy:              "auto-if-green",
			MaxWorkersPerTask:        1,
			WorkerTurnTimeoutMinutes: 30,
			MaxReviewRounds:          3,
			Roles: config.Roles{
				Lead:     config.Role{Backend: config.BackendCodex},
				Worker:   config.Role{Backend: config.BackendPi},
				Reviewer: config.Role{Backend: config.BackendClaude},
			},
		}
	}

	seedMergedPartial := func(t *testing.T, ctx context.Context, db *store.Store, repo config.Repo) store.Task {
		t.Helper()
		now := time.Now().UTC()
		if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
			t.Fatal(err)
		}
		if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{
			IssueKey:    repo.Repo + "#1",
			Repo:        repo.Repo,
			IssueNumber: 1,
			Title:       "Update docs",
			State:       store.Merged,
			CreatedAt:   now,
		}}, nil); err != nil {
			t.Fatal(err)
		}
		tasks, _, err := db.Tasks(ctx, store.Filter{Repo: repo.Repo})
		if err != nil || len(tasks) != 1 {
			t.Fatalf("seeded task: %+v (%v)", tasks, err)
		}
		updated, err := db.UpdateTask(ctx, tasks[0].ID, store.Merged, func(task *store.Task) error {
			task.Branch = "clickvibe/issue-1"
			task.PRNumber = 17
			task.PRURL = "https://example.test/pull/17"
			task.PartialDelivery = &store.TaskPartialDelivery{
				TurnID:    2,
				Deferred:  []string{"真实机构验收"},
				Remaining: "- [ ] 真实机构验收",
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}

	startProjector := func(t *testing.T, db *store.Store, repo config.Repo, client *continueLabelClient) (context.Context, func()) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		projector := &service.LabelProjector{
			Client:   client,
			Repos:    service.Repos{Config: config.Config{NodeID: "n", Repos: []config.Repo{repo}}, Store: db},
			HintPoll: 5 * time.Millisecond,
			Interval: time.Hour,
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			projector.Run(ctx)
		}()
		stop := func() {
			cancel()
			<-done
		}
		return ctx, stop
	}

	t.Run("ordinary-round-two-projects-merged-and-drops-partial", func(t *testing.T) {
		t.Parallel()
		db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		repo := newRepo()
		client := newContinueLabelClient()
		round1 := seedMergedPartial(t, context.Background(), db, repo)
		ctx, stop := startProjector(t, db, repo, client)
		defer stop()

		awaitProjectedLabels(t, ctx, client, repo.Repo, 1, "clickvibe:partial")

		var continued store.Task
		if err := db.Change(ctx, func(tx *store.Tx) error {
			var err error
			continued, err = hitl.Apply(ctx, tx, round1.ID, "continue", hitl.ChannelControlAPI, nil)
			return err
		}); err != nil {
			t.Fatalf("continue: %v", err)
		}
		awaitProjectedLabels(t, ctx, client, repo.Repo, 1, "clickvibe:queued")

		claimed, found, err := db.Claim(ctx, 1, []string{repo.Repo})
		if err != nil || !found || claimed.State != store.Running {
			t.Fatalf("claim round 2: found=%t task=%+v err=%v", found, claimed, err)
		}
		awaitProjectedLabels(t, ctx, client, repo.Repo, 1, "clickvibe:in-progress")

		merged, err := db.UpdateTask(ctx, claimed.ID, store.Running, func(task *store.Task) error {
			task.State = store.Merged
			task.Branch = "clickvibe/issue-1-r2"
			task.PRNumber = 18
			task.PRURL = "https://example.test/pull/18"
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		awaitProjectedLabels(t, ctx, client, repo.Repo, 1, "clickvibe:merged")

		if merged.PartialDelivery != nil || !reflect.DeepEqual(merged.DeliveryHistory, continued.DeliveryHistory) {
			t.Fatalf("finished round 2 lost history or regained partial record: %+v", merged)
		}
		err = db.Change(ctx, func(tx *store.Tx) error {
			_, err := hitl.Apply(ctx, tx, merged.ID, "continue", hitl.ChannelControlAPI, nil)
			return err
		})
		var unavailable *store.ContinueUnavailableError
		if !errors.As(err, &unavailable) || unavailable.State != store.Merged {
			t.Fatalf("replay continue on finished round 2 = %v, want *store.ContinueUnavailableError(merged)", err)
		}
	})

	t.Run("closed-source-issue-cancel-drops-managed-labels-and-keeps-history", func(t *testing.T) {
		t.Parallel()
		db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		repo := newRepo()
		client := newContinueLabelClient()
		client.setIssueLabels(repo.Repo, 1, "bug")
		round1 := seedMergedPartial(t, context.Background(), db, repo)
		ctx, stop := startProjector(t, db, repo, client)
		defer stop()

		awaitProjectedLabels(t, ctx, client, repo.Repo, 1, "bug", "clickvibe:partial")

		var continued store.Task
		if err := db.Change(ctx, func(tx *store.Tx) error {
			var err error
			continued, err = hitl.Apply(ctx, tx, round1.ID, "continue", hitl.ChannelControlAPI, nil)
			return err
		}); err != nil {
			t.Fatalf("continue: %v", err)
		}
		awaitProjectedLabels(t, ctx, client, repo.Repo, 1, "bug", "clickvibe:queued")

		claimed, found, err := db.Claim(ctx, 1, []string{repo.Repo})
		if err != nil || !found || claimed.State != store.Running {
			t.Fatalf("claim round 2: found=%t task=%+v err=%v", found, claimed, err)
		}
		gh := &closedIssueGitHub{}
		engine := runner.Engine{
			Store:       db,
			GitHub:      gh,
			ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil },
		}
		if err := engine.Run(ctx, claimed); err != nil {
			t.Fatalf("round 2 run on closed source issue: %v", err)
		}
		awaitProjectedLabels(t, ctx, client, repo.Repo, 1, "bug")

		final, err := db.Task(ctx, round1.ID)
		if err != nil {
			t.Fatal(err)
		}
		if final.State != store.Cancelled || final.PartialDelivery != nil || gh.issueReads != 1 ||
			!reflect.DeepEqual(final.DeliveryHistory, continued.DeliveryHistory) {
			t.Fatalf("cancelled continued round = %+v (issue reads=%d), want cancelled with preserved history %+v",
				final, gh.issueReads, continued.DeliveryHistory)
		}
	})
}
