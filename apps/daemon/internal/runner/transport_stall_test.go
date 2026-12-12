package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// transportStallShimTemplate fronts the real git with a shim that records the
// GIT_CONFIG_* transport environment every invocation received, so the test
// asserts the wiring itself against what the child actually saw.
const transportStallShimTemplate = `#!/bin/sh
REAL_GIT="__REAL_GIT__"
STATE="__STATE__"
sub=""
skip=0
for a in "$@"; do
	if [ "$skip" = "1" ]; then skip=0; continue; fi
	case "$a" in
	-c) skip=1 ;;
	-*) ;;
	*) sub="$a"; break ;;
	esac
done
env | grep '^GIT_CONFIG_' > "__STATE__/env-$sub"
exec "$REAL_GIT" "$@"
`

// installTransportStallShim prepends an environment-recording git shim and
// returns the state directory holding the per-subcommand env captures.
func installTransportStallShim(t *testing.T) string {
	t.Helper()
	realGit, err := execLookPath(t)
	if err != nil {
		t.Fatalf("resolve real git before PATH override: %v", err)
	}
	state := t.TempDir()
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer("__REAL_GIT__", realGit, "__STATE__", state).Replace(transportStallShimTemplate)
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return state
}

func execLookPath(t *testing.T) (string, error) {
	t.Helper()
	return exec.LookPath("git")
}

// shimEnv returns what the shim recorded for one subcommand.
func shimEnv(t *testing.T, state, sub string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(state, "env-"+sub))
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatalf("read env capture: %v", err)
	}
	return string(b)
}

// TestRemoteGitVerbsCarryTransportStall pins the runner side of the shared
// transport stall (issue #454): every remote Git verb the worktree manager
// runs receives the low-speed abort configuration through GIT_CONFIG_* env
// entries — argv stays untouched — while local verbs receive none. The
// default tolerates gitexec.DefaultTransportStall of silence; the override
// exists for tests that prove the abort against a real stalling remote.
func TestRemoteGitVerbsCarryTransportStall(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	state := installTransportStallShim(t)
	repo := testRepo("unused")
	ctx := t.Context()
	dir := t.TempDir()
	gitT(t, dir, "init", "-b", "main")

	// A remote fetch runs with the default stall bound.
	if _, err := w.git(ctx, &repo, dir, "fetch", origin, "main"); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	env := shimEnv(t, state, "fetch")
	if !strings.Contains(env, "GIT_CONFIG_COUNT=2") ||
		!strings.Contains(env, "GIT_CONFIG_KEY_0=http.lowSpeedLimit") ||
		!strings.Contains(env, "GIT_CONFIG_VALUE_1=90") {
		t.Fatalf("fetch env missing the default transport stall: %q", env)
	}

	// The override rides the same entries.
	w.transportStall = 7 * time.Second
	if _, err := w.git(ctx, &repo, dir, "fetch", origin, "main"); err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if got := shimEnv(t, state, "fetch"); !strings.Contains(got, "GIT_CONFIG_VALUE_1=7") {
		t.Fatalf("stall override missing: %q", got)
	}

	// A remote read carries the same configuration.
	if _, err := w.git(ctx, &repo, dir, "ls-remote", origin, "refs/heads/main"); err != nil {
		t.Fatalf("ls-remote: %v", err)
	}
	if got := shimEnv(t, state, "ls-remote"); !strings.Contains(got, "GIT_CONFIG_VALUE_1=7") {
		t.Fatalf("ls-remote env missing the stall: %q", got)
	}

	// A local verb receives none of it (only the ambient GIT_CONFIG_NOSYSTEM).
	if _, err := w.git(ctx, nil, dir, "status", "--porcelain"); err != nil {
		t.Fatalf("status: %v", err)
	}
	if got := shimEnv(t, state, "status"); strings.Contains(got, "GIT_CONFIG_COUNT") {
		t.Fatalf("local verb received transport configuration: %q", got)
	}
	if gitexec.DefaultTransportStall != 90*time.Second {
		t.Fatalf("default transport stall changed: %s", gitexec.DefaultTransportStall)
	}
}

// TestBaseFetchHasNoFixedAttemptCutoff pins the production default of the
// bulk base fetch: no fixed per-attempt cutoff exists, so a transfer that
// keeps making progress is never truncated at the same point of every retry.
// The phase budget stays the bound; the attempt-timeout hook exists only for
// tests that exercise the ladder against hangs the transport cannot observe.
func TestBaseFetchHasNoFixedAttemptCutoff(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	if w.fetchAttemptTimeout != 0 {
		t.Fatalf("default per-attempt fetch cutoff = %s, want none", w.fetchAttemptTimeout)
	}
	w.fetchAttemptTimeout = 750 * time.Millisecond
	if w.fetchAttemptTimeout != 750*time.Millisecond {
		t.Fatal("attempt-timeout hook must stay overridable")
	}
}
