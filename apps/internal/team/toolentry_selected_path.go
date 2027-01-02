package team

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// stageToolEntries gives the selected executables stable precedence when
// PATH directory order would shadow any of them. Each launch gets its own
// directory so a later configuration cannot reuse stale staged links.
func stageToolEntries(entries, dirs []string, tmp string, force bool) (string, error) {
	shadowed := force
	for _, entry := range entries {
		name := strings.TrimSuffix(filepath.Base(entry), exeSuffix())
		for _, dir := range dirs {
			if dir == filepath.Dir(entry) {
				break
			}
			if _, ok := toolchainDirExecutable(dir, name); ok {
				shadowed = true
				break
			}
		}
	}
	if !shadowed {
		return "", nil
	}
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return "", fmt.Errorf("development tools: prepare the task directory: %w", err)
	}
	stage, err := os.MkdirTemp(tmp, "devtool-bin-")
	if err != nil {
		return "", fmt.Errorf("development tools: create the selected-entries bin directory: %w", err)
	}
	for _, entry := range entries {
		name := filepath.Base(entry)
		if err := os.Symlink(entry, filepath.Join(stage, name)); err != nil {
			_ = os.RemoveAll(stage)
			return "", fmt.Errorf("development tools: stage the selected %s entry: %w", name, err)
		}
	}
	return stage, nil
}

// prependToolDirs prepends the selected-entries bin
// directory (when one was staged) and then the tools' directories to the
// composed additions' PATH, in requirement order, so children of the
// command resolve each configured tool to exactly its selected entry,
// ahead of the ambient PATH.
func prependToolDirs(stage string, dirs []string, additions, env []string) []string {
	if stage != "" {
		dirs = append([]string{stage}, dirs...)
	}
	if len(dirs) == 0 {
		return additions
	}
	for _, a := range additions {
		if path, ok := strings.CutPrefix(a, "PATH="); ok {
			for i := len(dirs) - 1; i >= 0; i-- {
				path = toolchainPath(dirs[i], path)
			}
			return append(overrideEnv(additions, []string{"PATH=" + path}), "PATH="+path)
		}
	}
	path := toolEnvPath(env)
	for i := len(dirs) - 1; i >= 0; i-- {
		path = toolchainPath(dirs[i], path)
	}
	return append(additions, "PATH="+path)
}

// selectedToolPath preserves the precedence of selected managed companions
// when several families contribute different executable directories.
func selectedToolPath(plan *toolPlan, resolved map[toolenv.Tool]*resolvedTool, additions []string, tmp string, env []string) ([]string, error) {
	var entries []string
	for _, req := range plan.required {
		res := resolved[req.tool]
		if res == nil {
			continue
		}
		entries = appendUnique(entries, res.entry)
		if req.tool == toolenv.JDK {
			for _, name := range []string{"java", "javac"} {
				if entry, ok := toolchainDirExecutable(res.binDir, name); ok {
					entries = appendUnique(entries, entry)
				}
			}
		}
		for _, entry := range res.companions {
			entries = appendUnique(entries, entry)
		}
	}

	search := filepath.SplitList(toolEnvPath(env))
	for _, item := range additions {
		if path, ok := strings.CutPrefix(item, "PATH="); ok {
			search = filepath.SplitList(path)
			break
		}
	}
	stage, err := stageToolEntries(entries, search, tmp, false)
	if err != nil {
		return nil, err
	}
	return prependToolDirs(stage, nil, additions, env), nil
}
