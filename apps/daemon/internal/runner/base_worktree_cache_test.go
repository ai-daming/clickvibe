package runner

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestFetchBaseReplacesHistoricalTrackingRefs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		old, target string
		packed      bool
	}{
		{name: "loose parent", old: "release", target: "release/v2"},
		{name: "loose children", old: "release/v2", target: "release"},
		{name: "packed parent", old: "release", target: "release/v2", packed: true},
		{name: "packed children", old: "release/v2", target: "release", packed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			origin := newOriginRepo(t)
			w := newWorktrees(t, origin)
			repo := testRepo("unused")
			cache := w.cacheDir(w.Root, "octo", "demo")
			oldTip := originTip(t, origin)
			gitT(t, origin, "update-ref", "refs/heads/"+tc.old, oldTip)
			repo.BaseBranch = tc.old
			ws, err := w.Prepare(ctx, repo, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			oldTracking := "refs/remotes/origin/" + tc.old
			if got := gitT(t, cache, "rev-parse", oldTracking); got != oldTip {
				t.Fatalf("historical tracking tip = %s, want %s", got, oldTip)
			}
			const unrelated = "refs/remotes/origin/release-next"
			gitT(t, cache, "update-ref", unrelated, oldTip)
			gitT(t, cache, "update-ref", "refs/tags/local-only", oldTip)
			if tc.target == "release" {
				gitT(t, cache, "update-ref", "refs/remotes/origin/release/v1", oldTip)
			}
			if tc.packed {
				gitT(t, cache, "pack-refs", "--all")
			}
			gitT(t, cache, "config", "--add", "remote.origin.fetch", "+refs/heads/*:refs/remotes/mirror/*")
			gitT(t, cache, "config", "remote.origin.prune", "true")
			gitT(t, cache, "config", "remote.origin.pruneTags", "true")

			replacementTip, err := pushOriginCommitE(origin, "replacement.txt")
			if err != nil {
				t.Fatal(err)
			}
			gitT(t, origin, "update-ref", "-d", "refs/heads/"+tc.old)
			gitT(t, origin, "update-ref", "refs/heads/"+tc.target, replacementTip)
			repo.BaseBranch = tc.target
			state := installCountedGitShim(t)
			got, err := w.FetchBase(ctx, repo, ws)
			if err != nil || got != replacementTip {
				t.Fatalf("FetchBase = %s, %v, want %s", got, err, replacementTip)
			}
			if attempts := shimAttempts(t, state, "fetch"); attempts != 1 {
				t.Fatalf("replacement fetch attempts = %d, want 1", attempts)
			}
			if tip := gitT(t, ws.Dir, "rev-parse", "refs/remotes/origin/"+tc.target); tip != replacementTip {
				t.Fatalf("linked worktree tracking tip = %s, want %s", tip, replacementTip)
			}
			refs := gitT(t, cache, "for-each-ref", "--format=%(refname)", "refs/remotes", "refs/tags")
			wantRefs := []string{"refs/remotes/origin/" + tc.target, unrelated, "refs/tags/local-only"}
			sort.Strings(wantRefs)
			want := strings.Join(wantRefs, "\n")
			if refs != want {
				t.Fatalf("cache refs = %q, want %q", refs, want)
			}
		})
	}
}

func TestFetchBaseTrackingConflictLockFailure(t *testing.T) {
	ctx := t.Context()
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	repo := testRepo("unused")
	tip := originTip(t, origin)
	const branch = "release/ghp_a12345678901234567890123456789012345"
	repo.BaseBranch = branch
	gitT(t, origin, "update-ref", "refs/heads/"+branch, tip)
	ws, err := w.Prepare(ctx, repo, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	cache := w.cacheDir(w.Root, "octo", "demo")
	track := "refs/remotes/origin/" + branch
	if err := os.WriteFile(filepath.Join(cache, track+".lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, origin, "update-ref", "-d", "refs/heads/"+branch)
	gitT(t, origin, "update-ref", "refs/heads/release", tip)
	repo.BaseBranch = "release"
	state := installCountedGitShim(t)
	got, err := w.FetchBase(ctx, repo, ws)
	if got != "" || err == nil || !strings.Contains(err.Error(), "refresh tracking ref") ||
		!strings.Contains(err.Error(), "cannot lock ref") {
		t.Fatalf("FetchBase = %q, %v, want tracking lock failure", got, err)
	}
	if strings.Contains(err.Error(), branch) || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatal("tracking lock failure exposed a credential or newline")
	}
	if attempts := shimAttempts(t, state, "fetch"); attempts != 1 {
		t.Fatalf("fetch attempts with a local lock failure = %d, want 1", attempts)
	}
	if got := gitT(t, cache, "rev-parse", track); got != tip {
		t.Fatalf("locked tracking ref = %s, want %s", got, tip)
	}
}
