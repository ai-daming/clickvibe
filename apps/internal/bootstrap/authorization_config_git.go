// Repo-local commit identity application for the authorization configuration
// step (authorization_config.go, Issue #1026). Every Git invocation runs with
// a sanitized context: variables that could redirect the repository location
// or inject configuration (GIT_DIR, GIT_COMMON_DIR, GIT_CONFIG*) are removed
// and the global/system configuration is explicitly pointed at the empty
// device, so the write is anchored to the selected repository at its own
// path even when the caller's environment injects overrides. A path that
// resolves inside a different repository (for example an arbitrary
// descendant of a parent repository) is refused: `-C descendant config
// --local` would otherwise write the parent repository's configuration.
package bootstrap

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// blockedGitEnv lists the environment variables removed before every Git
// invocation: each can redirect the repository location or force additional
// configuration onto the command.
var blockedGitEnv = map[string]bool{
	"GIT_DIR":              true,
	"GIT_WORK_TREE":        true,
	"GIT_INDEX_FILE":       true,
	"GIT_OBJECT_DIRECTORY": true,
	"GIT_COMMON_DIR":       true,
	"GIT_CONFIG":           true,
	"GIT_CONFIG_GLOBAL":    true,
	"GIT_CONFIG_SYSTEM":    true,
	"GIT_CONFIG_COUNT":     true,
}

// sanitizeGitEnv returns the process environment with every Git context
// override that could redirect the repository location or inject
// configuration removed, and the global/system configuration pointed at the
// empty device. The result never carries GIT_CONFIG_KEY_*/VALUE_* entries.
func sanitizeGitEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if blockedGitEnv[key] || strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
}

// gitRepoRoot resolves the repository root the selected path belongs to,
// with the sanitized environment. It returns an error when the path is not a
// usable repository.
func gitRepoRoot(ctx context.Context, git, path string, env []string) (string, error) {
	cmd := exec.CommandContext(ctx, git, "-C", path, "rev-parse", "--show-toplevel")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return "", errors.New("git resolved no repository root")
	}
	return filepath.Clean(root), nil
}

// applyCommitIdentity writes the confirmed commit identity repo-locally into
// the selected project repositories. It uses the verified Git binary from
// the run's component results, never global Git configuration, and verifies
// that each selected path is itself a repository root before writing, so a
// parent repository is never written through a descendant path. An
// interruption or per-repository failure keeps the repositories already
// updated: the writes are idempotent, so re-running the entry completes a
// partially updated repository consistently.
func applyCommitIdentity(ctx context.Context, req AuthRequest, projects []p.Project, in InitConfigInputs) *AuthResult {
	name, email := strings.TrimSpace(in.CommitName), strings.TrimSpace(in.CommitEmail)
	if name == "" && email == "" {
		return nil // no identity confirmed this run; existing identities stay
	}
	if name == "" || email == "" {
		return &AuthResult{Status: AuthNeedsAction, Detail: "a commit identity needs both a name and an email; nothing was written", RecoveryHint: "re-run this entry and confirm both the commit name and the commit email"}
	}
	if strings.ContainsAny(name, "\x00\r\n") || strings.ContainsAny(email, "\x00\r\n") {
		return &AuthResult{Status: AuthNeedsAction, Detail: "the confirmed commit identity contains control characters; nothing was written", RecoveryHint: "re-run this entry and confirm a plain commit name and email"}
	}
	git, ok := verifiedGitPath(req.Results)
	if !ok {
		return &AuthResult{Status: AuthNeedsAction, Detail: "no verified Git binary is available for the repo-local commit identity; nothing was written", RecoveryHint: "re-run this entry so the Git component is verified first"}
	}
	env := sanitizeGitEnv()
	for _, pr := range projects {
		if ctx.Err() != nil {
			return &AuthResult{Status: AuthCancelled, Detail: "commit identity application was interrupted; repositories already updated keep their identity", RecoveryHint: "re-run this entry to resume; valid configuration is kept"}
		}
		if pr.Path == "" {
			continue
		}
		// Verify the selected path is the repository that would receive the
		// write before anything is written: a path that resolves inside a
		// different repository (a descendant) would otherwise update that
		// repository's local configuration instead.
		root, err := gitRepoRoot(ctx, git, pr.Path, env)
		if err != nil {
			return &AuthResult{
				Status:       AuthNeedsAction,
				Detail:       roleBound("the selected path " + roleSafe(pr.Path) + " is not a usable Git repository; nothing was written for it"),
				RecoveryHint: "check that " + roleSafe(pr.Path) + " is a repository the current account can read, then re-run this entry; repositories already updated keep their identity",
			}
		}
		// Git reports the physical root (symlinks resolved), so the
		// comparison is directory-aware: a symlinked alias of the root
		// itself is accepted; a descendant still resolves to a strict
		// ancestor and stays refused.
		if !sameDirPath(root, pr.Path) {
			return &AuthResult{
				Status:       AuthNeedsAction,
				Detail:       roleBound("the selected path " + roleSafe(pr.Path) + " resolves inside the repository rooted at " + roleSafe(root) + "; the identity is written only to the repository root itself, and nothing was written"),
				RecoveryHint: "re-run this entry with the repository root as the first repository path",
			}
		}
		// Repo-local only: no --global, no --system. The repository's own
		// commit identity is untouched unless the customer confirmed a new
		// one this run.
		for _, kv := range [][2]string{{"user.name", name}, {"user.email", email}} {
			cmd := exec.CommandContext(ctx, git, "-C", pr.Path, "config", "--local", kv[0], kv[1])
			cmd.Env = env
			if err := cmd.Run(); err != nil {
				detail := "writing the repo-local commit identity for project " + roleSafe(pr.Name) + " failed at " + kv[0] + ": " + configWriteFailure(err)
				if kv[0] == "user.email" {
					detail += "; user.name was already updated for this repository this run"
				}
				return &AuthResult{
					Status:       AuthNeedsAction,
					Detail:       roleBound(detail),
					RecoveryHint: "check that " + roleSafe(pr.Path) + " is a repository the current account can write, then re-run this entry; re-running completes a partially updated repository",
				}
			}
		}
	}
	return nil
}

// verifiedGitPath resolves the Git binary from the run's verified component
// results, never from the ambient environment.
func verifiedGitPath(results []CheckResult) (string, bool) {
	for _, r := range results {
		if r.Component != CompGit || r.Status != StatusReady || r.Resolved == "" {
			continue
		}
		exe := filepath.Join(r.Resolved, "git")
		if hostGOOS == "windows" {
			exe += ".exe"
		}
		if _, err := os.Stat(exe); err == nil {
			return exe, true
		}
	}
	return "", false
}
