package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/mergequeue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// proxyGuardShim is installed as git on PATH ahead of the real binary. It
// resolves the real Git first through CLICKVIBE_TEST_REAL_GIT, records every
// check-ref-format ref argument in CLICKVIBE_TEST_GIT_CALL_LOG, and requires
// both proxy variables to carry the daemon-configured proxy for those
// validations before delegating every command to the real Git.
const proxyGuardShim = `#!/bin/sh
real=${CLICKVIBE_TEST_REAL_GIT:?'CLICKVIBE_TEST_REAL_GIT must point at the real Git binary'}
if [ "$1" = "check-ref-format" ]; then
	ref=
	for arg in "$@"; do
		case $arg in
		-*) ;;
		*) ref=$arg ;;
		esac
	done
	printf '%s\n' "$ref" >>"$CLICKVIBE_TEST_GIT_CALL_LOG"
	if [ "$HTTPS_PROXY" != "socks5h://configured.invalid:1080" ] ||
		[ "$https_proxy" != "socks5h://configured.invalid:1080" ]; then
		echo 'check-ref-format: configured proxy missing' >&2
		exit 1
	fi
fi
exec "$real" "$@"
`

func TestGitDeliverBareRepository(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://inherited.invalid:3128")
	t.Setenv("https_proxy", "http://inherited.invalid:3129")
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	source := filepath.Join(root, "source")
	runTestGit(t, root, "init", "--bare", origin)
	runTestGit(t, root, "init", "-b", "dev", source)
	runTestGit(t, source, "config", "user.name", "ClickVibe Test")
	runTestGit(t, source, "config", "user.email", "clickvibe-test@example.invalid")
	runTestGit(t, source, "commit", "--allow-empty", "-m", "base")
	runTestGit(t, source, "push", origin, "dev")
	runTestGit(t, source, "checkout", "-b", "reviewed")
	if err := os.WriteFile(filepath.Join(source, "verified"), []byte("approved change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, source, "add", "verified")
	runTestGit(t, source, "commit", "-m", "reviewed change")
	runTestGit(t, source, "push", origin, "reviewed")
	head := runTestGit(t, source, "rev-parse", "HEAD")
	configPath := filepath.Join(root, "config.json")
	body, err := json.Marshal(map[string]any{
		"node_id": "native", "state_dir": filepath.Join(root, "state"),
		"proxy": "socks5h://configured.invalid:1080",
		"repos": []any{map[string]any{
			"repo": "local/delivery", "base_branch": "dev",
			"git_merge_queue": map[string]any{
				"remote": origin,
				"check_command": `test "$HTTPS_PROXY" = socks5h://configured.invalid:1080 &&
test "$https_proxy" = "$HTTPS_PROXY" || { echo 'configured proxy missing' >&2; exit 1; }
grep -qx 'approved change' verified`,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	// After fixture setup, place the proxy-guard shim ahead of the real Git
	// so the daemon's ref validations run with the configured proxy or fail
	// with a safe diagnostic instead of inheriting ambient proxy variables.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := filepath.Join(root, "git-shim", "bin")
	if err := os.MkdirAll(shimDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(proxyGuardShim), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CLICKVIBE_TEST_REAL_GIT", realGit)
	callLog := filepath.Join(root, "git-shim", "calls.log")
	t.Setenv("CLICKVIBE_TEST_GIT_CALL_LOG", callLog)
	var out bytes.Buffer
	args := []string{
		"git-deliver", "--config", configPath, "--repo", "local/delivery",
		"--task", "custom-issue-1", "--ref", "refs/heads/reviewed", "--head", head,
	}
	if err := runWithUserIO(args, nil, &out, &out); err != nil {
		t.Fatalf("git-deliver: %v\n%s", err, out.String())
	}
	var result mergequeue.Result
	if err := json.NewDecoder(&out).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if tip := runTestGit(t, origin, "rev-parse", "refs/heads/dev"); tip != result.Candidate {
		t.Fatalf("dev = %s, expected tested candidate %s", tip, result.Candidate)
	}
	runTestGit(t, origin, "merge-base", "--is-ancestor", head, result.Candidate)
	out.Reset()
	if err := runWithUserIO(args, nil, &out, &out); err != nil {
		t.Fatalf("repeat git-deliver: %v\n%s", err, out.String())
	}
	if tip := runTestGit(t, origin, "rev-parse", "refs/heads/dev"); tip != result.Candidate {
		t.Fatalf("repeat unexpectedly advanced dev to %s", tip)
	}
	// Queue.Submit must run the first two ref validations with the daemon
	// proxy: the destination branch before the reviewed source ref.
	data, err := os.ReadFile(callLog)
	if err != nil {
		t.Fatal(err)
	}
	refs := strings.Fields(string(data))
	if len(refs) < 2 {
		t.Fatalf("expected at least two logged ref validations, got %d: %q", len(refs), string(data))
	}
	if refs[0] != "refs/heads/dev" || refs[1] != "refs/heads/reviewed" {
		t.Fatalf("first two ref validations = %v, want destination refs/heads/dev then source refs/heads/reviewed", refs[:2])
	}
}

func TestGitDeliverReconcilesPublishedCandidateFromExistingCache(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	source := filepath.Join(root, "source")
	runTestGit(t, root, "init", "--bare", origin)
	runTestGit(t, root, "init", "-b", "dev", source)
	runTestGit(t, source, "config", "user.name", "ClickVibe Test")
	runTestGit(t, source, "config", "user.email", "clickvibe-test@example.invalid")
	runTestGit(t, source, "commit", "--allow-empty", "-m", "base")
	base := runTestGit(t, source, "rev-parse", "HEAD")
	runTestGit(t, source, "switch", "-c", "reviewed")
	runTestGit(t, source, "commit", "--allow-empty", "-m", "reviewed")
	head := runTestGit(t, source, "rev-parse", "HEAD")
	runTestGit(t, source, "switch", "dev")
	runTestGit(t, source, "merge", "--no-ff", "-m", "published candidate", "reviewed")
	candidate := runTestGit(t, source, "rev-parse", "HEAD")
	runTestGit(t, source, "commit", "--allow-empty", "-m", "later dev")
	tip := runTestGit(t, source, "rev-parse", "HEAD")
	runTestGit(t, source, "push", origin, "dev", "reviewed")

	const repo = "local/delivery"
	state := filepath.Join(root, "state")
	configPath := filepath.Join(root, "config.json")
	body, err := json.Marshal(map[string]any{
		"node_id": "native", "state_dir": state,
		"repos": []any{map[string]any{
			"repo": repo, "base_branch": "dev",
			"git_merge_queue": map[string]any{"remote": origin, "check_command": "true"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(cfg.WorkRoot, "local__delivery", "repo.git")
	runTestGit(t, root, "init", "--bare", cache)
	runTestGit(t, cache, "remote", "add", "origin", origin)
	runTestGit(t, cache, "fetch", "origin", "refs/heads/dev:refs/remotes/origin/dev")

	db, err := store.Open(cfg.Database, eventRetention)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()
	lane := mergequeue.Lane(repo, "dev", origin)
	entry, err := db.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: lane, TaskID: "standalone:prior", Ref: "refs/heads/reviewed", Head: head,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetMergeQueueState(t.Context(), []store.MergeQueueEntry{entry},
		store.MergeQueued, store.MergePublishing, base, candidate, ""); err != nil {
		t.Fatal(err)
	}
	err = db.Close()
	db = nil
	if err != nil {
		t.Fatal(err)
	}

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(`#!/bin/sh
for arg do
  case "$arg" in
    fetch|push) echo "unexpected $arg during cached reconciliation" >&2; exit 80 ;;
  esac
done
exec "$CV_TEST_REAL_GIT" "$@"
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CV_TEST_REAL_GIT", realGit)
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))

	var out bytes.Buffer
	if err := runWithUserIO([]string{
		"git-deliver", "--config", configPath, "--repo", repo,
		"--task", "prior", "--ref", "refs/heads/reviewed", "--head", head,
	}, nil, &out, &out); err != nil {
		t.Fatalf("reconcile cached candidate: %v\n%s", err, out.String())
	}
	var result mergequeue.Result
	if err := json.NewDecoder(&out).Decode(&result); err != nil || result.Candidate != candidate {
		t.Fatalf("result = %+v, err = %v, want %s", result, err, candidate)
	}
	db, err = store.Open(cfg.Database, eventRetention)
	if err != nil {
		t.Fatal(err)
	}
	landed, err := db.MergeQueueEntry(t.Context(), lane, entry.TaskID)
	if err != nil || landed.State != store.MergeMerged {
		t.Fatalf("queue entry = %+v, err = %v", landed, err)
	}
	if got := runTestGit(t, origin, "rev-parse", "refs/heads/dev"); got != tip {
		t.Fatalf("dev = %s, want unchanged tip %s", got, tip)
	}
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	got, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, got)
	}
	return strings.TrimSpace(string(got))
}
