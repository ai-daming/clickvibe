// Repository ownership for clickvibe-server: one OS-backed writer per
// project repository, across every installation root, data directory and
// listen address. The lock file lives in the repository's Git common
// directory — the only location two independent Server processes pointing
// at the same repository share — and is held through node.Lock for the
// whole process lifetime, released only when the Server exits. Canonical
// identity resolves symlinks and linked worktrees: a checkout, any linked
// worktree of the same repository and a symlink alias all collapse to one
// identity, so no two roots can both write one repository. This file is
// the ownership mechanism's only home; main.go carries only the call.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// repoLockName is the ownership lock file inside a repository's Git common
// directory. Git itself writes its own locks beside it, so a normal
// repository directory is writable here by construction.
const repoLockName = "clickvibe-server.lock"

// repoIdentityTimeout bounds one repository's identity query.
const repoIdentityTimeout = 10 * time.Second

// canonicalRepoIdentity resolves a project path to the repository's
// canonical ownership identity: its Git common directory with every
// symlink resolved. Without --path-format=absolute support an older Git
// answers relative to the repository, which is normalized here.
func canonicalRepoIdentity(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, repoIdentityTimeout)
	defer cancel()
	common, err := gitCommonDir(ctx, path)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(path, common)
	}
	resolved, err := filepath.EvalSymlinks(common)
	if err != nil {
		return "", fmt.Errorf("repository identity: %w", err)
	}
	return resolved, nil
}

// gitCommonDir asks Git for the repository's common directory. A Git
// without --path-format support falls back to the plain form, whose
// relative answer the caller normalizes.
func gitCommonDir(ctx context.Context, path string) (string, error) {
	run := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", path}, args...)...).Output()
		if err != nil {
			return "", fmt.Errorf("repository identity: %s is not a usable Git repository", path)
		}
		common := strings.TrimSpace(string(out))
		if common == "" {
			return "", fmt.Errorf("repository identity: git answered no common directory for %s", path)
		}
		return common, nil
	}
	if common, err := run("rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil {
		return common, nil
	}
	return run("rev-parse", "--git-common-dir")
}

// lockProjectRepositories takes one ownership lock per distinct project
// repository before any host opens the repository, and returns the
// lifetime release. Two configured projects collapsing to one canonical
// repository are refused before any lock is held: one Server writing the
// same repository through two names is the same defect this lock prevents
// across processes. The returned function is idempotent-safe for the
// single deferred call site.
func lockProjectRepositories(ctx context.Context, projects []p.Project) (func(), error) {
	noop := func() {}
	seen := map[string]string{}
	var held []*os.File
	for _, pr := range projects {
		id, err := canonicalRepoIdentity(ctx, pr.Path)
		if err != nil {
			closeFiles(held)
			return nil, fmt.Errorf("project %s: %w", pr.Name, err)
		}
		if prev, dup := seen[id]; dup {
			closeFiles(held)
			return nil, fmt.Errorf("project %s: the repository is already configured as project %s (the same repository through a linked worktree or alias)", pr.Name, prev)
		}
		lock, err := node.Lock(filepath.Join(id, repoLockName))
		if err != nil {
			closeFiles(held)
			return nil, fmt.Errorf("project %s: %s", pr.Name, repoLockFailure(err, id))
		}
		seen[id] = pr.Name
		held = append(held, lock)
	}
	if len(held) == 0 {
		return noop, nil
	}
	return func() { closeFiles(held) }, nil
}

func closeFiles(files []*os.File) {
	for _, f := range files {
		f.Close()
	}
}

// repoLockFailure reduces a lock error to a bounded, actionable cause. A
// held lock surfaces as EWOULDBLOCK (Unix flock) or a sharing violation
// wrapped into EWOULDBLOCK (Windows open), both released automatically
// when the owning Server exits.
func repoLockFailure(err error, id string) string {
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return "the repository is owned by another running clickvibe-server: it holds " + filepath.Join(id, repoLockName)
	}
	return "the repository ownership lock could not be taken: " + err.Error()
}
