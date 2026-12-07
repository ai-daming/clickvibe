package runner

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestTargetBindingReplacesHistoricalTrackingRefs(t *testing.T) {
	for _, tc := range []struct{ historical, target string }{
		{historical: "release", target: "release/v2"},
		{historical: "release/v2", target: "release"},
	} {
		t.Run(tc.historical+" to "+tc.target, func(t *testing.T) {
			ctx := t.Context()
			origin := newOriginRepo(t)
			w := newWorktrees(t, origin)
			repo := testRepo("unused")
			oldTip := originTip(t, origin)
			gitT(t, origin, "update-ref", "refs/heads/"+tc.historical, oldTip)
			historical := repo
			historical.BaseBranch = tc.historical
			if got, err := w.fetchTarget(ctx, historical); err != nil || got != oldTip {
				t.Fatalf("historical fetch = %q, %v, want %s", got, err, oldTip)
			}
			replacement := pushOriginSideBranch(t, origin, "replacement.txt")
			gitT(t, origin, "update-ref", "-d", "refs/heads/"+tc.historical)
			gitT(t, origin, "update-ref", "refs/heads/"+tc.target, replacement)
			db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 100)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			engine := &Engine{Store: db, Worktrees: w}
			now := time.Now().UTC()
			if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
				t.Fatal(err)
			}
			if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{
				IssueKey: repo.Repo + "#1", Repo: repo.Repo, IssueNumber: 1,
				Title: "Update docs", State: store.Queued, CreatedAt: now, BaseBranch: tc.target,
			}}, nil); err != nil {
				t.Fatal(err)
			}
			task, found, err := db.Claim(ctx, 1, []string{repo.Repo})
			if err != nil || !found {
				t.Fatalf("claim = %t, %v", found, err)
			}
			bound, err := engine.resolveTaskTarget(ctx, &task, repo, true)
			if err != nil {
				t.Fatalf("bind replacement target: %v", err)
			}
			stored, err := db.Task(ctx, task.ID)
			if err != nil || bound.BaseBranch != tc.target || stored.EffectiveBaseBranch != tc.target {
				t.Fatalf("binding = %q, stored = %q, error = %v", bound.BaseBranch, stored.EffectiveBaseBranch, err)
			}
			cache := w.cacheDir(w.Root, repoOwner(repo), repoName(repo))
			if got := gitT(t, cache, "rev-parse", "FETCH_HEAD^{commit}"); got != replacement {
				t.Fatalf("binding snapshot = %s, want replacement tip %s", got, replacement)
			}
		})
	}
}
