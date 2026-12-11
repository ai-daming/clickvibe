package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// connectRefusalStderr is the production connect record of a real paused
// delivery: the proxy refusals and dead networks behind issue #453 print
// exactly this curl wording.
const connectRefusalStderr = "fatal: unable to access 'https://github.com': Failed to connect to github.com port 443 after 134567 ms: Could not connect to server"

// newVerbRefusalFixture wraps newFixture with a local PATH git shim that
// fails the first `fails` invocations of `verb` with the production connect
// record, then delegates to the real Git. No credentials are involved
// anywhere in the fixture.
func newVerbRefusalFixture(t *testing.T, verb string, fails int) (mq *Git, remote, seed, shimDir string) {
	t.Helper()
	mq, remote, seed = newFixture(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve real git: %v", err)
	}
	shimDir = t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
count_file="%s/count.%s"
sub="$1"
if [ "$sub" = "-c" ]; then
  sub="$3"
fi
if [ "$sub" = "%s" ]; then
  n=$(cat "$count_file" 2>/dev/null || echo 0)
  echo $((n+1)) > "$count_file"
  if [ "$n" -lt "%d" ]; then
    cat >&2 <<'RECORD'
%s
RECORD
    exit 128
  fi
fi
exec "%s" "$@"
`, shimDir, verb, verb, fails, connectRefusalStderr, realGit)
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return mq, remote, seed, shimDir
}

func verbAttemptCount(t *testing.T, shimDir, verb string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(shimDir, "count."+verb))
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read counter: %v", err)
	}
	var n int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &n); err != nil {
		t.Fatalf("parse counter: %v", err)
	}
	return n
}

// TestPrepareConnectRefusalRetriesThenSucceeds proves the production connect
// record is waitable evidence on the bulk fetch: the first attempt fails and
// the second runs real Git to completion.
func TestPrepareConnectRefusalRetriesThenSucceeds(t *testing.T) {
	mq, remote, seed, shimDir := newVerbRefusalFixture(t, "fetch", 1)
	headA := pushChange(t, seed, "task-a", "a.txt")
	cand, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-a", Head: headA}})
	if err != nil {
		t.Fatalf("prepare after one connect refusal: %v", err)
	}
	defer cand.Close()
	if n := verbAttemptCount(t, shimDir, "fetch"); n != 2 {
		t.Fatalf("fetch shim attempts = %d, want 2", n)
	}
}

// TestPreparePersistentConnectRefusalCarriesWaitable proves a persistent
// connect refusal stays bounded to the existing attempt cap, keeps its
// single-line redacted diagnostic, and carries the waitable class to the
// caller through the mergequeue wrapping.
func TestPreparePersistentConnectRefusalCarriesWaitable(t *testing.T) {
	mq, remote, seed, shimDir := newVerbRefusalFixture(t, "fetch", 99)
	headB := pushChange(t, seed, "task-b", "b.txt")
	_, err := mq.Prepare(t.Context(), remote, "dev", "", []GitChange{{Ref: "refs/heads/task-b", Head: headB}})
	if err == nil {
		t.Fatal("persistent connect refusal must fail Prepare")
	}
	if n := verbAttemptCount(t, shimDir, "fetch"); n != 3 {
		t.Fatalf("bounded attempts = %d, want 3", n)
	}
	msg := err.Error()
	if strings.Count(msg, "\n") != 0 {
		t.Fatalf("diagnostic must stay single-line, got %q", msg)
	}
	if !strings.Contains(msg, "fetch base and changes") {
		t.Fatalf("lost operation context: %q", msg)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("connect refusal class = (%s, %v), want waitable", class, ok)
	}
}

// TestRemoteTipConnectRefusalRetriesThenSucceeds proves the same production
// record is waitable evidence on the read-only ls-remote path.
func TestRemoteTipConnectRefusalRetriesThenSucceeds(t *testing.T) {
	mq, remote, _, shimDir := newVerbRefusalFixture(t, "ls-remote", 1)
	tip, err := mq.remoteTip(t.Context(), remote, "refs/heads/dev")
	if err != nil {
		t.Fatalf("remote tip after one connect refusal: %v", err)
	}
	if tip == "" {
		t.Fatal("remote tip must not be empty")
	}
	if n := verbAttemptCount(t, shimDir, "ls-remote"); n != 2 {
		t.Fatalf("ls-remote shim attempts = %d, want 2", n)
	}
}

// TestRemoteTipPersistentConnectRefusalCarriesWaitable mirrors the fetch
// bounds on the ls-remote read: the attempt cap holds and the last failure
// carries the waitable class.
func TestRemoteTipPersistentConnectRefusalCarriesWaitable(t *testing.T) {
	mq, remote, _, shimDir := newVerbRefusalFixture(t, "ls-remote", 99)
	_, err := mq.remoteTip(t.Context(), remote, "refs/heads/dev")
	if err == nil {
		t.Fatal("persistent ls-remote refusal must fail")
	}
	if n := verbAttemptCount(t, shimDir, "ls-remote"); n != 3 {
		t.Fatalf("bounded attempts = %d, want 3", n)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("diagnostic must stay single-line, got %q", err.Error())
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("connect refusal class = (%s, %v), want waitable", class, ok)
	}
}

// TestRemoteTipParentDeadlineCarriesWaitable proves a read whose own caller
// budget runs out mid-attempt reports a waitable deadline, not a bare one:
// the pre-write read of Publish hands remoteTip exactly such a budget.
func TestRemoteTipParentDeadlineCarriesWaitable(t *testing.T) {
	newGitErrorShim(t)
	mq, remote, _ := newFixture(t)
	t.Setenv("MQ_SHIM_VERB", "ls-remote")
	t.Setenv("MQ_SHIM_HANG", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := mq.remoteTip(ctx, remote, "refs/heads/dev")
	if err == nil {
		t.Fatal("a hung ls-remote must fail once the caller budget runs out")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline identity lost: %v", err)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("caller-budget deadline class = (%s, %v), want waitable", class, ok)
	}
}

// TestInspectBudgetExhaustedIsWaitable pins the one branch of the remote
// branch read that does not pass through a git command's own record: a read
// ladder that overran its whole budget is as waitable as each of its attempts.
func TestInspectBudgetExhaustedIsWaitable(t *testing.T) {
	err := errInspectBudgetExhausted()
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "total budget") {
		t.Fatalf("budget exhaustion lost its identity or wording: %v", err)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("budget exhaustion class = (%s, %v), want waitable", class, ok)
	}
}

// newGitErrorShim prepends a PATH git shim that intercepts one verb. The
// intercepted verb either hangs forever (MQ_SHIM_HANG=1) or prints
// MQ_SHIM_STDERR to stderr and exits MQ_SHIM_CODE (default 128); every other
// invocation delegates to the real Git.
func newGitErrorShim(t *testing.T) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("resolve real git: %v", err)
	}
	shimDir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
sub="$1"
if [ "$sub" = "-c" ]; then
  sub="$3"
fi
if [ "$sub" = "$MQ_SHIM_VERB" ]; then
  if [ "$MQ_SHIM_HANG" = "1" ]; then
    exec sleep 60
  fi
  printf '%%s' "$MQ_SHIM_STDERR" >&2
  exit "${MQ_SHIM_CODE:-128}"
fi
exec "%s" "$@"
`, realGit)
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestGitErrorCarriesFailureClass pins the classification each gitError
// carries: the evidence its own stderr proves, a deadline-ended remote
// command as waitable, and no evidence for cancellation, local deadlines or
// truncated captures.
func TestGitErrorCarriesFailureClass(t *testing.T) {
	newGitErrorShim(t)
	g := Git{}
	dir := t.TempDir()
	for _, tc := range []struct {
		name     string
		verb     string
		stderr   string
		hang     bool
		deadline bool
		want     gitexec.FailureClass
		wantOK   bool
	}{
		{name: "connect refusal is waitable", verb: "fetch", stderr: connectRefusalStderr,
			want: gitexec.FailureWaitable, wantOK: true},
		{name: "credential prompt needs a human", verb: "fetch",
			stderr: "fatal: could not read Username for 'https://github.com': terminal prompts disabled",
			want:   gitexec.FailureNeedsHuman, wantOK: true},
		{name: "missing remote ref is deterministic", verb: "ls-remote",
			stderr: "fatal: couldn't find remote ref refs/heads/missing",
			want:   gitexec.FailureDeterministic, wantOK: true},
		{name: "truncated stderr carries no evidence", verb: "fetch",
			stderr: strings.Repeat("x", checkOutputLimit+64)},
		{name: "remote deadline is waitable", verb: "fetch", hang: true, deadline: true,
			want: gitexec.FailureWaitable, wantOK: true},
		{name: "local deadline carries no evidence", verb: "merge", hang: true, deadline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MQ_SHIM_VERB", tc.verb)
			t.Setenv("MQ_SHIM_STDERR", tc.stderr)
			if tc.hang {
				t.Setenv("MQ_SHIM_HANG", "1")
			} else {
				t.Setenv("MQ_SHIM_HANG", "")
			}
			ctx := t.Context()
			if tc.deadline {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
				defer cancel()
			}
			_, err := g.git(ctx, dir, tc.verb, "argument")
			if err == nil {
				t.Fatal("expected the shimmed command to fail")
			}
			var ge *gitError
			if !errors.As(err, &ge) {
				t.Fatalf("failure is not a gitError: %v", err)
			}
			if tc.deadline && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline identity lost: %v", err)
			}
			if tc.name == "truncated stderr carries no evidence" && !ge.stderrTruncated {
				t.Fatalf("capture was not truncated: %q", ge.stderr)
			}
			class, ok := ge.FailureClass()
			if ok != tc.wantOK || (ok && class != tc.want) {
				t.Fatalf("gitError class = (%s, %v), want (%s, %v)", class, ok, tc.want, tc.wantOK)
			}
			if ofClass, ofOK := gitexec.FailureClassOf(err); ofOK != tc.wantOK || (ofOK && ofClass != tc.want) {
				t.Fatalf("FailureClassOf = (%s, %v), want (%s, %v)", ofClass, ofOK, tc.want, tc.wantOK)
			}
		})
	}
}

// TestFailKeepsFailureClass proves fail() keeps the class it unwraps from a
// gitError on the mergequeue-prefixed error it returns, for both an evidence
// exit failure and a deadline-ended remote command, and that cancellation
// still carries no class.
func TestFailKeepsFailureClass(t *testing.T) {
	newGitErrorShim(t)
	g := Git{}
	dir := t.TempDir()
	t.Setenv("MQ_SHIM_VERB", "fetch")

	t.Setenv("MQ_SHIM_HANG", "")
	t.Setenv("MQ_SHIM_STDERR", connectRefusalStderr)
	_, err := g.git(t.Context(), dir, "fetch", "origin")
	if err == nil {
		t.Fatal("expected the shimmed fetch to fail")
	}
	wrapped := fail(err, "fetch base and changes")
	if !strings.HasPrefix(wrapped.Error(), "mergequeue: fetch base and changes: ") ||
		!strings.Contains(wrapped.Error(), "Failed to connect to github.com port 443") {
		t.Fatalf("wrapped cause lost its shape: %q", wrapped.Error())
	}
	if class, ok := gitexec.FailureClassOf(wrapped); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("fail() dropped the waitable class: (%s, %v)", class, ok)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	t.Setenv("MQ_SHIM_HANG", "1")
	_, derr := g.git(ctx, dir, "fetch", "origin")
	if derr == nil {
		t.Fatal("expected the hung fetch to fail")
	}
	dwrapped := fail(derr, "read remote branch")
	if !errors.Is(dwrapped, context.DeadlineExceeded) {
		t.Fatalf("deadline identity lost through fail(): %v", dwrapped)
	}
	if class, ok := gitexec.FailureClassOf(dwrapped); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("fail() dropped the deadline waitable class: (%s, %v)", class, ok)
	}

	cancelled, stop := context.WithCancel(context.Background())
	stop()
	_, cerr := g.git(cancelled, dir, "fetch", "origin")
	if cerr == nil {
		t.Fatal("expected the canceled fetch to fail")
	}
	cwrapped := fail(cerr, "fetch base and changes")
	if _, ok := gitexec.FailureClassOf(cwrapped); ok {
		t.Fatalf("cancellation must carry no class: %v", cwrapped)
	}
}

// TestCheckProxyFailureCarriesTheSharedClass proves every record the check
// recognizes as a proxy failure takes the queued-delivery route carrying the
// class the shared classifier gives the same record: proxy authentication
// needs a human, and everything else that leaves the change queued resolves
// by waiting. The route is the same for all of them.
func TestCheckProxyFailureCarriesTheSharedClass(t *testing.T) {
	const httpProxy = "http://proxy.invalid:3128"
	c := &Candidate{Dir: t.TempDir(), remote: "origin", branch: "refs/heads/dev", Head: strings.Repeat("a", 40)}
	for _, tc := range []struct {
		name, proxy, detail string
		want                gitexec.FailureClass
	}{
		{"older curl wording", httpProxy, "curl: (7) Failed to connect to proxy.invalid port 3128 after 0 ms: Could not connect to server", gitexec.FailureWaitable},
		{"newer curl wording", httpProxy, "curl: (7) Failed to connect to proxy.invalid port 3128 after 0 ms: Couldn't connect to server", gitexec.FailureWaitable},
		{"refusal through the proxy", httpProxy, "curl: (7) Failed to connect to github.com port 443 via proxy.invalid after 3 ms: Could not connect to server", gitexec.FailureWaitable},
		{"proxy gateway answer", httpProxy, "curl: (7) CONNECT tunnel failed, response 504", gitexec.FailureWaitable},
		{"proxy tunnel cut", httpProxy, "curl: (56) Proxy CONNECT aborted due to timeout", gitexec.FailureWaitable},
		{"proxy name unresolved", httpProxy, "curl: (5) Could not resolve proxy: proxy.invalid", gitexec.FailureWaitable},
		{"proxy authentication", httpProxy, "curl: (56) CONNECT tunnel failed, response 407", gitexec.FailureNeedsHuman},
		{"proxy authentication code", httpProxy, "fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': Received HTTP code 407 from proxy after CONNECT", gitexec.FailureNeedsHuman},
		{"socks rejection", "socks5://proxy.invalid:1080", "curl: (97) User was rejected by the SOCKS5 server (0 5).", gitexec.FailureNeedsHuman},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("https_proxy", "")
			g := Git{Proxy: config.Proxy{URL: tc.proxy}}
			t.Setenv("QUEUE_TEST_DIAGNOSTIC", tc.detail)
			err := g.Check(t.Context(), c, `printf '%s\n' "$QUEUE_TEST_DIAGNOSTIC" >&2; exit 19`)
			if !errors.Is(err, errCheckProxy) || errors.Is(err, ErrCheckFailed) {
				t.Fatalf("proxy failure took the wrong route: %v", err)
			}
			if class, ok := gitexec.FailureClassOf(err); !ok || class != tc.want {
				t.Fatalf("proxy failure class = (%s, %v), want %s", class, ok, tc.want)
			}
			// The same record read by the shared classifier directly must
			// agree with what the check reported for it. The check hands the
			// classifier the record without the curl tool prefix.
			if shared := gitexec.ClassifyEvidence(checkCurlError.ReplaceAllString(tc.detail, "")); shared != tc.want {
				t.Fatalf("shared classifier says %s for the same record, want %s", shared, tc.want)
			}
			if strings.Contains(err.Error(), "\n") {
				t.Fatalf("cause must stay single-line: %q", err.Error())
			}
		})
	}
}
