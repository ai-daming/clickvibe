package boardipc

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

const testToken = "board-secret-token"

func start(t *testing.T, handler func(context.Context, string, json.RawMessage) (any, error)) string {
	t.Helper()
	dir := t.TempDir()
	server := NewServer()
	t.Cleanup(server.Close)
	endpoint, cleanup, err := server.Open(dir, testToken, handler)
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

func TestReadMineFilter(t *testing.T) {
	endpoint := start(t, func(ctx context.Context, token string, raw json.RawMessage) (any, error) {
		return raw, nil
	})
	out, _, err := runCLI(t, endpoint, []string{"read", "--mine"}, "")
	if err != nil || !strings.Contains(out, `"mine":true`) {
		t.Fatalf("read --mine: %s %v", out, err)
	}
	out, _, err = runCLI(t, endpoint, []string{"read", "--worker", "W-123"}, "")
	if err != nil || !strings.Contains(out, `"worker":"W-123"`) {
		t.Fatalf("read --worker: %s %v", out, err)
	}
}

func TestQuotedPageFitsReply(t *testing.T) {
	quote := map[string]any{
		"id": 1, "repo": "acme/widget", "issue": 1, "author_role": "worker",
		"author_id": "worker-1", "author_display": strings.Repeat("<", 512), "excerpt": strings.Repeat("<", 120),
	}
	quotes := make([]any, 20)
	for index := range quotes {
		quotes[index] = quote
	}
	post, err := json.Marshal(map[string]any{
		"body": strings.Repeat("<", stdinMax), "author_label": quote["author_display"],
		"author_display": quote["author_display"], "quotes": quotes,
	})
	if err != nil {
		t.Fatal(err)
	}
	if size := 100 * len(post); size > replyMax {
		t.Fatalf("100 escaped posts and quotes need at least %d bytes, transport limit %d", size, replyMax)
	}
}

func TestPostQuotes(t *testing.T) {
	endpoint := start(t, func(ctx context.Context, token string, raw json.RawMessage) (any, error) {
		return raw, nil
	})
	out, _, err := runCLI(t, endpoint, []string{"post", "--quote", "34", "--quote=33"}, "  新想法\n")
	if err != nil || !strings.Contains(out, `"quote_ids":[34,33]`) || !strings.Contains(out, `"body":"  新想法\n"`) {
		t.Fatalf("post with quotes: %s %v", out, err)
	}
	for _, bad := range []string{"0", "-1", "3.3", "9999999999999999999999"} {
		if _, _, err := runCLI(t, endpoint, []string{"post", "--quote", bad}, "note"); err == nil || !strings.Contains(err.Error(), "quote") {
			t.Fatalf("quote %q: %v", bad, err)
		}
	}
	out, _, err = runCLI(t, endpoint, []string{"post", "--help"}, "")
	if err != nil || !strings.Contains(out, "--quote") {
		t.Fatalf("help: %s %v", out, err)
	}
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
	endpoint, cleanup, err := NewServer().Open(base, testToken, func(ctx context.Context, op string, raw json.RawMessage) (any, error) {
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
	// os.Mkdir masks the mode with the process umask: under umask 077 the
	// call above lands at 0700, so the CLI would accept the endpoint (and
	// time out waiting for a reply) instead of rejecting it. Chmod sets the
	// exact mode without mutating the process-wide umask, keeping the
	// fixture loose under any caller umask.
	if err := os.Chmod(endpoint, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvEndpoint, endpoint)
	t.Setenv(EnvToken, testToken)
	var stdout, stderr bytes.Buffer
	err = Run(context.Background(), []string{"read", "--repo", "x"}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("expected the CLI to reject a non-0700 endpoint")
	}
	// Pin the specific rejection: any other error (for example a connect
	// timeout after the CLI accepted a umask-tightened 0700 endpoint) must
	// fail here.
	if !strings.Contains(err.Error(), "private 0700") {
		t.Fatalf("expected the private-0700 rejection, got: %q", err.Error())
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
	// No endpoint mutation: the rejection fires before any request file is
	// published, so the rejected directory must still be empty.
	entries, err := os.ReadDir(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("CLI wrote into the rejected endpoint: %v", entries)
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

// signProof mirrors the CLI-side proof construction for crafted requests.
func signProof(token, id string, payload json.RawMessage) string {
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte(id))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestEnvelopeCarriesProofNotToken(t *testing.T) {
	// Private 0700 temp endpoint with no daemon running: nothing renames the
	// request away while the test inspects it.
	endpoint, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(endpoint, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- call(ctx, endpoint, testToken, rawRequest{Op: "read", Repo: "x"}, io.Discard)
	}()
	var wire []byte
	deadline := time.Now().Add(5 * time.Second)
	for wire == nil && time.Now().Before(deadline) {
		entries, err := os.ReadDir(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if _, ok := requestID(entry.Name()); ok {
				wire, err = os.ReadFile(filepath.Join(endpoint, entry.Name()))
				if err != nil {
					t.Fatal(err)
				}
				break
			}
		}
		if wire == nil {
			time.Sleep(5 * time.Millisecond)
		}
	}
	cancel()
	<-done // join the caller; inspection below no longer races it
	if wire == nil {
		t.Fatal("request envelope never appeared")
	}
	if strings.Contains(string(wire), testToken) {
		t.Fatalf("envelope serialized the session token: %s", wire)
	}
	var env envelope
	if err := json.Unmarshal(wire, &env); err != nil {
		t.Fatalf("envelope is not valid JSON: %v (%s)", err, wire)
	}
	if env.Proof == "" || len(env.Request) == 0 {
		t.Fatalf("envelope missing proof or request: %s", wire)
	}
}

func TestProofBindsIDAndPayload(t *testing.T) {
	calls := make(chan struct{}, 1)
	endpoint := start(t, func(ctx context.Context, op string, raw json.RawMessage) (any, error) {
		calls <- struct{}{}
		return "ok", nil
	})
	writeRequest := func(id string, payload json.RawMessage, proof string) {
		t.Helper()
		request, _, _ := names(id)
		wire, err := json.Marshal(envelope{Proof: proof, Request: payload})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(endpoint, request), wire, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	waitReply := func(id string) string {
		t.Helper()
		_, _, response := names(id)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			data, err := os.ReadFile(filepath.Join(endpoint, response))
			if err == nil {
				// Consume the reply so a later waitReply for the same ID
				// cannot read this stale response (duplicate-replay case).
				_ = os.Remove(filepath.Join(endpoint, response))
				return string(data)
			}
			if !os.IsNotExist(err) {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("no reply arrived")
		return ""
	}
	payload := json.RawMessage(`{"op":"read","repo":"x"}`)
	t.Run("id mismatch", func(t *testing.T) {
		id := uuid.NewString()
		writeRequest(id, payload, signProof(testToken, uuid.NewString(), payload))
		reply := waitReply(id)
		if strings.Contains(reply, `"result"`) {
			t.Fatalf("wrong-ID proof accepted: %s", reply)
		}
	})
	t.Run("payload mismatch", func(t *testing.T) {
		id := uuid.NewString()
		writeRequest(id, payload, signProof(testToken, id, json.RawMessage(`{"op":"read","repo":"y"}`)))
		reply := waitReply(id)
		if strings.Contains(reply, `"result"`) {
			t.Fatalf("wrong-payload proof accepted: %s", reply)
		}
	})
	t.Run("wrong session token", func(t *testing.T) {
		id := uuid.NewString()
		writeRequest(id, payload, signProof("other-session", id, payload))
		reply := waitReply(id)
		if strings.Contains(reply, `"result"`) {
			t.Fatalf("foreign-session proof accepted: %s", reply)
		}
	})
	t.Run("duplicate replay", func(t *testing.T) {
		id := uuid.NewString()
		writeRequest(id, payload, signProof(testToken, id, payload))
		first := waitReply(id)
		if !strings.Contains(first, `"result"`) {
			t.Fatalf("valid signed request rejected: %s", first)
		}
		<-calls
		writeRequest(id, payload, signProof(testToken, id, payload))
		second := waitReply(id)
		if strings.Contains(second, `"result"`) {
			t.Fatalf("replayed request accepted: %s", second)
		}
	})
	t.Run("correctly signed", func(t *testing.T) {
		id := uuid.NewString()
		writeRequest(id, payload, signProof(testToken, id, payload))
		reply := waitReply(id)
		if !strings.Contains(reply, `"result":"ok"`) {
			t.Fatalf("correctly signed request failed: %s", reply)
		}
	})
	select {
	case <-calls:
	default:
	}
	if len(calls) != 0 {
		t.Fatal("handler ran for a rejected request")
	}
}

func TestSlowEndpointDoesNotBlockOthers(t *testing.T) {
	server := NewServer()
	t.Cleanup(server.Close)
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	slowEndpoint, slowCleanup, err := server.Open(t.TempDir(), testToken, func(ctx context.Context, op string, raw json.RawMessage) (any, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return "slow", nil
	})
	if err != nil {
		t.Fatalf("Open slow: %v", err)
	}
	t.Cleanup(slowCleanup)
	var closeRelease sync.Once
	t.Cleanup(func() { closeRelease.Do(func() { close(release) }) })
	fastEndpoint, fastCleanup, err := server.Open(t.TempDir(), testToken, func(ctx context.Context, op string, raw json.RawMessage) (any, error) {
		return "fast", nil
	})
	if err != nil {
		t.Fatalf("Open fast: %v", err)
	}
	t.Cleanup(fastCleanup)
	slowDone := make(chan error, 1)
	go func() {
		slowDone <- call(context.Background(), slowEndpoint, testToken, rawRequest{Op: "read"}, io.Discard)
	}()
	// Only once the slow handler is truly stuck may the fast endpoint be
	// exercised: while the slow endpoint holds its batch, the fast endpoint
	// must still make progress through the same shared polling loop.
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow handler never started")
	}
	fastDone := make(chan error, 1)
	go func() {
		fastDone <- call(context.Background(), fastEndpoint, testToken, rawRequest{Op: "read"}, io.Discard)
	}()
	select {
	case err := <-fastDone:
		if err != nil {
			t.Fatalf("fast endpoint failed while slow handler blocked: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("slow endpoint blocked the shared loop")
	}
	// Drain the slow call so its goroutine never outlives the test.
	closeRelease.Do(func() { close(release) })
	if err := <-slowDone; err != nil {
		t.Fatalf("slow call: %v", err)
	}
}

func TestBoundedSlowCallOnSameEndpoint(t *testing.T) {
	release := make(chan struct{})
	endpoint := start(t, func(ctx context.Context, op string, raw json.RawMessage) (any, error) {
		<-release
		return "late", nil
	})
	t.Cleanup(func() { close(release) })
	// While the first batch is stuck, the shared loop never starts a second
	// batch for this endpoint; the CLI call must fail bounded, not hang.
	t.Setenv(EnvEndpoint, endpoint)
	t.Setenv(EnvToken, testToken)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := Run(ctx, []string{"read", "--repo", "x"}, strings.NewReader(""), &stdout, &stderr)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected a bounded timeout, got %v", err)
	}
}

func TestServerCloseIsIdempotent(t *testing.T) {
	server := NewServer()
	dir := t.TempDir()
	endpoint, cleanup, err := server.Open(dir, testToken, func(ctx context.Context, op string, raw json.RawMessage) (any, error) {
		return "ok", nil
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	server.Close()
	server.Close() // idempotent
	cleanup()
	cleanup() // idempotent
	if _, err := os.Stat(endpoint); !os.IsNotExist(err) {
		t.Fatalf("endpoint survived server close: %v", err)
	}
	if _, _, err := server.Open(dir, testToken, func(ctx context.Context, op string, raw json.RawMessage) (any, error) {
		return nil, nil
	}); err == nil {
		t.Fatal("Open succeeded after server close")
	}
}

type deliveryProbe struct {
	mu    sync.Mutex
	calls int
}

func (p *deliveryProbe) hit() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
}

func (p *deliveryProbe) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type deliveredReply struct {
	Value string `json:"value"`
	probe *deliveryProbe
}

func (d deliveredReply) Delivered() { d.probe.hit() }

func syncEndpoint(t *testing.T, handler func(context.Context, string, json.RawMessage) (any, error)) *boardEndpoint {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return &boardEndpoint{root: root, token: testToken, handler: handler}
}

func writeClaim(t *testing.T, ep *boardEndpoint, id string, payload json.RawMessage) {
	t.Helper()
	_, claim, _ := names(id)
	wire, err := json.Marshal(envelope{Proof: signProof(ep.token, id, payload), Request: payload})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(ep.root, claim, wire); err != nil {
		t.Fatal(err)
	}
}

func readReply(t *testing.T, ep *boardEndpoint, id string) string {
	t.Helper()
	_, _, response := names(id)
	data, err := ep.root.ReadFile(response)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestDeliveredAfterReplyWritten(t *testing.T) {
	probe := &deliveryProbe{}
	endpoint := start(t, func(ctx context.Context, token string, raw json.RawMessage) (any, error) {
		return deliveredReply{Value: "ok", probe: probe}, nil
	})
	out, stderr, err := runCLI(t, endpoint, []string{"read"}, "")
	if err != nil {
		t.Fatalf("Run: %v (stderr: %s)", err, stderr)
	}
	if !strings.Contains(out, `"ok"`) {
		t.Fatalf("unexpected output: %q", out)
	}
	deadline := time.Now().Add(5 * time.Second)
	for probe.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if probe.count() != 1 {
		t.Fatalf("Delivered calls after the reply write: %d", probe.count())
	}
}

func TestDeliveredSkippedOnHandlerError(t *testing.T) {
	probe := &deliveryProbe{}
	ep := syncEndpoint(t, func(ctx context.Context, token string, raw json.RawMessage) (any, error) {
		return deliveredReply{Value: "ok", probe: probe}, errors.New("handler failed")
	})
	id := uuid.NewString()
	writeClaim(t, ep, id, json.RawMessage(`{"op":"read"}`))
	_, claim, response := names(id)
	ep.handle(context.Background(), id, claim, response)
	if reply := readReply(t, ep, id); !strings.Contains(reply, "handler failed") {
		t.Fatalf("reply lost the handler error: %s", reply)
	}
	if probe.count() != 0 {
		t.Fatal("Delivered was called after a handler error")
	}
}

func TestDeliveredSkippedOnReplyOverLimit(t *testing.T) {
	probe := &deliveryProbe{}
	ep := syncEndpoint(t, func(ctx context.Context, token string, raw json.RawMessage) (any, error) {
		return deliveredReply{Value: strings.Repeat("a", replyMax), probe: probe}, nil
	})
	id := uuid.NewString()
	writeClaim(t, ep, id, json.RawMessage(`{"op":"read"}`))
	_, claim, response := names(id)
	ep.handle(context.Background(), id, claim, response)
	if reply := readReply(t, ep, id); reply != `{"error":"reply exceeds the transport limit"}` {
		t.Fatalf("reply is not the transport-limit error: %s", reply)
	}
	if probe.count() != 0 {
		t.Fatal("Delivered was called for an over-limit reply")
	}
}

func TestDeliveredSkippedWhenReplyWriteFails(t *testing.T) {
	probe := &deliveryProbe{}
	ran := make(chan struct{}, 1)
	ep := syncEndpoint(t, func(ctx context.Context, token string, raw json.RawMessage) (any, error) {
		ran <- struct{}{}
		return deliveredReply{Value: "ok", probe: probe}, nil
	})
	id := uuid.NewString()
	writeClaim(t, ep, id, json.RawMessage(`{"op":"read"}`))
	_, claim, response := names(id)
	if err := ep.root.Mkdir(response, 0o700); err != nil {
		t.Fatal(err)
	}
	ep.handle(context.Background(), id, claim, response)
	select {
	case <-ran:
	default:
		t.Fatal("handler never ran")
	}
	if probe.count() != 0 {
		t.Fatal("Delivered was called after a failed reply write")
	}
}
