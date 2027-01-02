package team

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

type trustedToolDirsKey struct{}

func trustedToolDirsFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	dirs, _ := ctx.Value(trustedToolDirsKey{}).([]string)
	return dirs
}

// prepareToolchainEnv freezes one Runner snapshot for the launch and its
// probes. Only this snapshot supplies directory grants to the sandbox.
func (t *team) prepareToolchainEnv(ctx context.Context, work, tmp string, env, extraWritable []string) (context.Context, []string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, prepared := ctx.Value(trustedToolDirsKey{}).([]string); prepared {
		return ctx, env, nil
	}
	dirs, err := procenv.TrustedToolDirs(t.toolchainDirs(), work, toolchainEnvWritable(env, nil, tmp, extraWritable))
	if err != nil {
		return ctx, nil, err
	}
	ctx = context.WithValue(ctx, trustedToolDirsKey{}, dirs)
	if len(dirs) == 0 {
		return ctx, env, nil
	}
	path := procenv.ControlledPath(work, dirs, filepath.SplitList(toolEnvPath(env)))
	return ctx, replaceToolPATH(env, path), nil
}

func replaceToolPATH(env, path []string) []string {
	item := "PATH=" + strings.Join(path, string(filepath.ListSeparator))
	return append(overrideEnv(env, []string{item}), item)
}

// removeConfiguredToolPath keeps the assembled managed environment for
// member shell calls. Those calls apply the live directory snapshot anew.
func removeConfiguredToolPath(env, dirs []string) []string {
	if len(dirs) == 0 {
		return env
	}
	var path []string
	for _, entry := range filepath.SplitList(toolEnvPath(env)) {
		if !containsString(dirs, entry) {
			path = append(path, entry)
		}
	}
	return replaceToolPATH(env, path)
}
