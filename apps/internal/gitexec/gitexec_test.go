package gitexec

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// TestTransportStallEnv pins the environment form of the shared Git
// transport stall: GIT_CONFIG_* entries carrying curl's low-speed abort, so
// a stalled transfer ends itself with concrete waitable evidence while a
// progressing one keeps its whole phase budget. The entries must not touch
// argv, because callers and test shims match the command line shape.
func TestTransportStallEnv(t *testing.T) {
	if got := TransportStallEnv(90 * time.Second); !slices.Equal(got, []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http.lowSpeedLimit",
		"GIT_CONFIG_VALUE_0=1",
		"GIT_CONFIG_KEY_1=http.lowSpeedTime",
		"GIT_CONFIG_VALUE_1=90",
	}) {
		t.Fatalf("TransportStallEnv(90s) = %v", got)
	}
	// A sub-second stall still rounds up to a whole second of zero progress.
	if got := TransportStallEnv(250 * time.Millisecond); !slices.Contains(got, "GIT_CONFIG_VALUE_1=1") {
		t.Fatalf("TransportStallEnv(250ms) = %v, want a one-second bound", got)
	}
	if got := TransportStallEnv(0); got != nil || TransportStallEnv(-time.Second) != nil {
		t.Fatalf("a nonpositive stall must disable the mechanism, got %v / %v",
			TransportStallEnv(0), TransportStallEnv(-time.Second))
	}
	if DefaultTransportStall <= time.Second {
		t.Fatalf("DefaultTransportStall = %s, want a sustained-lack-of-progress bound", DefaultTransportStall)
	}
}

func TestCommandCancellationStopsTransportChild(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "child-survived")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CV_TEST_GIT_CHILD_MARKER", marker)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(`#!/bin/sh
(/bin/sleep 1; printf 'still running\n' > "$CV_TEST_GIT_CHILD_MARKER") &
printf 'ready\n'
wait
`), 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := Command(ctx, "fetch")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready, err := bufio.NewReader(stdout).ReadString('\n')
	cancel()
	waitErr := cmd.Wait()
	if err != nil || ready != "ready\n" || waitErr == nil {
		t.Fatalf("ready = %q, read error = %v, wait error = %v", ready, err, waitErr)
	}
	// If only the Git parent was killed, its child would still write the marker.
	<-time.After(1100 * time.Millisecond)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transport child survived cancellation: stat error = %v", err)
	}
}

func TestIsTransientReadFailure(t *testing.T) {
	transient := []string{
		"The requested URL returned error: 503",
		"fatal: unable to access 'https://x/': The requested URL returned error: 503",
		"Git error: RPC failed; HTTP 502",
		"CONNECT tunnel failed, response 503",
		"Failed to connect to proxy.invalid port 8080 after 30001 ms: Connection timed out",
		"Connection was reset",
		"Could not resolve host",
		"GnuTLS handshake failed",
		"GnuTLS, handshake failed: The TLS connection was non-properly terminated.",
		"OpenSSL SSL_connect: error",
		"TLS handshake failure",
		"fatal: early EOF",
		"fatal: unable to access 'https://github.com/octo/repository not found.git/': early EOF",
		"error: RPC failed; curl 56 GnuTLS recv error (-9): Error decoding the received TLS packet.\nerror: 29801 bytes of body are still expected\nfetch-pack: unexpected disconnect while reading sideband packet\nfatal: early EOF",
	}
	for _, s := range transient {
		if !IsTransientReadFailure(s) {
			t.Errorf("want transient: %q", s)
		}
	}
	permanent := []string{
		"fatal: Authentication failed for 'https://x' and The requested URL returned error: 503",
		"fatal: unable to access 'https://u:tok@proxy/': CONNECT tunnel failed, response 407",
		"fatal: unable to access 'https://x/': SSL certificate problem: self signed certificate",
		"error: RPC failed; curl 56 Recv failure: TLS certificate verify failed",
		"fatal: could not read Username: permission denied",
		"fatal: repository 'https://host/repo.git/' not found",
		"remote: Repository not found.",
		"fatal: invalid refspec",
		"error: pathspec 'eof' did not match any file(s) known to git",
		"some proxy path named eof with no git framing",
		"EOF",
		"The requested URL returned error: 404",
		"HTTP 403",
	}
	for _, s := range permanent {
		if IsTransientReadFailure(s) {
			t.Errorf("want permanent: %q", s)
		}
	}
}

func TestRetryRead(t *testing.T) {
	ctx := context.Background()
	// defaults: nil delays -> up to 3 attempts
	n := 0
	err := RetryRead(ctx, nil, func(i int) (bool, error) {
		n++
		if i < 2 {
			return true, errors.New("boom")
		}
		return false, errors.New("perm")
	})
	if n != 2 || !strings.Contains(err.Error(), "perm") {
		t.Fatalf("n=%d err=%v", n, err)
	}
	// empty delays: no retry
	n = 0
	err = RetryRead(ctx, []time.Duration{}, func(i int) (bool, error) {
		n++
		return true, errors.New("boom")
	})
	if n != 1 {
		t.Fatalf("empty delays attempts=%d", n)
	}
	// permanent: no retry
	n = 0
	err = RetryRead(ctx, []time.Duration{time.Millisecond}, func(i int) (bool, error) {
		n++
		return false, errors.New("perm")
	})
	if n != 1 || err == nil {
		t.Fatalf("permanent attempts=%d", n)
	}
	// nil err never retried
	n = 0
	err = RetryRead(ctx, nil, func(i int) (bool, error) { n++; return true, nil })
	if n != 1 || err != nil {
		t.Fatalf("nil err attempts=%d err=%v", n, err)
	}
	// bounded exhaustion preserves the raw last error unchanged
	err = RetryRead(ctx, []time.Duration{time.Millisecond, time.Millisecond}, func(i int) (bool, error) {
		return true, errors.New("last")
	})
	if err == nil || err.Error() != "last" {
		t.Fatalf("exhaustion err=%v", err)
	}
	// cancelled during backoff: ctx.Err() wins over the last attempt error
	ctx2, cancel := context.WithCancel(context.Background())
	err = RetryRead(ctx2, []time.Duration{10 * time.Millisecond}, func(i int) (bool, error) {
		cancel()
		return true, errors.New("orig")
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx wait err=%v, want context canceled", err)
	}
	// cancelled before a subsequent attempt: ctx.Err() wins
	ctx4, cancel4 := context.WithCancel(context.Background())
	n = 0
	err = RetryRead(ctx4, []time.Duration{time.Millisecond}, func(i int) (bool, error) {
		n++
		if i == 1 {
			cancel4()
		}
		return true, errors.New("boom")
	})
	if n != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-attempt cancel attempts=%d err=%v", n, err)
	}
	// cancelled after callback: ctx.Err() wins over a non-wrapping error
	ctx5, cancel5 := context.WithCancel(context.Background())
	err = RetryRead(ctx5, nil, func(i int) (bool, error) {
		cancel5()
		return true, errors.New("boom")
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("post-callback cancel err=%v, want context canceled", err)
	}
	// an error wrapping ctx.Err() is returned as-is after cancellation
	ctx6, cancel6 := context.WithCancel(context.Background())
	wrapped := fmt.Errorf("git fetch: %w", context.Canceled)
	err = RetryRead(ctx6, nil, func(i int) (bool, error) {
		cancel6()
		return true, wrapped
	})
	if err != wrapped || !errors.Is(err, context.Canceled) {
		t.Fatalf("wrapped ctx err=%v, want original error preserved", err)
	}
	// parent context takes priority even over callback success
	ctx7, cancel7 := context.WithCancel(context.Background())
	err = RetryRead(ctx7, nil, func(i int) (bool, error) {
		cancel7()
		return false, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("success race err=%v, want context canceled", err)
	}
	// already-cancelled context: first attempt never runs
	n = 0
	ctx8, cancel8 := context.WithCancel(context.Background())
	cancel8()
	err = RetryRead(ctx8, nil, func(i int) (bool, error) { n++; return true, nil })
	if n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled attempts=%d err=%v", n, err)
	}
}

func TestRetryReadWithAttemptTimeout(t *testing.T) {
	delays := []time.Duration{time.Second, time.Second}
	t.Run("first attempt times out and second succeeds", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			attempts := 0
			err := RetryReadWithAttemptTimeout(ctx, 10*time.Second, delays, func(attemptCtx context.Context, attempt int) (bool, error) {
				attempts++
				if attempt == 1 {
					<-attemptCtx.Done()
					return false, fmt.Errorf("fetch: %w", attemptCtx.Err())
				}
				return false, attemptCtx.Err()
			})
			if err != nil || attempts != 2 {
				t.Fatalf("attempts = %d, err = %v, want two attempts and success", attempts, err)
			}
		})
	})
	t.Run("persistent hang stops at the attempt limit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			attempts := 0
			err := RetryReadWithAttemptTimeout(t.Context(), 10*time.Second, delays, func(ctx context.Context, _ int) (bool, error) {
				attempts++
				<-ctx.Done()
				return false, ctx.Err()
			})
			if attempts != 3 || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "attempt 3 timed out after 10s") {
				t.Fatalf("attempts = %d, err = %v, want three attempts and the last timeout", attempts, err)
			}
		})
	})
	t.Run("total budget interrupts the second attempt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			attempts := 0
			err := RetryReadWithAttemptTimeout(ctx, 10*time.Second, delays, func(ctx context.Context, _ int) (bool, error) {
				attempts++
				<-ctx.Done()
				return false, ctx.Err()
			})
			// The parent deadline surfaces as the context error itself,
			// carrying the class of a read that ran out of time.
			if attempts != 2 || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("attempts = %d, err = %v, want two attempts and the parent deadline", attempts, err)
			}
		})
	})
	t.Run("parent cancellation stops immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		attempts := 0
		err := RetryReadWithAttemptTimeout(ctx, time.Minute, delays, func(ctx context.Context, _ int) (bool, error) {
			attempts++
			cancel()
			return false, ctx.Err()
		})
		if attempts != 1 || err != context.Canceled {
			t.Fatalf("attempts = %d, err = %v, want one attempt and cancellation", attempts, err)
		}
	})
}

func TestIsTransientReadFailureEvidence(t *testing.T) {
	transient := []string{
		"error: RPC failed; curl 28 Connection timed out after 30001 milliseconds",
		"error: RPC failed; curl 56 GnuTLS recv error (-9): Error decoding the received TLS packet.",
		"error: RPC failed; curl 18 transfer closed with 120 bytes remaining to read",
		"error: RPC failed; HTTP 502 curl 22 The requested URL returned error: 502",
		"Failed to connect to host.invalid port 443 after 130000 ms: Connection timed out",
		"GnuTLS recv error (-110): The TLS connection was non-properly terminated",
		// A refused connection is waitable whatever the port: the same curl
		// record with port 443 is the production failure of #453.
		"Failed to connect to proxy.invalid port 407 after 10 ms: Connection refused",
	}
	for _, s := range transient {
		if !IsTransientReadFailure(s) {
			t.Errorf("want transient: %q", s)
		}
	}
	permanent := []string{
		// A bare RPC failed record carries no concrete evidence.
		"error: RPC failed; result=1",
		// Missing ref is definitive even when a transient record follows.
		"fatal: couldn't find remote ref refs/heads/dev\nfatal: early EOF",
		// Auth veto wins over transient noise.
		"fatal: early EOF\nfatal: Authentication failed",
		"fatal: unable to access 'https://host/operation-timed-out/': 404",
	}
	for _, s := range permanent {
		if IsTransientReadFailure(s) {
			t.Errorf("want permanent: %q", s)
		}
	}
}

func TestPayloadURLsCannotForgeHints(t *testing.T) {
	payloads := []string{
		// Unquoted URL tokens are masked whole, including hint words inside.
		"https://host.invalid/early EOF",
		"https://host.invalid/Connection-was-reset",
		"https://host.invalid/could-not-resolve-host timed out",
		"https://user:secret@host.invalid/GnuTLS-handshake",
		// Quoted operands are masked before matching.
		"fetching 'https://host.invalid/repo Operation timed out'",
		// Arbitrary remote: output is skipped; only the definitive
		// Repository-not-found record survives.
		"remote: Enjoy https://hints/connection was reset",
		"remote: please see https://docs/early EOF",
	}
	for _, s := range payloads {
		if IsTransientReadFailure(s) {
			t.Errorf("payload forged a hint: %q", s)
		}
	}
	// The definitive remote record still vetoes as permanent.
	if IsTransientReadFailure("remote: Repository not found.") {
		t.Error("definitive remote Repository not found must classify permanent")
	}
}

func TestProxyEnv(t *testing.T) {
	base := []string{"PATH=/bin", "HTTP_PROXY=http://old:1", "NO_PROXY=corp.internal,junk", "no_proxy=dup", "no_proxy=corp.internal"}
	got := ProxyEnv(base, "http://p:2", []string{"db.internal", " junk "})
	want := []string{
		"PATH=/bin",
		"HTTP_PROXY=http://p:2", "http_proxy=http://p:2",
		"HTTPS_PROXY=http://p:2", "https_proxy=http://p:2",
		"ALL_PROXY=http://p:2", "all_proxy=http://p:2",
		"NO_PROXY=127.0.0.1,localhost,::1,corp.internal,junk,dup,db.internal",
		"no_proxy=127.0.0.1,localhost,::1,corp.internal,junk,dup,db.internal",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v", got)
	}
	if base[1] != "HTTP_PROXY=http://old:1" {
		t.Fatal("base mutated")
	}
	if got2 := ProxyEnv(base, "", nil); strings.Join(got2, "|") != strings.Join(base, "|") {
		t.Fatal("empty proxy must return base")
	}
}

func TestRedactProxyCredentials(t *testing.T) {
	in := "http://user:secret@proxy:8080\nhttps://u:p@h/x\nsocks5://a:b@h:1\nnotaproxy http://x@y"
	out := RedactProxyCredentials(in)
	for _, leak := range []string{"secret", ":b@"} {
		if strings.Contains(out, leak) {
			t.Fatalf("leak %q in %q", leak, out)
		}
	}
	if !strings.Contains(out, "http://[REDACTED]@proxy:8080") || !strings.Contains(out, "socks5://[REDACTED]@h:1") {
		t.Fatalf("out=%q", out)
	}
}
