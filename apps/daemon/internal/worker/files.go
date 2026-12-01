package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"runtime"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
)

func canonicalTargets(files []string) ([]string, error) {
	result := make([]string, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, name := range files {
		if name == "" || name == "." || name == ".." || path.IsAbs(name) || path.Clean(name) != name ||
			strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\\x00") {
			return nil, fmt.Errorf("invalid repository-relative worker path %q", name)
		}
		for _, component := range strings.Split(name, "/") {
			if strings.EqualFold(component, ".git") {
				return nil, fmt.Errorf("worker path %q refers to Git metadata", name)
			}
		}
		key := comparablePath(name)
		if _, found := seen[key]; !found {
			result = append(result, name)
			seen[key] = struct{}{}
		}
	}
	return result, nil
}

func comparablePath(name string) string {
	if runtime.GOOS == "darwin" {
		return strings.ToLower(name)
	}
	return name
}

func covers(parent, child string) bool {
	return child == parent || strings.HasPrefix(child, parent+"/")
}

func overlaps(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	for _, left := range a {
		for _, right := range b {
			left, right := comparablePath(left), comparablePath(right)
			if covers(left, right) || covers(right, left) {
				return true
			}
		}
	}
	return false
}

func validateChanges(files, targets []string) error {
	if len(targets) == 0 {
		return nil
	}
	for _, name := range files {
		if !slices.ContainsFunc(targets, func(target string) bool { return covers(target, name) }) {
			return fmt.Errorf("worker changed %q outside its file assignment", name)
		}
	}
	return nil
}

func changedFiles(ctx context.Context, workspace runner.Workspace) ([]string, error) {
	if workspace.BaseSHA == "" {
		return nil, fmt.Errorf("worker worktree has no frozen base")
	}
	var names []string
	git := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = workspace.Dir
		for _, assignment := range os.Environ() {
			key, _, _ := strings.Cut(assignment, "=")
			if !strings.HasPrefix(key, "GIT_") {
				cmd.Env = append(cmd.Env, assignment)
			}
		}
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("collect worker changed files: %w", err)
		}
		for name := range strings.SplitSeq(string(out), "\x00") {
			if name != "" {
				names = append(names, name)
			}
		}
		return nil
	}
	// Disable rename detection so both ends of a rename must be assigned.
	if err := git("diff", "--no-ext-diff", "--no-renames", "--name-only", "-z", workspace.BaseSHA, "--"); err != nil {
		return nil, err
	}
	if err := git("ls-files", "--others", "--exclude-standard", "-z"); err != nil {
		return nil, err
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}
