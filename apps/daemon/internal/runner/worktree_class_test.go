package runner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// connectRefusalStderr is the production connect record of a real paused
// delivery: the dead networks and proxy refusals behind issue #453 print
// exactly this curl wording.
const connectRefusalStderr = "fatal: unable to access 'https://github.com': Failed to connect to github.com port 443 after 134567 ms: Could not connect to server"

// TestFetchBaseConnectRefusalRetriesThenSucceeds proves the production
// connect record is waitable evidence on the base fetch: the first attempt
// fails and the second fetches the exact origin tip for real.
func TestFetchBaseConnectRefusalRetriesThenSucceeds(t *testing.T) {
	origin := newOriginRepo(t)
	ctx := context.Background()
	w := newWorktrees(t, origin)
	useRetryDelays(w, time.Millisecond, time.Millisecond)
	ws := mustPrepare(t, w, 51)
	state := installCountedGitShim(t)
	t.Setenv("CV_SHIM_FETCH_FAILS", "1")
	writeShimMessage(t, state, 0, connectRefusalStderr)

	sha, err := w.FetchBase(ctx, testRepo("unused"), ws)
	if err != nil {
		t.Fatalf("FetchBase did not recover from the connect refusal: %v", err)
	}
	if want := originTip(t, origin); sha != want {
		t.Fatalf("FetchBase = %s, want exact fetched tip %s", sha, want)
	}
	if n := shimAttempts(t, state, "fetch"); n != 2 {
		t.Fatalf("fetch attempts = %d, want exactly 2", n)
	}
}

// TestFetchBasePersistentConnectRefusalCarriesWaitable proves a persistent
// connect refusal stays bounded to the existing attempt cap, keeps its
// bounded single-line diagnostic, and carries the waitable class to the
// caller.
func TestFetchBasePersistentConnectRefusalCarriesWaitable(t *testing.T) {
	origin := newOriginRepo(t)
	ctx := context.Background()
	w := newWorktrees(t, origin)
	useRetryDelays(w, time.Millisecond, time.Millisecond)
	ws := mustPrepare(t, w, 52)
	state := installCountedGitShim(t)
	t.Setenv("CV_SHIM_FETCH_FAILS", "999")
	writeShimMessage(t, state, 0, connectRefusalStderr)

	_, err := w.FetchBase(ctx, testRepo("unused"), ws)
	if err == nil {
		t.Fatal("FetchBase succeeded despite persistent connect refusals")
	}
	if n := shimAttempts(t, state, "fetch"); n != 3 {
		t.Fatalf("fetch attempts = %d, want exactly 3", n)
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "runner: fetch base branch:") || strings.ContainsAny(msg, "\n\r") {
		t.Fatalf("final error lost the bounded phase prefix or single line: %q", msg)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("persistent connect refusal class = (%s, %v), want waitable", class, ok)
	}
}

// TestGitExitErrorCarriesFailureClass pins the classification a typed Git
// exit failure carries: the class its complete stderr capture proves, and no
// evidence at all from a truncated capture.
func TestGitExitErrorCarriesFailureClass(t *testing.T) {
	origin := newOriginRepo(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		stderr string
		want   gitexec.FailureClass
		wantOK bool
	}{
		{name: "connect refusal is waitable", stderr: connectRefusalStderr,
			want: gitexec.FailureWaitable, wantOK: true},
		{name: "authentication needs a human",
			stderr: "fatal: unable to access 'https://github.com/octo/demo.git/': Authentication failed for 'https://github.com/octo/demo.git/'",
			want:   gitexec.FailureNeedsHuman, wantOK: true},
		{name: "missing remote ref is deterministic",
			stderr: "fatal: couldn't find remote ref refs/heads/missing",
			want:   gitexec.FailureDeterministic, wantOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorktrees(t, origin)
			ws := mustPrepare(t, w, 61)
			head, err := w.Head(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			state := installCountedGitShim(t)
			t.Setenv("CV_SHIM_PUSH_FAILS", "999")
			writeShimMessage(t, state, 0, tc.stderr)

			err = w.PushSHA(ctx, testRepo("unused"), ws, head)
			if err == nil {
				t.Fatal("push must fail")
			}
			var ge *gitExitError
			if !errors.As(err, &ge) {
				t.Fatalf("failure is not a typed git exit error: %v", err)
			}
			if ge.code != 128 {
				t.Fatalf("exit code = %d, want 128", ge.code)
			}
			class, ok := ge.FailureClass()
			if ok != tc.wantOK || (ok && class != tc.want) {
				t.Fatalf("gitExitError class = (%s, %v), want (%s, %v)", class, ok, tc.want, tc.wantOK)
			}
			if ofClass, ofOK := gitexec.FailureClassOf(err); ofOK != tc.wantOK || (ofOK && ofClass != tc.want) {
				t.Fatalf("FailureClassOf = (%s, %v), want (%s, %v)", ofClass, ofOK, tc.want, tc.wantOK)
			}
			if n := shimAttempts(t, state, "push"); n != 1 {
				t.Fatalf("push attempts = %d, want exactly one (writes never retry)", n)
			}
		})
	}

	t.Run("truncated capture carries no evidence", func(t *testing.T) {
		w := newWorktrees(t, origin)
		ws := mustPrepare(t, w, 62)
		head, err := w.Head(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		state := installCountedGitShim(t)
		t.Setenv("CV_SHIM_PUSH_FAILS", "999")
		writeShimMessage(t, state, 0, connectRefusalStderr+"\n"+strings.Repeat("x", 9*1024))

		err = w.PushSHA(ctx, testRepo("unused"), ws, head)
		if err == nil {
			t.Fatal("push must fail")
		}
		var ge *gitExitError
		if !errors.As(err, &ge) {
			t.Fatalf("failure is not a typed git exit error: %v", err)
		}
		if ge.code != 128 || ge.StderrState() != github.SourceTruncated {
			t.Fatalf("expected a real exit with a truncated capture: code=%d state=%s", ge.code, ge.StderrState())
		}
		if _, ok := ge.FailureClass(); ok {
			t.Fatal("truncated capture must carry no evidence")
		}
	})
}

// TestPushDeadlineCarriesWaitableClass proves a push ended by its caller's
// deadline carries the waitable class — the exact source of a production
// pause whose whole cause was "context deadline exceeded" — while the error
// text stays the bare context deadline.
func TestPushDeadlineCarriesWaitableClass(t *testing.T) {
	origin := newOriginRepo(t)
	w := newWorktrees(t, origin)
	ws := mustPrepare(t, w, 55)
	head, err := w.Head(context.Background(), ws)
	if err != nil {
		t.Fatal(err)
	}
	// A local endpoint that accepts but never answers: the push hangs there
	// until the caller's short deadline ends it.
	hanging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(hanging.Close)
	w.resolveURL = func(config.Repo) string { return hanging.URL }

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = w.PushSHA(ctx, testRepo("unused"), ws, head)
	if err == nil {
		t.Fatal("push against a dead endpoint must fail")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("push deadline error = %v, want context.DeadlineExceeded", err)
	}
	if msg := err.Error(); msg != context.DeadlineExceeded.Error() {
		t.Fatalf("push error text changed: %q", msg)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("deadline-ended push class = (%s, %v), want waitable", class, ok)
	}
}
