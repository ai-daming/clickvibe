package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Model CLIs, their fallback shell and the project's own checks all launch
// inside the same write boundary. Endpoint variables never grant paths.
func runIsolated(ctx context.Context, argv []string, dir, input string, env, endpoint []string) (string, error) {
	return runIsolatedNotify(ctx, argv, dir, input, env, endpoint, nil, nil)
}

func runIsolatedNotify(ctx context.Context, argv []string, dir, input string, env, endpoint []string, notify func(pid int), onOutput func()) (string, error) {
	boxed, err := sandboxArgv(argv, dir, writableDirs(env))
	if err != nil {
		return "", fmt.Errorf("filesystem isolation: %w", err)
	}
	managedCodex(boxed, argv)
	for _, entry := range env {
		if tmp, ok := strings.CutPrefix(entry, "TMPDIR="); ok {
			env = append(env, "GOMODCACHE="+filepath.Join(tmp, "go-mod"), "npm_config_cache="+filepath.Join(tmp, "npm"), "PIP_CACHE_DIR="+filepath.Join(tmp, "pip"))
			break
		}
	}
	return runCommandNotify(ctx, boxed, dir, input, append(endpoint, env...), notify, onOutput)
}

func (t *team) runCheck(ctx context.Context, argv []string, wt string) (string, error) {
	// Worker IDs cannot contain '@'. Checks never reuse a member's scratch.
	env, err := t.memberEnv(&member{id: "@checks"})
	if err != nil {
		return "", err
	}
	// A check is a subprocess of this claim too: record its group for the
	// crash sweep, like every model session. The check command runs in its
	// own group (Setpgid), so its pid is the group id.
	return runIsolatedNotify(ctx, argv, wt, "", env, nil, t.recordSession, nil)
}

func (t *team) buildCache() (string, error) {
	if cache := os.Getenv("GOCACHE"); cache != "" {
		return t.prepareCache(cache)
	}
	if root, err := os.UserCacheDir(); err == nil && filepath.IsAbs(root) {
		if path, err := t.prepareCache(filepath.Join(root, "go-build")); err == nil {
			return path, nil
		}
	}
	return t.prepareCache(filepath.Join(t.dir, "gocache"))
}

// Validate before MkdirAll: a bad inherited cache must not even create
// directories in the project. Only standard OS path aliases are allowed.
func (t *team) prepareCache(cache string) (string, error) {
	if !filepath.IsAbs(cache) {
		return "", fmt.Errorf("inherited GOCACHE %q is not an absolute path", cache)
	}
	cache = filepath.Clean(cache)
	real, err := expectedSandboxPath(cache)
	if err != nil {
		return "", err
	}
	for parent := cache; ; parent = filepath.Dir(parent) {
		if _, err := os.Lstat(parent); os.IsNotExist(err) && parent != filepath.Dir(parent) {
			continue
		}
		if parent != string(filepath.Separator) {
			if _, err := normalizeSandboxDir(parent); err != nil {
				return "", err
			}
		}
		break
	}
	for _, path := range []string{t.repo, t.dir} {
		if path == "" {
			continue
		}
		protected, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		if path == t.dir && real == filepath.Join(protected, "gocache") {
			continue
		}
		if containsPath(real, protected) || containsPath(protected, real) {
			return "", fmt.Errorf("GOCACHE %s overlaps %s", cache, path)
		}
	}
	if err := os.MkdirAll(cache, 0700); err != nil {
		return "", fmt.Errorf("create cache %s: %w", cache, err)
	}
	return cache, nil
}

func containsPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}
