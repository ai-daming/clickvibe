package boardipc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "board-secret-token"

func start(t *testing.T, handler func(context.Context, string, json.RawMessage) (any, error)) string {
	t.Helper()
	dir := t.TempDir()
	endpoint, cleanup, err := Open(dir, handler)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(cleanup)
	return endpoint
}

func runCLI(t *testing.T, endpoint string, args []string, stdin string) (string, string, error) {
	t.Helper()
	t.Setenv(EnvEndpoint, endpoint)
	t.Setenv(EnvToken, testToken)
	var stdout, stderr bytes.Buffer
	err := Run(context.Background(), args, strings.NewReader(stdin), &stdout, &stderr)
	return stdout.String(), stderr.String(), err
}

func info(t *testing.T, op, payload string) (any, error) {
	t.Helper()
	return map[string]any{"op": op, "payload": payload}, nil
}

func TestRoundTripRead(t *testing.T) {
	endpoint := start(t, func(ctx context.Context, token string, raw json.RawMessage) (any, error) {
		if token != testToken {
			return nil, fmt.Errorf("unexpected token %q", token)
		}
		var opts struct {
			Repo   string `json:"repo"`
			Issue  int    `json:"issue"`
			Query  string `json:"query"`
			Limit  int    `json:"limit"`
			Before int64  `json:"before"`
		}
		if err := json.Unmarshal(raw, &opts); err != nil {
			return nil, err
		}
		return opts, nil
	})
	out, stderr, err := runCLI(t, endpoint, []string{"read", "--repo", "clickvibe", "--issue", "447", "--query", "ipc", "--limit", "5", "--before", "1700000000"}, "")
	if err != nil {
		t.Fatalf("Run: %v (stderr: %s)", err, stderr)
	}
	if stderr != "" {
		t.Fatalf("unexpected stderr: %s", stderr)
	}
	var got struct {
		Repo   string `json:"repo"`
		Issue  int    `json:"issue"`
		Query  string `json:"query"`
		Limit  int    `json:"limit"`
		Before int64  `json:"before"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &got); err != nil {
		t.Fatalf("output is not one JSON value: %v (%q)", err, out)
	}
	if got.Repo != "clickvibe" || got.Issue != 447 || got.Query != "ipc" || got.Limit != 5 || got.Before != 1700000000 {
		t.Fatalf("options did not round trip: %+v", got)
	}
}

func TestTokenReachesHandler(t *testing.T) {
	endpoint := start(t, func(ctx context.Context, token string, raw json.RawMessage) (any, error) {
		if token != testToken {
			return nil, fmt.Errorf("unexpected token %q", token)
		}
		var env struct {
			Op   string `json:"op"`
			Body string `json:"body"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, err
		}
		if env.Op != "post" {
			return nil, fmt.Errorf("unexpected op %q", env.Op)
		}
		return map[string]any{"body": env.Body}, nil
	})
	out, stderr, err := runCLI(t, endpoint, []string{"post"}, "hello")
	if err != nil {
		t.Fatalf("Run: %v (stderr: %s)", err, stderr)
	}
	if stderr != "" {
		t.Fatalf("unexpected stderr: %s", stderr)
	}
	if !strings.Contains(out, `"body":"hello"`) {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestPostExactMultilineBody(t *testing.T) {
	const body = "line one\nline two with 中文\n\nline four\n"
	received := make(chan string, 1)
	endpoint := start(t, func(ctx context.Context, token string, raw json.RawMessage) (any, error) {
		var opts struct {
			Op   string `json:"op"`
			Body string `json:"body"`
		}
		if err := json.Unmarshal(raw, &opts); err != nil {
			return nil, err
		}
		if opts.Op != "post" {
			return nil, fmt.Errorf("unexpected op %q", opts.Op)
		}
		received <- opts.Body
		return "ok", nil
	})
	out, stderr, err := runCLI(t, endpoint, []string{"post"}, body)
	if err != nil {
		t.Fatalf("Run: %v (stderr: %s)", err, stderr)
	}
	select {
	case got := <-received:
		if got != body {
			t.Fatalf("body changed in transit: %q", got)
		}
	default:
		t.Fatal("handler never received the body")
	}
	if strings.TrimSpace(out) != `"ok"` {
		t.Fatalf("unexpected output: %q", out)
	}
}

func TestReplyKeepsNumericPrecision(t *testing.T) {
	endpoint := start(t, func(ctx context.Context, op string, raw json.RawMessage) (any, error) {
		return map[string]any{"id": int64(9007199254740993)}, nil
	})
	out, _, err := runCLI(t, endpoint, []string{"read"}, "")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(strings.TrimSpace(out), "9007199254740993") {
		t.Fatalf("numeric precision lost: %q", out)
	}
}

func TestHelpWithoutEndpointOrStdin(t *testing.T) {
	t.Setenv(EnvEndpoint, "")
	t.Setenv(EnvToken, "")
	var stdout, stderr bytes.Buffer
	// A stdin that fails the test on any Read must never be touched by --help.
	stdin := readTrap{t: t}
	err := Run(context.Background(), []string{"read", "--help"}, stdin, &stdout, &stderr)
	if err != nil {
		t.Fatalf("--help returned %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "--repo") || !strings.Contains(stdout.String(), "standard input") {
		t.Fatalf("help text incomplete: %s", stdout.String())
	}
}

func TestInvalidInputs(t *testing.T) {
	endpoint := start(t, func(ctx context.Context, op string, raw json.RawMessage) (any, error) {
		t.Error("handler must not run for invalid input")
		return nil, nil
	})
	cases := []struct {
		name  string
		args  []string
		stdin string
	}{
		{"unknown command", []string{"delete"}, ""},
		{"no command", []string{}, ""},
		{"unknown flag", []string{"read", "--bogus"}, ""},
		{"negative issue", []string{"read", "--issue", "-1"}, ""},
		{"negative limit", []string{"read", "--limit", "-3"}, ""},
		{"read extra positional", []string{"read", "extra"}, ""},
		{"post with flag", []string{"post", "--repo", "x"}, ""},
		{"post extra positional", []string{"post", "extra"}, ""},
		{"oversized post", []string{"post"}, strings.Repeat("a", stdinMax+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := runCLI(t, endpoint, tc.args, tc.stdin)
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), "\n") {
				t.Fatalf("error is not single-line: %q", err.Error())
			}
		})
	}
	t.Run("invalid UTF-8 post", func(t *testing.T) {
		t.Setenv(EnvEndpoint, endpoint)
		t.Setenv(EnvToken, testToken)
		var stdout, stderr bytes.Buffer
		err := Run(context.Background(), []string{"post"}, bytes.NewReader([]byte{0xff, 0xfe}), &stdout, &stderr)
		if err == nil {
			t.Fatal("expected an error for invalid UTF-8")
		}
	})
}

func TestFailureAndTokenRedaction(t *testing.T) {
	endpoint := start(t, func(ctx context.Context, op string, raw json.RawMessage) (any, error) {
		return nil, fmt.Errorf("lookup failed near %s\ncalled from repo store", testToken)
	})
	_, stderr, err := runCLI(t, endpoint, []string{"read", "--repo", "x"}, "")
	if err == nil {
		t.Fatal("expected the handler error to surface")
	}
	if stderr != "" {
		t.Fatalf("Run must not print to stderr, got: %q", stderr)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("error leaked the token: %q", err.Error())
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("error is not single-line: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("error lost the failure cause: %q", err.Error())
	}
}

func TestCancellation(t *testing.T) {
	release := make(chan struct{})
	endpoint := start(t, func(ctx context.Context, op string, raw json.RawMessage) (any, error) {
		<-release
		return "late", nil
	})
	t.Cleanup(func() { close(release) })
	t.Setenv(EnvEndpoint, endpoint)
	t.Setenv(EnvToken, testToken)
	ctx, cancel := context.WithCancel(context.Background())
	var stdout, stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, []string{"read", "--repo", "x"}, strings.NewReader(""), &stdout, &stderr)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if strings.Contains(err.Error(), testToken) {
			t.Fatalf("error leaked the token: %q", err.Error())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}

func TestConcurrentRequestsKeepIdentity(t *testing.T) {
	endpoint := start(t, func(ctx context.Context, token string, raw json.RawMessage) (any, error) {
		var env struct {
			Op   string `json:"op"`
			Repo string `json:"repo"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, err
		}
		if token != testToken {
			return nil, fmt.Errorf("unexpected token %q", token)
		}
		if env.Op != "read" {
			return nil, fmt.Errorf("unexpected op %q", env.Op)
		}
		return map[string]any{"repo": env.Repo}, nil
	})
	t.Setenv(EnvEndpoint, endpoint)
	t.Setenv(EnvToken, testToken)
	var wg sync.WaitGroup
	results := make(chan string, 2)
	for _, repo := range []string{"alpha", "beta"} {
		wg.Add(1)
		go func(repo string) {
			defer wg.Done()
			var stdout, stderr bytes.Buffer
			err := Run(context.Background(), []string{"read", "--repo", repo}, strings.NewReader(""), &stdout, &stderr)
			if err != nil {
				t.Errorf("Run(%s): %v (stderr: %s)", repo, err, stderr.String())
				return
			}
			results <- repo + ":" + strings.TrimSpace(stdout.String())
		}(repo)
	}
	wg.Wait()
	close(results)
	seen := make(map[string]int, 2)
	for line := range results {
		seen[line]++
	}
	if seen["alpha:{\"repo\":\"alpha\"}"] != 1 || seen["beta:{\"repo\":\"beta\"}"] != 1 {
		t.Fatalf("replies crossed or were lost: %v", seen)
	}
}

func TestCleanupIsIdempotentAndScoped(t *testing.T) {
	base := t.TempDir()
	// Open resolves the canonical (symlink-free) base before creating the
	// endpoint, so compare against the resolved directory.
	resolved, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	keeper := filepath.Join(base, "keeper")
	if err := os.Mkdir(keeper, 0o700); err != nil {
		t.Fatal(err)
	}
	endpoint, cleanup, err := Open(base, func(ctx context.Context, op string, raw json.RawMessage) (any, error) {
		return info(t, op, string(raw))
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if filepath.Dir(endpoint) != resolved {
		t.Fatalf("endpoint %s is not a direct child of %s", endpoint, resolved)
	}
	fi, err := os.Stat(endpoint)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("endpoint must be a private 0700 directory: %v %v", fi, err)
	}
	cleanup()
	cleanup() // idempotent
	if _, err := os.Stat(endpoint); !os.IsNotExist(err) {
		t.Fatalf("endpoint survived cleanup: %v", err)
	}
	if _, err := os.Stat(keeper); err != nil {
		t.Fatalf("cleanup touched a sibling: %v", err)
	}
}

func TestCLIRejectsLooseEndpointWithoutChmod(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	endpoint := filepath.Join(base, "loose")
	if err := os.Mkdir(endpoint, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvEndpoint, endpoint)
	t.Setenv(EnvToken, testToken)
	var stdout, stderr bytes.Buffer
	err = Run(context.Background(), []string{"read", "--repo", "x"}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("expected the CLI to reject a non-0700 endpoint")
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("error leaked the token: %q", err.Error())
	}
	fi, err := os.Lstat(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("CLI changed endpoint permissions: %v", fi.Mode().Perm())
	}
}

func TestCanceledContextSkipsStdinAndEnv(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Env is left unset: if the ctx check ran after the env lookup, the error
	// would be about the missing endpoint instead of cancellation.
	var stdout, stderr bytes.Buffer
	err := Run(ctx, []string{"post"}, readTrap{t: t}, &stdout, &stderr)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr: %q", stderr.String())
	}
}

// readTrap fails the test if any code path reads stdin.
type readTrap struct{ t *testing.T }

func (r readTrap) Read(p []byte) (int, error) {
	r.t.Error("stdin was read")
	return 0, errors.New("stdin is closed")
}
