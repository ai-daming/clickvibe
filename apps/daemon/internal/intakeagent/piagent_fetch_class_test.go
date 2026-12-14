package intakeagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// gitFetchClassCases pins both intake entrances (daemon intakeagent and
// feishu-bridge intake) to the same answer for the same Git fetch failure:
// the returned error carries the strongest class its usable stderr evidence
// proves. Keep this table byte-identical across the two packages.
// brokenPipeFetchStderr is the issue #490 transport record: the peer
// dropped the transfer mid-write.
const brokenPipeFetchStderr = "fatal: unable to access 'https://github.com/ai-daming/clickvibe': Send failure: Broken pipe"

var gitFetchClassCases = []struct {
	name      string
	stderr    string
	exitCode  int
	haveExit  bool
	overflow  bool
	wantOK    bool
	wantClass gitexec.FailureClass
}{
	// Waitable: the production connect records, classified identically at
	// both entrances.
	{"could not connect", "fatal: unable to access 'https://github.com': Failed to connect to github.com port 443 after 134567 ms: Could not connect to server\n", 128, true, false, true, gitexec.FailureWaitable},
	{"could not connect, older curl", "fatal: unable to access 'https://github.com': Failed to connect to github.com port 443 after 133927 ms: Couldn't connect to server\n", 128, true, false, true, gitexec.FailureWaitable},
	{"connection refused", "fatal: unable to access 'https://github.com': Failed to connect to github.com port 443 after 21 ms: Connection refused\n", 128, true, false, true, gitexec.FailureWaitable},
	{"empty reply", "fatal: unable to access 'https://github.com': Empty reply from server\n", 128, true, false, true, gitexec.FailureWaitable},
	{"openssl read eof", "fatal: unable to access 'https://github.com': OpenSSL SSL_read: Unexpected EOF reading, errno 0\n", 128, true, false, true, gitexec.FailureWaitable},
	// Issue #490: mid-write transport interruptions, in the direct and
	// RPC/curl-wrapped records, wait like any other transient read.
	{"send failure broken pipe", "fatal: unable to access 'https://github.com/ai-daming/clickvibe': Send failure: Broken pipe\n", 128, true, false, true, gitexec.FailureWaitable},
	{"rpc failed curl 55 broken pipe", "error: RPC failed; curl 55 Send failure: Broken pipe\n", 128, true, false, true, gitexec.FailureWaitable},
	{"rpc failed curl 52 empty reply", "error: RPC failed; curl 52 Empty reply from server\n", 128, true, false, true, gitexec.FailureWaitable},
	{"rpc failed curl 92 http2 stream", "error: RPC failed; curl 92 HTTP/2 stream 7 was not closed cleanly: CANCEL (err 8)\n", 128, true, false, true, gitexec.FailureWaitable},
	// Only a human can repair this.
	{"credentials prompt disabled", "fatal: could not read Username for 'https://github.com': terminal prompts disabled\n", 128, true, false, true, gitexec.FailureNeedsHuman},
	// No usable evidence, so the failure carries no class at all.
	{"overflowing stderr", strings.Repeat("fatal: unable to access 'https://github.com': Empty reply from server\n", 4), 128, true, true, false, ""},
	{"no exit error", "fatal: unable to access 'https://github.com': Empty reply from server\n", 0, false, false, false, ""},
}

// exitErrorFixture produces a real *exec.ExitError carrying the wanted exit
// code by running a tiny command: no git, no network.
func exitErrorFixture(t *testing.T, code int) *exec.ExitError {
	t.Helper()
	var exit *exec.ExitError
	if err := exec.Command("/bin/sh", "-c", "exit "+strconv.Itoa(code)).Run(); !errors.As(err, &exit) {
		t.Fatalf("fixture: expected an *exec.ExitError, got %v", err)
	}
	return exit
}

func TestGitFetchFailureCarriesEvidenceClass(t *testing.T) {
	for _, tc := range gitFetchClassCases {
		t.Run(tc.name, func(t *testing.T) {
			stderr := limitedBuffer{limit: 16 << 10}
			if tc.overflow {
				stderr = limitedBuffer{limit: 8}
			}
			_, _ = stderr.Write([]byte(tc.stderr))
			var cause error = errors.New("git: command launch failed")
			if tc.haveExit {
				cause = exitErrorFixture(t, tc.exitCode)
			}
			failure := classifyGitFetchFailure(stderr, cause, "+refs/heads/dev:refs/heads/dev")
			class, ok := gitexec.FailureClassOf(failure)
			if ok != tc.wantOK || (ok && class != tc.wantClass) {
				t.Fatalf("FailureClassOf(classifyGitFetchFailure(...)) = %q, %t; want %q, present %t", class, ok, tc.wantClass, tc.wantOK)
			}
		})
	}
}

// warmGitShim pays the one-time cost of this machine's security scan for a
// freshly written executable, so the fetch under test sees git's ordinary
// timing instead of a multi-second first-exec delay.
func warmGitShim(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command(path, "-c", "x=y", "-c", "a=b", "-C", t.TempDir(), "config", "--list").CombinedOutput(); err != nil {
		t.Fatalf("shim warm-up: %v %s", err, out)
	}
}

// TestFetchDeadlineCarriesWaitableClass pins the two deadline paths of
// PiAgent.fetch: whatever ends the bounded fetch — an attempt that outlives
// its attempt deadline, or the parent budget expiring while the retry loop
// backs off — must return an error that still carries the waitable class.
func TestFetchDeadlineCarriesWaitableClass(t *testing.T) {
	const ref = "+refs/heads/dev:refs/heads/dev"

	t.Run("attempt timeout", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		// The shim hangs on fetch, so the attempt deadline (and then the
		// parent budget) ends the fetch; every timing on a loaded machine
		// still ends in a deadline, so only the class is asserted here.
		shim := filepath.Join(dir, "git")
		if err := os.WriteFile(shim, []byte(`#!/bin/sh
if [ "$7" = fetch ]; then
	exec sleep 60
fi
exit 0
`), 0o700); err != nil {
			t.Fatal(err)
		}
		warmGitShim(t, shim)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		err := NewPiAgent(PiOptions{}).fetch(ctx, dir, dir, ref)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("fetch with a hung git = %v, want a deadline", err)
		}
		if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
			t.Fatalf("an attempt that timed out carries class %q, %t; want %q, true", class, ok, gitexec.FailureWaitable)
		}
	})

	t.Run("backoff budget expiry", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		shim := filepath.Join(dir, "git")
		if err := os.WriteFile(shim, []byte(`#!/bin/sh
if [ "$7" = fetch ]; then
	printf '%s\n' "fatal: unable to access 'https://github.com': Empty reply from server" >&2
	exit 128
fi
exit 0
`), 0o700); err != nil {
			t.Fatal(err)
		}
		warmGitShim(t, shim)
		// Both warmed attempts fail fast, so the one-second budget always
		// lands inside the second backoff (500ms + 1500ms spans it with
		// wide margins) and never during an attempt.
		ctx, cancel := context.WithTimeout(t.Context(), 1*time.Second)
		defer cancel()
		err := NewPiAgent(PiOptions{}).fetch(ctx, dir, dir, ref)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("fetch with an expiring budget = %v, want a deadline", err)
		}
		if !strings.Contains(err.Error(), "retry backoff") {
			t.Fatalf("budget expiry during backoff = %q, want the retry-backoff cause", err)
		}
		if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
			t.Fatalf("a budget expiring in the backoff carries class %q, %t; want %q, true", class, ok, gitexec.FailureWaitable)
		}
	})
}

func intakePrepareGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitEnv("")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// intakePrepareOrigin builds a local bare origin whose v2 branch starts at
// README.md = "hello".
func intakePrepareOrigin(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	base := t.TempDir()
	work := filepath.Join(base, "work")
	bare := filepath.Join(base, "origin.git")
	intakePrepareGit(t, "", "init", "--bare", bare)
	intakePrepareGit(t, "", "clone", bare, work)
	intakePrepareGit(t, work, "config", "user.email", "t@t")
	intakePrepareGit(t, work, "config", "user.name", "t")
	intakePrepareGit(t, work, "checkout", "-b", "v2")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	intakePrepareGit(t, work, "add", "-A")
	intakePrepareGit(t, work, "commit", "-qm", "init")
	intakePrepareGit(t, work, "push", "-q", "origin", "v2")
	return bare
}

// intakePrepareAdvance pushes newer README content to v2 and returns the
// exact fresh branch SHA on the local origin.
func intakePrepareAdvance(t *testing.T, bare, content string) string {
	t.Helper()
	work := t.TempDir()
	intakePrepareGit(t, "", "clone", "--quiet", bare, work)
	intakePrepareGit(t, work, "config", "user.email", "t@t")
	intakePrepareGit(t, work, "config", "user.name", "t")
	intakePrepareGit(t, work, "checkout", "-q", "v2")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	intakePrepareGit(t, work, "add", "-A")
	intakePrepareGit(t, work, "commit", "-qm", "advance")
	intakePrepareGit(t, work, "push", "-q", "origin", "v2")
	return intakePrepareGit(t, bare, "rev-parse", "refs/heads/v2")
}

func writeIntakeRealGitWrapper(t *testing.T, dir string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec '" + strings.ReplaceAll(realGit, "'", "'\"'\"'") + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "real-git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

// TestIntakePrepareBrokenPipeSnapshotPaths covers the issue #490 transport
// record at the daemon snapshot entry against a real local origin with a
// seeded stale snapshot: retry yields the exact fresh SHA and content,
// persistent failure never serves the stale snapshot, and caller cancellation
// stops after the first failed attempt.
func TestIntakePrepareBrokenPipeSnapshotPaths(t *testing.T) {
	const brokenPipeRecord = "error: RPC failed; curl 55 Send failure: Broken pipe"

	// seedPrepare warms the cache on README.md "hello" and then advances the
	// remote to "updated", returning the agent, bare cache path, old and
	// fresh branch SHAs.
	seedPrepare := func(t *testing.T) (*PiAgent, string, string, string) {
		t.Helper()
		bare := intakePrepareOrigin(t)
		oldSHA := intakePrepareGit(t, bare, "rev-parse", "refs/heads/v2")
		p := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir(), FetchMinInterval: time.Hour})
		p.githubRepo = func(string) string { return bare }
		snap, cleanup, err := p.prepare(t.Context(), "acme/app", "v2", "")
		if err != nil {
			t.Fatalf("seed prepare: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(snap, "README.md"))
		cleanup()
		if err != nil || string(got) != "hello" {
			t.Fatalf("seed snapshot content = %q, err = %v, want hello", got, err)
		}
		freshSHA := intakePrepareAdvance(t, bare, "updated")
		return p, filepath.Join(p.cacheDir, "acme__app", "repo.git"), oldSHA, freshSHA
	}

	t.Run("retry reaches fresh snapshot", func(t *testing.T) {
		p, cacheBare, _, freshSHA := seedPrepare(t)
		dir := t.TempDir()
		writeIntakeRealGitWrapper(t, dir)
		script := fmt.Sprintf(`#!/bin/sh
if [ "$7" = fetch ]; then
	if [ ! -e "${0%%/*}/attempts" ]; then
		printf 'fetch\n' >> "${0%%/*}/attempts"
		printf '%%s\n' '%s' >&2
		exit 128
	fi
	printf 'fetch\n' >> "${0%%/*}/attempts"
fi
exec "${0%%/*}/real-git" "$@"
`, brokenPipeRecord)
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

		snap, cleanup, err := p.prepareBranch(t.Context(), "acme/app", "v2", "", true)
		if err != nil {
			t.Fatalf("explicit prepare after one broken pipe: %v", err)
		}
		defer cleanup()
		content, err := os.ReadFile(filepath.Join(snap, "README.md"))
		if err != nil || string(content) != "updated" {
			t.Fatalf("fresh snapshot content = %q, err = %v, want updated", content, err)
		}
		attempts, err := os.ReadFile(filepath.Join(dir, "attempts"))
		if err != nil || string(attempts) != "fetch\nfetch\n" {
			t.Fatalf("fetch attempts = %q, err = %v, want two fetches", attempts, err)
		}
		if got := intakePrepareGit(t, cacheBare, "rev-parse", "refs/heads/v2"); got != freshSHA {
			t.Fatalf("cached branch = %s, want fresh SHA %s", got, freshSHA)
		}
	})

	t.Run("persistent failure refuses stale snapshot", func(t *testing.T) {
		p, cacheBare, oldSHA, freshSHA := seedPrepare(t)
		dir := t.TempDir()
		writeIntakeRealGitWrapper(t, dir)
		script := fmt.Sprintf(`#!/bin/sh
if [ "$7" = fetch ]; then
	printf 'fetch\n' >> "${0%%/*}/attempts"
	printf '%%s\n' '%s' >&2
	exit 128
fi
exec "${0%%/*}/real-git" "$@"
`, brokenPipeRecord)
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

		snap, cleanup, err := p.prepareBranch(t.Context(), "acme/app", "v2", "", true)
		if cleanup != nil {
			cleanup()
		}
		if err == nil || snap != "" {
			t.Fatalf("persistent broken pipe must not serve the seeded stale snapshot: snap=%q err=%v", snap, err)
		}
		if !strings.Contains(err.Error(), "git fetch failed; refusing stale cache") {
			t.Fatalf("missing fail-closed snapshot cause: %v", err)
		}
		attempts, err := os.ReadFile(filepath.Join(dir, "attempts"))
		if err != nil || strings.Count(string(attempts), "fetch") != 3 {
			t.Fatalf("persistent broken-pipe fetch attempts = %q, err = %v, want 3", attempts, err)
		}
		if got := intakePrepareGit(t, cacheBare, "rev-parse", "refs/heads/v2"); got != oldSHA || got == freshSHA {
			t.Fatalf("failed fetch moved cached branch to %s, want unchanged %s", got, oldSHA)
		}
	})

	t.Run("caller cancellation bounds attempts", func(t *testing.T) {
		p, _, _, _ := seedPrepare(t)
		dir := t.TempDir()
		writeIntakeRealGitWrapper(t, dir)
		script := fmt.Sprintf(`#!/bin/sh
if [ "$7" = fetch ]; then
	printf 'fetch\n' >> "${0%%/*}/attempts"
	printf '%%s\n' '%s' >&2
	exit 128
fi
exec "${0%%/*}/real-git" "$@"
`, brokenPipeRecord)
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if b, err := os.ReadFile(filepath.Join(dir, "attempts")); err == nil && strings.Contains(string(b), "fetch") {
					time.Sleep(20 * time.Millisecond)
					cancel()
					return
				}
				<-ticker.C
			}
		}()
		snap, cleanup, err := p.prepareBranch(ctx, "acme/app", "v2", "", true)
		<-done
		if cleanup != nil {
			cleanup()
		}
		if snap != "" || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled broken-pipe prepare = snap %q err %v, want no snapshot and context.Canceled", snap, err)
		}
		attempts, readErr := os.ReadFile(filepath.Join(dir, "attempts"))
		if readErr != nil || string(attempts) != "fetch\n" {
			t.Fatalf("attempts after cancellation = %q, err = %v, want exactly 1", attempts, readErr)
		}
	})
}
