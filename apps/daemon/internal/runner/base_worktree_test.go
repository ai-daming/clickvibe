package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// originTip returns the current tip SHA of origin's base branch.
func originTip(t *testing.T, origin string) string {
	t.Helper()
	return gitT(t, origin, "rev-parse", "refs/heads/main")
}

// pushOriginCommitE appends a commit to origin's base branch via the seed
// work repo and returns the new tip SHA. It returns errors instead of using
// t.Fatal so it is safe to call from non-test goroutines.
func pushOriginCommitE(origin, file string) (string, error) {
	seed := filepath.Join(filepath.Dir(origin), "seed")
	if err := os.WriteFile(filepath.Join(seed, file), []byte(file+"\n"), 0o644); err != nil {
		return "", err
	}
	run := func(args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = seed
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return nil
	}
	if err := run("add", "-A"); err != nil {
		return "", err
	}
	if err := run("commit", "-q", "-m", "advance "+file); err != nil {
		return "", err
	}
	if err := run("push", "-q", origin, "HEAD:refs/heads/main"); err != nil {
		return "", err
	}
	cmd := exec.Command("git", "rev-parse", "refs/heads/main")
	cmd.Dir = origin
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// forceOriginMain replaces origin's base branch with an unrelated history and
// returns the new tip SHA.
func forceOriginMain(t *testing.T, origin string) string {
	t.Helper()
	dir := t.TempDir()
	gitT(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "rebased.md"), []byte("rebased base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-q", "-m", "rebased base")
	gitT(t, dir, "push", "-q", "--force", origin, "HEAD:refs/heads/main")
	return originTip(t, origin)
}

func TestFetchBaseTracksLatestOrigin(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	repo := testRepo("unused")
	ws := mustPrepare(t, w, 11)

	first, err := w.FetchBase(ctx, repo, ws)
	if err != nil {
		t.Fatalf("FetchBase: %v", err)
	}
	if first != originTip(t, origin) {
		t.Fatalf("FetchBase = %s, want origin tip %s", first, originTip(t, origin))
	}

	pushed, err := pushOriginCommitE(origin, "late.txt")
	if err != nil {
		t.Fatalf("advance origin: %v", err)
	}
	second, err := w.FetchBase(ctx, repo, ws)
	if err != nil {
		t.Fatalf("FetchBase after advance: %v", err)
	}
	if second != pushed || second == first {
		t.Fatalf("FetchBase = %s, want latest fetched SHA %s", second, pushed)
	}
}

func TestFetchBaseSurvivesForcedOriginUpdate(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	repo := testRepo("unused")
	ws := mustPrepare(t, w, 12)

	rebased := forceOriginMain(t, origin)
	got, err := w.FetchBase(ctx, repo, ws)
	if err != nil {
		t.Fatalf("FetchBase after force push: %v", err)
	}
	if got != rebased {
		t.Fatalf("FetchBase = %s, want force-pushed tip %s", got, rebased)
	}
	// The stale task branch can no longer contain the new base.
	contains, err := w.ContainsBase(ctx, ws, got)
	if err != nil {
		t.Fatalf("ContainsBase: %v", err)
	}
	if contains {
		t.Fatal("stale workspace reported as containing the rebased base")
	}
}

func TestFetchBaseRejectsForeignAndInvalidWorkspaces(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	other := newWorktrees(t, origin) // separate managed root, same origin
	ctx := context.Background()
	repo := testRepo("unused")

	foreign := mustPrepare(t, other, 13)
	if _, err := w.FetchBase(ctx, repo, foreign); err == nil || !strings.Contains(err.Error(), "outside managed worktrees") {
		t.Fatalf("want ownership rejection, got %v", err)
	}
	if _, err := w.FetchBase(ctx, repo, Workspace{}); err == nil {
		t.Fatal("want empty workspace rejection")
	}
}

func TestFetchBaseFailsOnMissingBaseBranch(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	ws := mustPrepare(t, w, 14)
	missing := testRepo("unused")
	missing.BaseBranch = "ghost"
	if _, err := w.FetchBase(ctx, missing, ws); err == nil || !strings.Contains(err.Error(), "fetch base branch") {
		t.Fatalf("want fetch failure for missing branch, got %v", err)
	}
}

func TestContainsBaseDistinguishesAncestorMismatchFromFailure(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	ws := mustPrepare(t, w, 15)

	frozen := originTip(t, origin)
	ok, err := w.ContainsBase(ctx, ws, frozen)
	if err != nil || !ok {
		t.Fatalf("ContainsBase(fresh) = %v, %v; want true, nil", ok, err)
	}

	// merge-base --is-ancestor exit 1 must surface as (false, nil), not an error.
	latest, err := pushOriginCommitE(origin, "newer.txt")
	if err != nil {
		t.Fatalf("advance origin: %v", err)
	}
	fetched, err := w.FetchBase(ctx, testRepo("unused"), ws)
	if err != nil {
		t.Fatalf("FetchBase after advance: %v", err)
	}
	if fetched != latest {
		t.Fatalf("FetchBase = %s, want pushed tip %s", fetched, latest)
	}
	ok, err = w.ContainsBase(ctx, ws, fetched)
	if err != nil {
		t.Fatalf("ContainsBase returned an error for merge-base exit 1: %v", err)
	}
	if ok {
		t.Fatal("ContainsBase reported stale HEAD as containing the new base")
	}

	// Exact HEAD is its own ancestor.
	head, err := w.Head(ctx, ws)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	ok, err = w.ContainsBase(ctx, ws, head)
	if err != nil || !ok {
		t.Fatalf("ContainsBase(HEAD) = %v, %v; want true, nil", ok, err)
	}

	// Mutable refs, short SHAs and unknown objects are rejected, not followed.
	for _, bad := range []string{"main", "refs/heads/main", "origin/main", frozen[:10], strings.Repeat("beef", 10), ""} {
		ok, err := w.ContainsBase(ctx, ws, bad)
		if err == nil {
			t.Fatalf("ContainsBase(%q) accepted a non-frozen base", bad)
		}
		if ok {
			t.Fatalf("ContainsBase(%q) = true alongside an error", bad)
		}
	}
}

func TestContainsBaseRejectsNonWorkspace(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	if _, err := w.ContainsBase(ctx, Workspace{}, "0000000000000000000000000000000000000000"); err == nil {
		t.Fatal("want empty workspace rejection")
	}
}

func TestFetchBaseConcurrentReturnsExactFetchedSHA(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	repo := testRepo("unused")
	ws := mustPrepare(t, w, 16)

	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		tips   = map[string]bool{originTip(t, origin): true}
		seen   = map[string]bool{}
		errs   []error
		pushCh = make(chan error, 1)
	)
	// Producer advances origin while consumers fetch, so a returned SHA that
	// was never an origin tip would prove fetch and resolution interleaved.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 4; i++ {
			sha, err := pushOriginCommitE(origin, fmt.Sprintf("race%d.txt", i))
			if err != nil {
				pushCh <- err
				return
			}
			mu.Lock()
			tips[sha] = true
			mu.Unlock()
			time.Sleep(time.Millisecond)
		}
		pushCh <- nil
	}()
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				sha, err := w.FetchBase(ctx, repo, ws)
				mu.Lock()
				if err != nil {
					errs = append(errs, err)
				} else {
					seen[sha] = true
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if err := <-pushCh; err != nil {
		t.Fatalf("advance origin: %v", err)
	}
	if len(errs) > 0 {
		t.Fatalf("concurrent FetchBase errors: %v", errs)
	}
	for sha := range seen {
		if !tips[sha] {
			t.Fatalf("FetchBase returned %s which was never an origin tip", sha)
		}
	}
	if len(seen) < 2 {
		t.Fatalf("concurrent fetches observed only %d distinct tips; interleaving never happened", len(seen))
	}
}

// pushOriginSideBranch commits a file on a side branch of origin and returns
// the side branch tip, which must differ from the base branch tip.
func pushOriginSideBranch(t *testing.T, origin, file string) string {
	t.Helper()
	seed := filepath.Join(filepath.Dir(origin), "seed")
	gitT(t, seed, "checkout", "-q", "-B", "side")
	if err := os.WriteFile(filepath.Join(seed, file), []byte(file+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, seed, "add", "-A")
	gitT(t, seed, "commit", "-q", "-m", "side "+file)
	gitT(t, seed, "push", "-q", origin, "side:refs/heads/side")
	gitT(t, seed, "checkout", "-q", "main")
	return gitT(t, origin, "rev-parse", "refs/heads/side")
}

// TestFetchBaseSnapshotIgnoresSharedTrackingRef proves the returned SHA comes
// from the bare cache's own FETCH_HEAD, not from the shared
// refs/remotes/origin/<base> tracking ref, and that a plain fetch from a
// linked worktree rewrites the shared tracking ref while leaving the cache's
// FETCH_HEAD snapshot untouched.
func TestFetchBaseSnapshotIgnoresSharedTrackingRef(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	repo := testRepo("unused")
	ws := mustPrepare(t, w, 17)

	fetched, err := w.FetchBase(ctx, repo, ws)
	if err != nil {
		t.Fatalf("FetchBase: %v", err)
	}
	if fetched != originTip(t, origin) {
		t.Fatalf("FetchBase = %s, want origin tip", fetched)
	}

	root, err := w.root()
	if err != nil {
		t.Fatal(err)
	}
	cache := w.cacheDir(root, "octo", "demo")
	if filepath.Clean(cache) == filepath.Clean(ws.Dir) || !strings.HasSuffix(cache, "repo.git") {
		t.Fatalf("unexpected cache path %s", cache)
	}

	// Linked worktrees keep their own FETCH_HEAD: rev-parse there must not
	// resolve the cache's fetch snapshot.
	link := filepath.Join(t.TempDir(), "linked-wt")
	gitT(t, cache, "worktree", "add", "--detach", link, fetched)
	if _, lerr := w.git(ctx, &repo, link, "rev-parse", "--verify", "--quiet", "FETCH_HEAD^{commit}"); lerr == nil {
		t.Fatal("linked worktree unexpectedly resolved the cache's FETCH_HEAD; it is not per-worktree")
	}

	// A plain fetch from the linked worktree rewrites the SHARED tracking ref
	// (no cache.lock involved) to a side-branch tip.
	side := pushOriginSideBranch(t, origin, "side.txt")
	if side == fetched {
		t.Fatal("side tip must differ from the base fetch snapshot")
	}
	gitT(t, link, "fetch", "--no-tags", origin, "+refs/heads/side:refs/remotes/origin/main")
	if got := gitT(t, cache, "rev-parse", "refs/remotes/origin/main"); got != side {
		t.Fatalf("shared tracking ref = %s, want foreign side tip %s", got, side)
	}

	// The snapshot resolution must still report this cache's own fetched tip,
	// deliberately disagreeing with the poisoned shared tracking state.
	rp := repo
	snap, err := w.resolveFetchSnapshot(ctx, &rp, cache)
	if err != nil {
		t.Fatalf("resolveFetchSnapshot: %v", err)
	}
	if snap != fetched {
		t.Fatalf("fetch snapshot = %s, want own fetched tip %s, not shared tracking %s", snap, fetched, side)
	}
}

// TestValidateWorkspaceRejectsWrongCommonDir puts a real Git worktree of a
// foreign repository at a valid managed pathname and requires FetchBase to
// reject it via the common-dir identity check.
func TestValidateWorkspaceRejectsWrongCommonDir(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	repo := testRepo("unused")
	ws := mustPrepare(t, w, 18)

	root, err := w.root()
	if err != nil {
		t.Fatal(err)
	}
	cache := w.cacheDir(root, "octo", "demo")
	managed := filepath.Join(worktreesDir(cache), "issue-99")
	foreign := filepath.Join(t.TempDir(), "foreign")
	gitT(t, filepath.Dir(origin), "clone", "--quiet", origin, foreign)
	gitT(t, foreign, "worktree", "add", "-b", "clickvibe/issue-99", managed, "HEAD")

	rogue := Workspace{Dir: managed, Branch: "clickvibe/issue-99"}
	if _, err := w.FetchBase(ctx, repo, rogue); err == nil || !strings.Contains(err.Error(), "does not belong to cache") {
		t.Fatalf("want common-dir rejection, got %v", err)
	}
	// The legitimate workspace must still pass after the rogue rejection.
	if ok, err := w.ContainsBase(ctx, ws, ws.BaseSHA); err != nil || !ok {
		t.Fatalf("ContainsBase(legitimate) = %v, %v; want true, nil", ok, err)
	}
}

// TestFetchBaseAndContainsBasePreserveCancelledContext requires cancellation
// to surface as context errors instead of generic invalid-SHA/branch wording.
func TestFetchBaseAndContainsBasePreserveCancelledContext(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ws := mustPrepare(t, w, 19)
	frozen := originTip(t, origin)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	defer cancel()
	if _, err := w.FetchBase(ctx, testRepo("unused"), ws); !errors.Is(err, context.Canceled) {
		t.Fatalf("FetchBase(cancelled) = %v, want context.Canceled", err)
	}
	ok, err := w.ContainsBase(ctx, ws, frozen)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ContainsBase(cancelled) = %v, want context.Canceled", err)
	}
	if ok {
		t.Fatal("ContainsBase(cancelled) reported true alongside an error")
	}
}

// ---- Issue #250 fetch-retry coverage ----
//
// Retries are driven through a counted `git` shim at the front of PATH: it
// forwards every subcommand except fetch and push to the real binary, counts
// invocations per subcommand, and fails the first CV_SHIM_FETCH_FAILS /
// CV_SHIM_PUSH_FAILS calls with stderr from the state directory
// (message-<n> overrides the message for attempt n). Successful fetches run
// against a real temporary local origin so returned SHAs are asserted
// exactly; no real network is contacted. The Worktrees.fetchRetryDelays
// *[2]time.Duration hook (nil keeps the production 500ms/1500ms backoff)
// makes retry waits short and controllable.

const gitShimTemplate = `#!/bin/sh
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
case "$sub" in
fetch|push) ;;
*) exec "$REAL_GIT" "$@" ;;
esac
n=$(cat "$STATE/count-$sub" 2>/dev/null)
[ -n "$n" ] || n=0
n=$((n + 1))
echo "$n" > "$STATE/count-$sub"
if [ "$sub" = "fetch" ]; then
	if [ "$n" = 1 ] && [ "$CV_SHIM_HANG_FIRST_FETCH" = 1 ]; then
		exec sleep 60
	fi
	fails="$CV_SHIM_FETCH_FAILS"
else
	fails="$CV_SHIM_PUSH_FAILS"
fi
if [ -n "$fails" ] && [ "$n" -le "$fails" ]; then
	msg="$STATE/message"
	[ -f "$STATE/message-$n" ] && msg="$STATE/message-$n"
	cat "$msg" >&2
	exit 128
fi
exec "$REAL_GIT" "$@"
`

// installCountedGitShim prepends a counted git shim to PATH and returns the
// state directory holding its counters and failure message.
func installCountedGitShim(t *testing.T) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve real git before PATH override: %v", err)
	}
	state := t.TempDir()
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer("__REAL_GIT__", realGit, "__STATE__", state).Replace(gitShimTemplate)
	writeScript(t, binDir, "git", script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return state
}

// shimAttempts returns how many times the shim observed the given subcommand.
func shimAttempts(t *testing.T, state, sub string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(state, "count-"+sub))
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read shim counter: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("parse shim counter %q: %v", b, err)
	}
	return n
}

// writeShimMessage sets the stderr the shim prints for simulated failures;
// attempt > 0 targets only that attempt so the surfaced diagnostic can be
// attributed to a specific try.
func writeShimMessage(t *testing.T, state string, attempt int, message string) {
	t.Helper()
	name := "message"
	if attempt > 0 {
		name = fmt.Sprintf("message-%d", attempt)
	}
	if err := os.WriteFile(filepath.Join(state, name), []byte(message+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// useRetryDelays points the instance at the test backoff so retries observe
// short, controllable waits instead of the production 500ms/1500ms defaults.
func useRetryDelays(w *Worktrees, d1, d2 time.Duration) {
	w.fetchRetryDelays = &[2]time.Duration{d1, d2}
}

// TestFetchBaseRetriesTransientFailuresAndRecovers runs each production
// transient diagnostic through FetchBase: the first attempt must fail and the
// second must retry for real, recovering the exact origin tip from a local
// origin so a fabricated or stale SHA cannot pass.
func TestFetchBaseRetriesTransientFailuresAndRecovers(t *testing.T) {
	origin := newOriginRepo(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		stderr string
	}{
		{"gnutls handshake", "fatal: unable to access 'https://github.com/octo/demo.git/': GnuTLS, handshake failed: The TLS connection was non-properly terminated."},
		{"tls handshake failed", "fatal: unable to access 'https://github.com/octo/demo.git/': TLS handshake failed"},
		{"openssl ssl error", "fatal: unable to access 'https://github.com/octo/demo.git/': OpenSSL SSL_connect: SSL_ERROR_SYSCALL in connection to github.com:443"},
		{"connection reset", "fatal: unable to access 'https://github.com/octo/demo.git/': Connection was reset"},
		{"connect timeout", "fatal: unable to access 'https://github.com/octo/demo.git/': Failed to connect to github.com port 443 after 30010 ms: Timed out\nerror: RPC failed; curl 28 Operation timed out after 30000 milliseconds with 0 bytes received"},
		{"early eof", "fatal: early EOF"},
		{"tls truncation", "error: RPC failed; curl 56 GnuTLS recv error (-9): Error decoding the received TLS packet.\nerror: 29801 bytes of body are still expected\nfetch-pack: unexpected disconnect while reading sideband packet\nfatal: early EOF"},
		{"early eof with permanent marker in URL", "fatal: unable to access 'https://github.com/octo/repository not found.git/': early EOF"},
		{"http 502", "fatal: unable to access 'https://github.com/octo/demo.git/info/refs?service=git-upload-pack': The requested URL returned error: 502"},
		{"http 503", "fatal: unable to access 'https://github.com/octo/demo.git/info/refs?service=git-upload-pack': The requested URL returned error: 503"},
		{"dns temporary failure", "fatal: unable to access 'https://github.com/octo/demo.git/': Temporary failure in name resolution"},
		{"dns could not resolve host", "fatal: unable to access 'https://github.com/octo/demo.git/': Could not resolve host: github.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorktrees(t, origin)
			useRetryDelays(w, time.Millisecond, time.Millisecond)
			ws := mustPrepare(t, w, 21)
			state := installCountedGitShim(t)
			t.Setenv("CV_SHIM_FETCH_FAILS", "1")
			writeShimMessage(t, state, 0, tc.stderr)

			sha, err := w.FetchBase(ctx, testRepo("unused"), ws)
			if err != nil {
				t.Fatalf("FetchBase did not recover from transient %s failure: %v", tc.name, err)
			}
			if want := originTip(t, origin); sha != want {
				t.Fatalf("FetchBase = %s, want exact fetched tip %s", sha, want)
			}
			if n := shimAttempts(t, state, "fetch"); n != 2 {
				t.Fatalf("fetch attempts = %d, want exactly 2 (1 transient failure + 1 recovery)", n)
			}
		})
	}
}

func TestFetchBaseMalformedProxyDoesNotRetry(t *testing.T) {
	origin := newOriginRepo(t)
	ctx := context.Background()
	const proxy = "http://proxy-user:proxy-secret@127.0.0.1:65536"
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("CV_SHIM_FETCH_FAILS", "")

	for _, name := range []string{"demo", "eof"} {
		t.Run(name, func(t *testing.T) {
			repo := testRepo("unused")
			repo.Repo = "octo/" + name
			w := newWorktrees(t, origin)
			useRetryDelays(w, time.Millisecond, time.Millisecond)
			ws, err := w.Prepare(ctx, repo, 21, 1)
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}

			// Git rejects the proxy port before connecting. Use a reserved
			// host and override the proxy for this fixture's origin.
			url := "https://fixture.invalid/" + repo.Repo + ".git"
			cache := w.cacheDir(w.Root, "octo", name)
			gitT(t, cache, "remote", "set-url", "origin", url)
			gitT(t, cache, "config", "remote.origin.proxy", proxy)
			w.resolveURL = func(_ config.Repo) string { return url }
			state := installCountedGitShim(t)

			_, err = w.FetchBase(ctx, repo, ws)
			if err == nil {
				t.Fatal("FetchBase succeeded with a malformed proxy")
			}
			msg := err.Error()
			if !strings.HasPrefix(msg, "runner: fetch base branch:") ||
				!strings.Contains(msg, "Unsupported proxy syntax") ||
				!strings.Contains(msg, "https://fixture.invalid") ||
				!strings.Contains(msg, "127.0.0.1:65536") {
				t.Fatalf("FetchBase dropped the phase, host, or proxy cause: %q", msg)
			}
			if strings.Contains(msg, "proxy-user") || strings.Contains(msg, "proxy-secret") {
				t.Fatal("FetchBase exposed proxy credentials")
			}
			if n := shimAttempts(t, state, "fetch"); n != 1 {
				t.Fatalf("fetch attempts = %d, want 1", n)
			}
		})
	}
}

// TestFetchBaseStopsAfterThreeAttemptsWithRedactedDiagnostic fails with
// distinct per-attempt diagnostics until the budget is exhausted and
// requires exactly 3 attempts plus a final error carrying the
// runner: fetch base branch: phase prefix and a redacted, single-line,
// ellipsis-bounded summary of the LAST attempt's oversized stderr.
func TestFetchBaseStopsAfterThreeAttemptsWithRedactedDiagnostic(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	useRetryDelays(w, time.Millisecond, time.Millisecond)
	ws := mustPrepare(t, w, 22)
	state := installCountedGitShim(t)
	t.Setenv("CV_SHIM_FETCH_FAILS", "999")
	writeShimMessage(t, state, 1, "fatal: unable to access 'https://github.com/octo/demo.git/': first-attempt-cause Connection was reset")
	writeShimMessage(t, state, 2, "fatal: unable to access 'https://github.com/octo/demo.git/': second-attempt-cause Connection was reset")
	writeShimMessage(t, state, 3, "fatal: unable to access 'https://octo-user:octo-pass@github.com/octo/demo.git/': GnuTLS, handshake failed: The TLS connection was non-properly terminated.\n"+
		"remote: token ghp_0123456789abcdef rejected "+strings.Repeat("filler ", 80))

	_, err := w.FetchBase(context.Background(), testRepo("unused"), ws)
	if err == nil {
		t.Fatal("FetchBase succeeded despite persistent transient failures")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "runner: fetch base branch:") {
		t.Fatalf("error missing runner: fetch base branch: prefix: %q", msg)
	}
	if n := shimAttempts(t, state, "fetch"); n != 3 {
		t.Fatalf("fetch attempts = %d, want exactly 3", n)
	}
	if !strings.Contains(msg, "GnuTLS, handshake failed") {
		t.Fatalf("final error dropped the last attempt's transient cause: %q", msg)
	}
	for _, earlier := range []string{"first-attempt-cause", "second-attempt-cause"} {
		if strings.Contains(msg, earlier) {
			t.Fatalf("final error surfaced an earlier attempt's diagnostic %q: %q", earlier, msg)
		}
	}
	for _, leaked := range []string{"octo-user", "octo-pass", "ghp_0123456789abcdef"} {
		if strings.Contains(msg, leaked) {
			t.Fatalf("final error leaked credential material %q: %q", leaked, msg)
		}
	}
	if !strings.Contains(msg, "…") {
		t.Fatalf("oversized stderr was not truncated with an ellipsis: %q", msg)
	}
	if strings.ContainsAny(msg, "\n\r") {
		t.Fatalf("final error is not a single line: %q", msg)
	}
	if runes := utf8.RuneCountInString(msg); runes > 600 {
		t.Fatalf("final error is %d runes, exceeding the bounded diagnostic budget", runes)
	}
}

// TestFetchBasePermanentFailuresDoNotRetry proves permanent diagnostics fail
// fast on the first attempt — including one carrying a transient marker
// alongside a permanent one — while still surfacing the actionable cause.
func TestFetchBasePermanentFailuresDoNotRetry(t *testing.T) {
	origin := newOriginRepo(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		stderr string
		marker string
	}{
		{"missing remote ref", "fatal: couldn't find remote ref refs/heads/main", "couldn't find remote ref"},
		{"repository not found", "fatal: Repository not found", "Repository not found"},
		{"http 401", "fatal: unable to access 'https://github.com/octo/demo.git/info/refs?service=git-upload-pack': The requested URL returned error: 401", "returned error: 401"},
		{"http 403", "fatal: unable to access 'https://github.com/octo/demo.git/info/refs?service=git-upload-pack': The requested URL returned error: 403", "returned error: 403"},
		{"http 404", "fatal: unable to access 'https://github.com/octo/demo.git/info/refs?service=git-upload-pack': The requested URL returned error: 404", "returned error: 404"},
		{"authentication failed", "fatal: Authentication failed for 'https://github.com/octo/demo.git/'", "Authentication failed"},
		{"eof in proxy operand", "fatal: unable to access 'https://github.com/octo/demo.git/': Unsupported proxy syntax in 'eof:65536': Port number was not a decimal number between 0 and 65535", "Unsupported proxy syntax"},
		{"permission denied", "remote: Permission to octo/demo.git denied to deploy-key.\nfatal: unable to access 'https://github.com/octo/demo.git/': The requested URL returned error: 403", "Permission to octo/demo.git denied"},
		{"permanent wins over transient marker", "warning: Connection was reset\nfatal: unable to access 'https://github.com/octo/demo.git/': Authentication failed for 'https://github.com/octo/demo.git/'", "Authentication failed"},
		{"quoted missing repository wins over early eof", "fatal: early EOF\nfatal: repository 'https://github.com/octo/demo.git/' not found", "not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorktrees(t, origin)
			useRetryDelays(w, time.Millisecond, time.Millisecond)
			ws := mustPrepare(t, w, 23)
			state := installCountedGitShim(t)
			t.Setenv("CV_SHIM_FETCH_FAILS", "999")
			writeShimMessage(t, state, 0, tc.stderr)

			_, err := w.FetchBase(ctx, testRepo("unused"), ws)
			if err == nil {
				t.Fatalf("%s: FetchBase succeeded despite a permanent failure", tc.name)
			}
			if n := shimAttempts(t, state, "fetch"); n != 1 {
				t.Fatalf("%s: fetch attempts = %d, want exactly 1 (permanent failures must not retry)", tc.name, n)
			}
			if !strings.Contains(err.Error(), "runner: fetch base branch:") {
				t.Fatalf("%s: error missing phase prefix: %q", tc.name, err)
			}
			if !strings.Contains(err.Error(), tc.marker) {
				t.Fatalf("%s: error dropped the permanent diagnostic: %q", tc.name, err)
			}
		})
	}
}

// TestFetchBaseCancelDuringBackoffReturnsCanceledWithoutSecondAttempt
// cancels while the retry backoff is sleeping. Inside the synctest bubble,
// synctest.Wait returns only once the FetchBase goroutine is durably
// blocked — attempt 1 including its subprocess has fully completed and the
// goroutine is parked in the backoff select whose channels were all created
// inside the bubble — so the cancellation deterministically exercises the
// wait and can never interrupt an in-flight subprocess. A buggy extra
// attempt deadlocks the bubble (loud failure) instead of passing quietly.
func TestFetchBaseCancelDuringBackoffReturnsCanceledWithoutSecondAttempt(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	useRetryDelays(w, 30*time.Second, 30*time.Second)
	ws := mustPrepare(t, w, 24)
	state := installCountedGitShim(t)
	t.Setenv("CV_SHIM_FETCH_FAILS", "999")
	writeShimMessage(t, state, 0, "fatal: unable to access 'https://github.com/octo/demo.git/': Connection was reset")

	var fetchErr error
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { _, err := w.FetchBase(ctx, testRepo("unused"), ws); fetchErr = err }()
		synctest.Wait() // attempt 1 fully done; goroutine parked in the backoff select
		cancel()
		synctest.Wait() // FetchBase observed the cancellation and returned
	})
	if fetchErr != context.Canceled {
		t.Fatalf("FetchBase(cancelled during backoff) = %v, want exactly context.Canceled", fetchErr)
	}
	if n := shimAttempts(t, state, "fetch"); n != 1 {
		t.Fatalf("fetch attempts = %d after cancellation, want exactly 1", n)
	}
}

// TestPrepareRetriesTransientFetchFailureToExactSHA covers recovery through
// Prepare: after two transient failures the third attempt must fetch for
// real, and the fresh workspace's BaseSHA and HEAD must both equal the exact
// fetched origin tip.
func TestPrepareRetriesTransientFetchFailureToExactSHA(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	useRetryDelays(w, time.Millisecond, time.Millisecond)
	state := installCountedGitShim(t)
	t.Setenv("CV_SHIM_FETCH_FAILS", "2")
	writeShimMessage(t, state, 0, "fatal: unable to access 'https://github.com/octo/demo.git/': Connection was reset")

	ws, err := w.Prepare(context.Background(), testRepo("unused"), 25, 1)
	if err != nil {
		t.Fatalf("Prepare did not recover from transient fetch failures: %v", err)
	}
	fetched := originTip(t, origin)
	if ws.BaseSHA != fetched {
		t.Fatalf("BaseSHA = %s, want exact fetched SHA %s", ws.BaseSHA, fetched)
	}
	head, err := w.Head(context.Background(), ws)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if head != fetched {
		t.Fatalf("HEAD = %s, want exact fetched SHA %s", head, fetched)
	}
	if n := shimAttempts(t, state, "fetch"); n != 3 {
		t.Fatalf("fetch attempts = %d, want exactly 3", n)
	}
}

// TestFetchBaseRetrySeesAdvancedOriginTip advances origin before a retrying
// FetchBase: the cache still holds the stale pre-advance FETCH_HEAD, so only
// a real re-fetch can return the advanced tip; a stale snapshot cannot pass
// the exact-SHA assertion.
func TestFetchBaseRetrySeesAdvancedOriginTip(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	useRetryDelays(w, time.Millisecond, time.Millisecond)
	ctx := context.Background()
	repo := testRepo("unused")
	ws := mustPrepare(t, w, 26)

	pushed, err := pushOriginCommitE(origin, "later.txt")
	if err != nil {
		t.Fatalf("advance origin: %v", err)
	}
	state := installCountedGitShim(t)
	t.Setenv("CV_SHIM_FETCH_FAILS", "1")
	writeShimMessage(t, state, 0, "fatal: unable to access 'https://github.com/octo/demo.git/': Temporary failure in name resolution")

	sha, err := w.FetchBase(ctx, repo, ws)
	if err != nil {
		t.Fatalf("FetchBase after retry: %v", err)
	}
	if sha != pushed {
		t.Fatalf("FetchBase = %s, want advanced origin tip %s (stale FETCH_HEAD must not pass)", sha, pushed)
	}
	if n := shimAttempts(t, state, "fetch"); n != 2 {
		t.Fatalf("fetch attempts = %d, want exactly 2", n)
	}
}

// TestPushKeepsSingleAttemptOnTransientFailure pins invariant 3: a push is a
// side-effecting write, so neither push entry point may retry even when the
// failure message looks transient.
func TestPushKeepsSingleAttemptOnTransientFailure(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	useRetryDelays(w, time.Millisecond, time.Millisecond)
	ctx := context.Background()
	ws := mustPrepare(t, w, 27)
	head, err := w.Head(ctx, ws)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	state := installCountedGitShim(t)
	t.Setenv("CV_SHIM_PUSH_FAILS", "999")
	writeShimMessage(t, state, 0, "fatal: unable to access 'https://github.com/octo/demo.git/': GnuTLS, handshake failed: The TLS connection was non-properly terminated.")

	for _, tc := range []struct {
		name string
		push func() error
	}{
		{"PushSHA", func() error { return w.PushSHA(ctx, testRepo("unused"), ws, head) }},
		{"Push", func() error { _, err := w.Push(ctx, testRepo("unused"), ws); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := shimAttempts(t, state, "push")
			err := tc.push()
			if err == nil {
				t.Fatalf("%s succeeded despite a transient failure; writes must never retry", tc.name)
			}
			if n := shimAttempts(t, state, "push") - before; n != 1 {
				t.Fatalf("%s made %d push attempts, want exactly 1", tc.name, n)
			}
			if !strings.Contains(err.Error(), "GnuTLS, handshake failed") {
				t.Fatalf("%s error dropped the actionable cause: %q", tc.name, err)
			}
			if strings.ContainsAny(err.Error(), "\n\r") {
				t.Fatalf("%s error is not a single line: %q", tc.name, err)
			}
		})
	}
}

func TestFetchBaseDeletedTargetIgnoresCachedRef(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ctx := context.Background()
	repo := testRepo("unused")
	const branch = "release/ghp_a12345678901234567890123456789012345"
	repo.BaseBranch = branch
	gitT(t, origin, "update-ref", "refs/heads/"+branch, originTip(t, origin))
	ws, err := w.Prepare(ctx, repo, 27, 1)
	if err != nil {
		t.Fatal(err)
	}

	cache := w.cacheDir(w.Root, "octo", "demo")
	tracking := "refs/remotes/origin/" + branch
	tip := gitT(t, cache, "rev-parse", tracking)
	gitT(t, origin, "update-ref", "refs/tags/"+branch, tip)
	gitT(t, origin, "update-ref", "-d", "refs/heads/"+branch)
	state := installCountedGitShim(t)
	got, err := w.FetchBase(ctx, repo, ws)
	if got != "" || err == nil || !strings.Contains(err.Error(), "couldn't find remote ref") {
		t.Fatalf("deleted target returned cached tip %q or lost the cause: %v", got, err)
	}
	if strings.Contains(err.Error(), branch) || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("deleted target diagnostic contains a credential or newline")
	}
	if attempts := shimAttempts(t, state, "fetch"); attempts != 1 {
		t.Fatalf("permanent missing ref retried %d times", attempts)
	}
	if got := gitT(t, cache, "rev-parse", tracking); got != tip {
		t.Fatalf("missing target modified the historical tracking ref: %s, want %s", got, tip)
	}
}
