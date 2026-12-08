package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/mergequeue"
)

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
