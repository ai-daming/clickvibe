package intakeagent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

func TestIntakeSnapshotRetriesTimedOutFetch(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	origin := t.TempDir()
	if err := os.WriteFile(filepath.Join(origin, "README.md"), []byte("from origin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "README.md"},
		{"-c", "user.name=fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", "seed"},
	} {
		cmd := exec.CommandContext(t.Context(), realGit, args...)
		cmd.Dir = origin
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "real-git-path"), []byte(realGit), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shim, "git"), []byte(`#!/bin/sh
if [ "$7" = fetch ]; then
    marker="${0%/*}/attempts"
    if [ ! -f "$marker" ]; then
        printf 'fetch\n' >> "$marker"
        exec sleep 60
    fi
    printf 'fetch\n' >> "$marker"
fi
exec "$(cat "${0%/*}/real-git-path")" "$@"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir()})
	p.githubRepo = func(string) string { return origin }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	snapshot, cleanup, err := p.prepare(ctx, "test/project", "main", "")
	if err != nil {
		t.Fatalf("prepare after hung fetch: %v", err)
	}
	defer cleanup()
	content, err := os.ReadFile(filepath.Join(snapshot, "README.md"))
	if err != nil || string(content) != "from origin\n" {
		t.Fatalf("snapshot content = %q, err = %v", content, err)
	}
	attempts, err := os.ReadFile(filepath.Join(shim, "attempts"))
	if err != nil || string(attempts) != "fetch\nfetch\n" {
		t.Fatalf("fetch attempts = %q, err = %v", attempts, err)
	}
}

func TestIntakeFetchUsesSeparateBudgetAndHonorsCallerDeadline(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	agent := NewPiAgent(PiOptions{Timeout: time.Nanosecond})
	const ref = "+refs/heads/dev:refs/heads/dev"
	if err := agent.fetch(t.Context(), dir, dir, ref); err != nil {
		t.Fatalf("agent timeout cut off Git fetch: %v", err)
	}

	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if err := agent.fetch(expired, dir, dir, ref); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fetch with expired caller deadline = %v, want deadline exceeded", err)
	}
}

func TestIntakeFetchRetriesTransientRPCTLSFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(`#!/bin/sh
log="${0%/*}/attempts"
n=0
[ -e "$log" ] && n=$(cat "$log")
n=$((n+1))
printf '%s\n' "$n" > "$log"
if [ "$n" = 1 ]; then
	printf '%s\n' 'error: RPC failed; curl 56 GnuTLS recv error (-9): Error decoding the received TLS packet.' >&2
	printf '%s\n' 'error: 29801 bytes of body are still expected' >&2
	printf '%s\n' 'fatal: early EOF' >&2
	exit 128
fi
exit 0
`), 0700); err != nil {
		t.Fatal(err)
	}
	a := NewPiAgent(PiOptions{})
	const ref = "+refs/heads/dev:refs/heads/dev"
	if err := a.fetch(t.Context(), dir, dir, ref); err != nil {
		t.Fatalf("transient RPC/TLS failure was not retried to success: %v", err)
	}
	attempts, err := os.ReadFile(filepath.Join(dir, "attempts"))
	if err != nil || string(attempts) != "2\n" {
		t.Fatalf("attempt log = %q (want final count 2 after one retry), err = %v", attempts, err)
	}
}

func TestIntakeProxyReachesGitAndModelWithoutGitHubCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HTTPS_PROXY", "http://ambient.example")
	t.Setenv("NO_PROXY", ".existing.example")
	t.Setenv("GH_TOKEN", "intake-fixture-secret")
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(`#!/bin/sh
[ "$HTTPS_PROXY" = "http://configured.example" ] || exit 1
[ -n "$GH_CONFIG_DIR" ] && [ -z "$GH_TOKEN" ] || exit 1
case ",$NO_PROXY," in *,".existing.example",*) ;; *) exit 1 ;; esac
case ",$NO_PROXY," in *,".fixture.example",*) ;; *) exit 1 ;; esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	a := NewPiAgent(PiOptions{Proxy: config.Proxy{URL: "http://configured.example", NoProxy: []string{".fixture.example"}}})
	if err := a.fetch(t.Context(), dir, dir, "+refs/heads/dev:refs/heads/dev"); err != nil {
		t.Fatalf("git fetch did not use the daemon proxy or repo credentials: %v", err)
	}
	modelEnv := strings.Join(a.piEnv(nil), "\n")
	if !strings.Contains(modelEnv, "HTTPS_PROXY=http://configured.example") ||
		strings.Contains(modelEnv, "ambient.example") || strings.Contains(modelEnv, "intake-fixture-secret") {
		t.Fatalf("model environment did not preserve the daemon proxy and credential boundary")
	}
}

func TestIntakeClassifiesOnlyKnownReadFailuresForRetry(t *testing.T) {
	a := &gitFetchFailure{diagnostic: "timeout", reason: errTransientGit}
	b := &gitFetchFailure{diagnostic: "proxy authorization", reason: errProxyAuthentication}
	if !Retryable(a) || !Retryable(&codexProviderServerFailure{status: 503}) || Retryable(b) ||
		Retryable(errCodexProviderAuth) || Retryable(errors.New("invalid draft")) {
		t.Fatal("unexpected intake read-retry classification")
	}
}

func TestIntakePiFailureRetainsSafeTransientCategory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pi")
	if err := os.WriteFile(path, []byte(`#!/bin/sh
printf '%s\n' 'HTTP 429 token=example-private-credential' >&2
exit 1
`), 0700); err != nil {
		t.Fatal(err)
	}
	a := NewPiAgent(PiOptions{})
	a.bin = path
	_, err := a.runPi(t.Context(), dir, nil, "fixture", nil, nil, nil, nil)
	if !errors.Is(err, errPiRateLimit) || !Retryable(err) || strings.Contains(err.Error(), "example-private") {
		t.Fatalf("unclassified or unsafe model error: %v", err)
	}
	if !Retryable(piFailureCause("UND_ERR_SOCKET")) || piFailureCause("HTTP 401") != nil {
		t.Fatal("unexpected model failure classification")
	}
}
