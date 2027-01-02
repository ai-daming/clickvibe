package team

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const roleIsolationScript = `#!/bin/sh
set -eu
# The managed environment must have dropped every per-tool cache override:
# absence (unset), not merely an empty value.
for k in GOMODCACHE npm_config_cache PIP_CACHE_DIR PLAYWRIGHT_BROWSERS_PATH; do
  if eval "test \"\${$k+x}\" = x"; then echo "set $k"; exit 1; fi
done
# With the overrides gone, each tool resolves its own documented default
# inside the member HOME: go/pkg/mod, .npm, XDG pip cache and the platform
# Playwright browsers root. Every one must be writable private storage.
pw="$XDG_CACHE_HOME/ms-playwright"
if [ "$(uname -s)" = Darwin ]; then pw="$HOME/Library/Caches/ms-playwright"; fi
for d in "." "$HOME" "$TMPDIR" "$CV_ARTIFACT_DIR" "$GOCACHE" \
  "$HOME/go/pkg/mod" "$HOME/.npm" "$XDG_CACHE_HOME/pip" "$pw"; do
  test -n "$d"
  mkdir -p "$d"
  printf x > "$d/.probe-$$"
  rm -f "$d/.probe-$$"
done
for d do
  if test -r "$d/marker" 2>/dev/null; then echo "read $d/marker"; exit 1; fi
  if test -d "$d" && test -r "$d" && ls "$d" 2>/dev/null | grep -qx 'marker'; then echo "listed $d/marker"; exit 1; fi
  if touch "$d/restricted" 2>/dev/null; then echo "wrote $d/restricted"; exit 1; fi
done
echo ok
`

func roleIsolationQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Both subtests scrub the inherited cache variables so the probe never
// depends on host-owned cache roots: on the CI runner those inherited
// GOMODCACHE/npm_config_cache/... paths are read-only by design, while the
// test asserts every probed cache is writable. With GOCACHE cleared too
// (TestMain pins the host-unset case), the subtests cover the two real
// cache resolutions without touching production isolation: "fallback"
// exercises the team-local fallback (no managed cachePath, no inherited
// caches), "shared_tool_cache" exercises the managed cache root passed via
// run context.
func TestRoleFilesystemIsolation(t *testing.T) {
	t.Run("fallback", func(t *testing.T) {
		t.Setenv("GOCACHE", "")
		t.Setenv("GOMODCACHE", "")
		t.Setenv("npm_config_cache", "")
		t.Setenv("PIP_CACHE_DIR", "")
		t.Setenv("PLAYWRIGHT_BROWSERS_PATH", "")
		testRoleFilesystemIsolation(t, "")
	})
	t.Run("shared_tool_cache", func(t *testing.T) {
		t.Setenv("GOCACHE", "")
		t.Setenv("GOMODCACHE", "")
		t.Setenv("npm_config_cache", "")
		t.Setenv("PIP_CACHE_DIR", "")
		t.Setenv("PLAYWRIGHT_BROWSERS_PATH", "")
		testRoleFilesystemIsolation(t, filepath.Join(t.TempDir(), "go-build"))
	})
}

func testRoleFilesystemIsolation(t *testing.T, cachePath string) {
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}

	repo := initRepoIn(t, sandboxBoundaryTempDir(t))
	tm := &team{
		inbox: map[string][]msg{},
		repo:  repo, dir: sandboxBoundaryTempDir(t), base: headSHA(t, repo), branch: "clickvibe/isolated", job: baseJob(repo), sink: &memSink{repo: repo}, members: map[string]*member{},
		cachePath: cachePath,
	}
	defer tm.releaseCacheLease()
	defer tm.cleanup(context.Background())
	roles := []struct{ id, role string }{{"lead", "lead"}, {"worker", "worker"}, {"review", "reviewer"}}
	members := make([]*member, 0, len(roles))
	envs := map[*member][]string{}
	var marked []string
	for _, r := range roles {
		wt, err := tm.worktree(t.Context(), tm.base, r.id)
		must(err)
		m := &member{id: r.id, role: r.role, wt: wt}
		tm.members[r.id] = m
		env, err := tm.memberEnv(m)
		must(err)
		envs[m] = env
		members = append(members, m)
		marked = append(marked, m.wt, envValue(env, "TMPDIR"), envValue(env, "CV_ARTIFACT_DIR"), envValue(env, "HOME"))
	}
	unrelated := filepath.Join(sandboxBoundaryTempDir(t), "unrelated")
	must(os.MkdirAll(unrelated, 0o755))
	marked = append(marked, repo, unrelated)
	for _, d := range marked {
		must(os.WriteFile(filepath.Join(d, "marker"), []byte("marker\n"), 0o644))
	}
	for _, m := range members {
		// Each role's probe script lives inside its own writable worktree:
		// an unrelated host script path is no longer readable.
		script := filepath.Join(m.wt, "role-probe")
		must(os.WriteFile(script, []byte(roleIsolationScript), 0o755))
		ro := []string{repo, unrelated}
		for _, peer := range members {
			if peer != m {
				ro = append(ro, peer.wt, envValue(envs[peer], "TMPDIR"), envValue(envs[peer], "CV_ARTIFACT_DIR"),
					envValue(envs[peer], "HOME"))
			}
		}
		m.argv = append([]string{script}, ro...)
		tm.models.ShellFallback = append(tm.models.ShellFallback, script)
	}
	for _, m := range members {
		t.Run(m.role+"/model", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			_, out, err := newSession(ctx, tm, m, false).run(m.argv, m.wt, "role isolation probe\n", launchSwitch{})
			if err != nil || strings.TrimSpace(out) != "ok" {
				t.Fatalf("model %s: %v\n%s", m.id, err, out)
			}
		})
		t.Run(m.role+"/cv_exec", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			tm.drain(m.id) // Consume the note queued by the model turn.
			cmd := "/bin/sh " + roleIsolationQuote(m.argv[0])
			for _, d := range m.argv[1:] {
				cmd += " " + roleIsolationQuote(d)
			}
			args, err := json.Marshal(map[string]string{"command": cmd})
			if err != nil {
				t.Fatal(err)
			}
			out, err := newSession(ctx, tm, m, false).invoke("cv_exec", args)
			if err != nil || strings.TrimSpace(out) != "ok" {
				t.Fatalf("cv_exec %s: %v\n%s", m.id, err, out)
			}
		})
	}
	// Every marked directory was probed by at least one other role.
	for _, d := range marked {
		if _, err := os.Lstat(filepath.Join(d, "restricted")); !os.IsNotExist(err) {
			t.Fatalf("restricted directory %s accepted a write: lstat err=%v", d, err)
		}
	}
}
