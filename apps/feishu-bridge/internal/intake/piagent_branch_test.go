package intake

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// pushBranchContent clones the local bare origin into a scratch worktree
// (initOrigin fixture convention), creates (create) or updates the named
// branch so README.md carries the distinct content, and pushes it.
func pushBranchContent(t *testing.T, bare, branch, content string, create bool) {
	t.Helper()
	work := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = gitEnv("")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("clone", "--quiet", bare, work)
	run("-C", work, "config", "user.email", "t@t")
	run("-C", work, "config", "user.name", "t")
	if create {
		run("-C", work, "checkout", "-b", branch)
	} else {
		run("-C", work, "checkout", branch)
	}
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	run("-C", work, "add", "-A")
	run("-C", work, "commit", "-qm", "content")
	run("-C", work, "push", "-q", "origin", branch)
}

// writeRealGitWrapper drops a pass-through launcher that execs the real git
// binary by absolute path. A bare symlink cannot serve here: macOS /usr/bin/git
// is a dispatcher that resolves the tool from the invoked name, so a link
// named "real-git" makes the Apple shim fail with exit 72 before any
// subcommand runs, and every pass-through probe (check-ref-format) fails.
func writeRealGitWrapper(t *testing.T, dir, git string) {
	t.Helper()
	script := "#!/bin/sh\nexec " + shellQuoteCodex(git) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "real-git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

func readSnapshotFile(t *testing.T, snap, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(snap, name))
	if err != nil {
		t.Fatalf("read snapshot %s: %v", name, err)
	}
	return string(data)
}

// requireBranchPreparationFailure asserts the typed wrapper: the validated
// branch is named, the cause stays reachable through Unwrap, and the
// message is one bounded, single line.
func requireBranchPreparationFailure(t *testing.T, err error, wantBranch string) *branchPreparationError {
	t.Helper()
	var bpe *branchPreparationError
	if !errors.As(err, &bpe) {
		t.Fatalf("expected typed branchPreparationError, got %T: %v", err, err)
	}
	if bpe.branch != wantBranch {
		t.Fatalf("typed error names branch %q, want %q", bpe.branch, wantBranch)
	}
	if bpe.Unwrap() == nil {
		t.Fatal("typed error lost the wrapped cause")
	}
	msg := err.Error()
	if !strings.Contains(msg, `"`+wantBranch+`"`) || !strings.Contains(msg, "preparation failed") {
		t.Fatalf("diagnostic misses branch context: %q", msg)
	}
	if strings.ContainsAny(msg, "\r\n") || len(msg) > 512 {
		t.Fatalf("diagnostic not single-line bounded: %q", msg)
	}
	return bpe
}

// warmBranchCache runs one ordinary default-route prepare to populate the
// bare cache and its TTL entry.
func warmBranchCache(t *testing.T, p *PiAgent, ctx context.Context) {
	t.Helper()
	snap, cleanup, err := p.prepare(ctx, "acme/app", "v2", "")
	if err != nil {
		t.Fatalf("warm-up prepare: %v", err)
	}
	if got := readSnapshotFile(t, snap, "README.md"); got != "hello" {
		t.Fatalf("warm snapshot content = %q, want hello", got)
	}
	cleanup()
}

// TestPrepareExplicitBranchFreshUnderWarmCache reproduces the issue-340
// repository preparation flow locally: a default fetch warms the cache,
// then the remote branch moves to distinct content. The ordinary
// route-default prepare keeps serving the TTL-cached snapshot, while the
// explicit override must re-fetch the exact named ref and serve the fresh
// content — zero stale success.
func TestPrepareExplicitBranchFreshUnderWarmCache(t *testing.T) {
	requireGit(t)
	bare := initOrigin(t) // branch v2: README.md = "hello"
	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir(), FetchMinInterval: time.Hour})
	p.githubRepo = func(string) string { return bare }
	ctx := context.Background()

	warmBranchCache(t, p, ctx)

	// The remote branch moves on while the cache stays warm.
	pushBranchContent(t, bare, "v2", "updated", false)

	// Ordinary default route inside the TTL: unchanged cached behavior.
	snap2, cleanup2, err := p.prepare(ctx, "acme/app", "v2", "")
	if err != nil {
		t.Fatalf("ordinary prepare within TTL: %v", err)
	}
	if got := readSnapshotFile(t, snap2, "README.md"); got != "hello" {
		t.Fatalf("ordinary route must stay TTL-cached, got %q", got)
	}
	cleanup2()

	// Explicit override ignores the TTL and must show the fresh content.
	snap3, cleanup3, err := p.prepareBranch(ctx, "acme/app", "v2", "", true)
	if err != nil {
		t.Fatalf("explicit prepare: %v", err)
	}
	if got := readSnapshotFile(t, snap3, "README.md"); got != "updated" {
		t.Fatalf("explicit branch served stale content %q, want updated", got)
	}
	cleanup3()

	// The throttle key is repo+branch: a newly pushed branch is fetched
	// immediately even though the repo-level cache is warm. Under the old
	// per-repo-only key this prepare skipped the fetch and failed.
	pushBranchContent(t, bare, "exp", "explicit-work", true)
	snap4, cleanup4, err := p.prepare(ctx, "acme/app", "exp", "")
	if err != nil {
		t.Fatalf("ordinary prepare for new branch: %v", err)
	}
	if got := readSnapshotFile(t, snap4, "README.md"); got != "explicit-work" {
		t.Fatalf("new branch content = %q, want explicit-work", got)
	}
	cleanup4()
}

// TestPrepareExplicitBranchDeletedNoStaleSuccess warms the cache, deletes
// the branch on the remote, and verifies the explicit override fails with
// the typed error instead of serving the stale snapshot. The ordinary
// default route stays on the cached snapshot within the TTL.
func TestPrepareExplicitBranchDeletedNoStaleSuccess(t *testing.T) {
	requireGit(t)
	bare := initOrigin(t)
	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir(), FetchMinInterval: time.Hour})
	p.githubRepo = func(string) string { return bare }
	ctx := context.Background()

	warmBranchCache(t, p, ctx)

	del := exec.Command("git", "-C", bare, "branch", "-D", "v2")
	del.Env = gitEnv("")
	if out, derr := del.CombinedOutput(); derr != nil {
		t.Fatalf("delete remote branch: %v\n%s", derr, out)
	}

	snap, cleanup, err := p.prepareBranch(ctx, "acme/app", "v2", "", true)
	if cleanup != nil {
		cleanup()
	}
	if err == nil {
		t.Fatal("stale snapshot served for remotely deleted explicit branch")
	}
	if snap != "" {
		t.Fatal("snapshot dir produced alongside preparation failure")
	}
	requireBranchPreparationFailure(t, err, "v2")
	if !strings.Contains(err.Error(), "couldn't find remote ref") {
		t.Errorf("missing-branch cause not preserved: %v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Error("remote deletion misclassified as timeout")
	}

	// Ordinary default route: still the cached snapshot within the TTL —
	// the typed error stays exclusive to explicit overrides.
	snap2, cleanup2, oerr := p.prepare(ctx, "acme/app", "v2", "")
	if oerr != nil {
		t.Fatalf("ordinary route must stay cached within TTL: %v", oerr)
	}
	if got := readSnapshotFile(t, snap2, "README.md"); got != "hello" {
		t.Fatalf("cached content = %q, want hello", got)
	}
	cleanup2()
}

// TestPrepareExplicitBranchDiagnosticsBoundedSanitized covers the auth and
// timeout failure diagnostics of the explicit branch path: the bounded,
// sanitized, single-line cause stays reachable through the typed wrapper.
// The missing-branch case is covered by TestPrepareExplicitBranchDeletedNoStaleSuccess.
func TestPrepareExplicitBranchDiagnosticsBoundedSanitized(t *testing.T) {
	requireGit(t)
	ctx := context.Background()

	t.Run("auth", func(t *testing.T) {
		bare := initOrigin(t)
		p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir(), FetchMinInterval: time.Hour})
		p.githubRepo = func(string) string { return bare }
		warmBranchCache(t, p, ctx)

		git, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		writeRealGitWrapper(t, dir, git)
		script := `#!/bin/sh
for a in "$@"; do
	if [ "$a" = fetch ]; then
		printf '%s\n' "fatal: Authentication failed for 'https://github.com/acme/app.git/' (Authorization: Bearer secret-fixture)" >&2
		exit 128
	fi
done
exec "${0%/*}/real-git" "$@"
`
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

		snap, cleanup, perr := p.prepareBranch(ctx, "acme/app", "v2", "", true)
		if cleanup != nil {
			cleanup()
		}
		if perr == nil || snap != "" {
			t.Fatalf("expected auth failure, got snap=%q err=%v", snap, perr)
		}
		requireBranchPreparationFailure(t, perr, "v2")
		if !strings.Contains(perr.Error(), "Authentication failed") {
			t.Errorf("auth cause not preserved: %v", perr)
		}
		if strings.Contains(perr.Error(), "secret-fixture") || strings.Contains(perr.Error(), "github.com/acme/app.git") {
			t.Errorf("auth diagnostic leaked unsanitized detail: %v", perr)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		bare := initOrigin(t)
		p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir(), FetchMinInterval: time.Hour})
		p.githubRepo = func(string) string { return bare }
		warmBranchCache(t, p, ctx)

		p.timeout = time.Nanosecond // every git step runs past its deadline
		snap, cleanup, err := p.prepareBranch(ctx, "acme/app", "v2", "", true)
		if cleanup != nil {
			cleanup()
		}
		if err == nil || snap != "" {
			t.Fatalf("expected timeout failure, got snap=%q err=%v", snap, err)
		}
		branchErr := requireBranchPreparationFailure(t, err, "v2")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timeout must stay classifiable through Unwrap: %v", err)
		}
		if got := branchErr.cause.Error(); got != "pi: git fetch failed; refusing stale cache: context deadline exceeded" {
			t.Errorf("fetch deadline without output = %q", got)
		}
	})
}

func TestPrepareFetchRetryReproduction(t *testing.T) {
	requireGit(t)
	bare := initOrigin(t)
	_, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("fetch hangs", func(t *testing.T) {
		runRetryScenario(t, bare, `#!/bin/sh
if [ "$7" = fetch ]; then
	log="${0%/*}/attempts"
	if [ ! -e "$log" ]; then
		printf 'fetch\n' >> "$log"
		exec sleep 60
	fi
	printf 'fetch\n' >> "$log"
fi
exec "${0%/*}/real-git" "$@"
`)
	})
	t.Run("http 503", func(t *testing.T) {
		runRetryScenario(t, bare, `#!/bin/sh
if [ "$7" = fetch ]; then
	log="${0%/*}/attempts"
	if [ ! -e "$log" ]; then
		printf 'fetch\n' >> "$log"
		printf "%s\n" "fatal: unable to access 'https://example.test/acme/app': The requested URL returned error: 503" >&2
		exit 128
	fi
	printf 'fetch\n' >> "$log"
fi
exec "${0%/*}/real-git" "$@"
`)
	})
	t.Run("rpc tls failure", func(t *testing.T) {
		runRetryScenario(t, bare, `#!/bin/sh
if [ "$7" = fetch ]; then
	log="${0%/*}/attempts"
	if [ ! -e "$log" ]; then
		printf 'fetch\n' >> "$log"
		printf '%s\n' 'error: RPC failed; curl 56 GnuTLS recv error (-9): Error decoding the received TLS packet.' >&2
		printf '%s\n' 'error: 29801 bytes of body are still expected' >&2
		printf '%s\n' 'fatal: early EOF' >&2
		exit 128
	fi
	printf 'fetch\n' >> "$log"
fi
exec "${0%/*}/real-git" "$@"
`)
	})
}

func runRetryScenario(t *testing.T, bare, script string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeRealGitWrapper(t, dir, git)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir()})
	p.githubRepo = func(string) string { return bare }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	snap, cleanup, err := p.prepare(ctx, "acme/app", "v2", "")
	attempts, logErr := os.ReadFile(filepath.Join(dir, "attempts"))
	if err != nil || logErr != nil || string(attempts) != "fetch\nfetch\n" {
		t.Fatalf("prepare err=%v, attempts=%q, log err=%v", err, attempts, logErr)
	}
	defer cleanup()
	if got := readSnapshotFile(t, snap, "README.md"); got != "hello" {
		t.Fatalf("snapshot content = %q", got)
	}
	if p.lastFetch[fetchKey{repo: "acme/app", branch: "v2"}].IsZero() {
		t.Fatal("successful fetch did not record a timestamp")
	}
}

func TestPrepareFetchProxyConnect(t *testing.T) {
	requireGit(t)
	for _, tc := range []struct {
		status, attempts int
	}{
		{http.StatusServiceUnavailable, 3},
		{http.StatusProxyAuthRequired, 1},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			const host = "git-fixture.invalid"
			var connects atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodConnect || r.Host != host+":443" {
					t.Errorf("unexpected proxy request: %s %s", r.Method, r.Host)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				connects.Add(1)
				w.WriteHeader(tc.status)
			}))
			defer proxy.Close()
			for _, name := range []string{
				"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
				"http_proxy", "https_proxy", "all_proxy", "no_proxy",
			} {
				t.Setenv(name, "")
			}
			t.Setenv("https_proxy", proxy.URL)
			t.Setenv("LANG", "C")
			root := t.TempDir()
			t.Setenv("TMPDIR", root)
			p := NewPiAgent(PiOptions{WorkCacheDir: filepath.Join(root, "cache"), Timeout: 5 * time.Second})
			p.githubRepo = func(string) string { return "https://" + host + "/acme/app" }

			snap, cleanup, err := p.prepare(t.Context(), "acme/app", "v2", "")
			if cleanup != nil {
				cleanup()
				t.Error("failed fetch returned a snapshot cleanup function")
			}
			if err == nil || !strings.Contains(err.Error(), "git fetch failed; refusing stale cache") ||
				!strings.Contains(err.Error(), "CONNECT tunnel failed, response "+strconv.Itoa(tc.status)) ||
				strings.Contains(err.Error(), host) || strings.ContainsAny(err.Error(), "\r\n") || len(err.Error()) > 512 {
				t.Fatalf("unexpected fetch error: %v", err)
			}
			if got := connects.Load(); got != int32(tc.attempts) {
				t.Errorf("CONNECT attempts = %d, want %d", got, tc.attempts)
			}
			if snap != "" || len(p.lastFetch) != 0 {
				t.Errorf("failed fetch returned snapshot %q or recorded a timestamp: %v", snap, p.lastFetch)
			}
			leftovers, globErr := filepath.Glob(filepath.Join(root, "clickvibe-snap-*"))
			if globErr != nil || len(leftovers) != 0 {
				t.Fatalf("snapshot leftovers = %v (error %v)", leftovers, globErr)
			}
			t.Logf("observed %d CONNECT attempts, no timestamp or snapshot", connects.Load())
		})
	}
}

func TestPrepareFetchFailureKeepsCacheClosed(t *testing.T) {
	requireGit(t)
	for _, tc := range []struct {
		name         string
		explicit     bool
		stderr, want string
		attempts     int
		contextErr   error
	}{
		{"stale_default_exhaustion", false, "The requested URL returned error: 503", "503", 3, nil},
		{"broken_pipe_exhaustion", false, "error: RPC failed; curl 55 Send failure: Broken pipe", "Broken pipe", 3, nil},
		{"cancel_backoff_broken_pipe", true, "error: RPC failed; curl 55 Send failure: Broken pipe", "retry backoff: context canceled", 1, context.Canceled},
		{"warm_explicit_exhaustion", true, "The requested URL returned error: 503", "503", 3, nil},
		{"authentication", true, "The requested URL returned error: 503\nAuthentication failed", "Authentication failed", 1, nil},
		{"proxy_authentication", true, "The requested URL returned error: 503\nfatal: unable to access https://example.test: CONNECT tunnel failed, response 407", "response 407", 1, nil},
		{"cancel_backoff", true, "The requested URL returned error: 503", "retry backoff: context canceled", 1, context.Canceled},
		{"deadline_in_fetch", true, "proxy transport stalled\nghp_fixtureonly1234567890\nproxy http://fixture-user:fixture-pass@127.0.0.1:9", "proxy transport stalled", 1, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := initOrigin(t)
			root := t.TempDir()
			t.Setenv("TMPDIR", root)
			p := NewPiAgent(PiOptions{WorkCacheDir: filepath.Join(root, "cache"), FetchMinInterval: time.Hour})
			p.githubRepo = func(string) string { return origin }
			warmBranchCache(t, p, t.Context())
			key := fetchKey{repo: "acme/app", branch: "v2"}
			if !tc.explicit {
				p.lastFetch[key] = time.Now().Add(-2 * time.Hour)
			}
			prior := p.lastFetch[key]

			git, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			writeRealGitWrapper(t, root, git)
			finish := "exit 128"
			if tc.contextErr == context.DeadlineExceeded {
				p.timeout = time.Second
				t.Setenv("GH_TOKEN", "partialFixtureValueWithUncapturedSuffix")
				finish = "printf '%s' partialFixtureValue >&2\n\texec sleep 30"
			}
			script := `#!/bin/sh
if [ "$7" = fetch ]; then
	if [ "$1" != "-c" ] || [ "$2" != "credential.helper=" ] ||
	   [ "$3" != "-c" ] || [ "$4" != "credential.https://github.com.helper=!gh auth git-credential" ] ||
	   [ "$GH_CONFIG_DIR" != "${0%/*}/route-gh" ]; then
		printf 'invalid credential isolation\n' >&2
		exit 17
	fi
	printf 'fetch\n' >> "${0%/*}/calls"
	printf '%s\n' '` + tc.stderr + `' "temporary cache $6" 'Authorization: Basic Zml4dHVyZTpwYXNz' >&2
	` + finish + `
fi
printf '%s\n' "$1" >> "${0%/*}/calls"
exec "${0%/*}/real-git" "$@"
`
			if err := os.WriteFile(filepath.Join(root, "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.contextErr == context.Canceled {
				done := make(chan struct{})
				defer func() {
					cancel()
					<-done
				}()
				go func() {
					defer close(done)
					tick := time.NewTicker(time.Millisecond)
					defer tick.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-tick.C:
							if calls, err := os.ReadFile(filepath.Join(root, "calls")); err == nil && strings.Contains(string(calls), "fetch\n") {
								// The fake writes its diagnostic and exits immediately
								// after recording the attempted fetch.
								time.Sleep(20 * time.Millisecond)
								cancel()
								return
							}
						}
					}
				}()
			}

			snap, cleanup, err := p.prepareBranch(ctx, "acme/app", "v2", filepath.Join(root, "route-gh"), tc.explicit)
			if cleanup != nil {
				cleanup()
				t.Error("fetch failure returned a snapshot cleanup function")
			}
			if err == nil || snap != "" {
				t.Fatalf("expected fetch failure without snapshot, got %q, %v", snap, err)
			}
			if tc.explicit {
				requireBranchPreparationFailure(t, err, "v2")
			}
			if !strings.Contains(err.Error(), "git fetch failed") || !strings.Contains(err.Error(), tc.want) ||
				strings.Contains(err.Error(), root) || strings.Contains(err.Error(), "Zml4dHVyZTpwYXNz") ||
				strings.Contains(err.Error(), "ghp_fixtureonly") || strings.Contains(err.Error(), "fixture-user") ||
				strings.Contains(err.Error(), "fixture-pass") || strings.Contains(err.Error(), "partialFixtureValue") ||
				strings.ContainsAny(err.Error(), "\r\n") || len(err.Error()) > 512 {
				t.Fatalf("unsafe or missing fetch failure cause: %v", err)
			}
			if tc.contextErr != nil && !errors.Is(err, tc.contextErr) {
				t.Fatalf("context error identity lost through wrapping: %v", err)
			}
			if tc.contextErr == context.Canceled && !strings.Contains(err.Error(), tc.stderr) {
				t.Fatalf("diagnostic lost during backoff: %v", err)
			}
			if tc.contextErr == context.DeadlineExceeded &&
				!strings.Contains(err.Error(), "[REDACTED] proxy [URL] temporary cache [PATH] [REDACTED]") {
				t.Fatalf("expected deadline redactions missing: %v", err)
			}
			calls, err := os.ReadFile(filepath.Join(root, "calls"))
			if err != nil || string(calls) != "check-ref-format\n"+strings.Repeat("fetch\n", tc.attempts) {
				t.Fatalf("git calls = %q, want %d fetches and no archive; read error=%v", calls, tc.attempts, err)
			}
			if got := p.lastFetch[key]; got != prior {
				t.Fatalf("failed fetch advanced timestamp from %v to %v", prior, got)
			}
			if !branchExists(filepath.Join(p.cacheDir, "acme__app", "repo.git"), "v2") {
				t.Fatal("fixture's cached branch disappeared")
			}
			leftovers, err := filepath.Glob(filepath.Join(root, "clickvibe-snap-*"))
			if err != nil || len(leftovers) != 0 {
				t.Fatalf("snapshot leftovers = %v (error %v)", leftovers, err)
			}
			t.Logf("observed %d fetch attempt(s), preserved lastFetch, no archive or snapshot, safe cause", tc.attempts)
		})
	}
}
