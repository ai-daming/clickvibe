package node

// Platform-verify runner-side tests (#828): the idle claim poll, the exact
// head fetch through a local dumb-HTTP Git remote, isolated command
// execution and the receipt posting, plus the failure paths (fetch failure,
// failing command, credential-free command environment).

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestVerifyCommandEnvScrubsCredentials(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "leaky")
	t.Setenv("CLICKVIBE_ADMIN_PASSWORD", "leaky")
	t.Setenv("MY_SERVICE_TOKEN", "leaky")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "leaky")
	t.Setenv("DB_PASSWORD", "leaky")
	t.Setenv("SAFE_VARIABLE", "kept")
	env := verifyCommandEnv()
	joined := strings.Join(env, "\n")
	for _, leak := range []string{"CV_SERVER_TOKEN", "CLICKVIBE_ADMIN_PASSWORD", "MY_SERVICE_TOKEN", "AWS_SECRET_ACCESS_KEY", "DB_PASSWORD"} {
		if strings.Contains(joined, leak) {
			t.Fatalf("verifyCommandEnv leaked %s: %v", leak, env)
		}
	}
	if !strings.Contains(joined, "SAFE_VARIABLE=kept") {
		t.Fatalf("verifyCommandEnv dropped a safe variable: %v", env)
	}
}

// verifyFixture builds a two-commit bare repository under tmp and serves it
// over dumb HTTP under the Server's Git path, mirroring the ordinary claim
// fetch channel.
type verifyFixture struct {
	srv    *httptest.Server
	client *Client
	base   string
	head   string

	mu       sync.Mutex
	claims   int
	receipts []p.PlatformVerifyReceipt
	leases   []string
	claimAck func() (int, any)
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := gitexec.Command(t.Context(), args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newVerifyFixture prepares the candidate repository (base commit with a
// file, head commit editing it) and the fake Server: platform-verify/claim
// returns claimAck's answer, platform-verify/receipt records the receipt and
// the lease header, and the Git path serves the bare repository over dumb
// HTTP.
func newVerifyFixture(t *testing.T, issue string) (*verifyFixture, p.PlatformVerifyRequest) {
	t.Helper()
	ctx := t.Context()
	tmp := t.TempDir()
	gitDir := filepath.Join(tmp, "api", "v1", "exec", p.ExecGitPath)
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	runGit(t, gitDir, "init", "-q", "--bare", "--template=", "--object-format=sha1", ".")
	blobPath := filepath.Join(tmp, "file.txt")
	if err := os.WriteFile(blobPath, []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	blob := runGit(t, gitDir, "hash-object", "-w", blobPath)
	commitEnv := []string{"-c", "user.name=test", "-c", "user.email=test@example.invalid"}
	mktree := gitexec.Command(ctx, "mktree")
	mktree.Dir = gitDir
	mktree.Stdin = strings.NewReader("100644 blob " + blob + "\tfile.txt\n")
	treeOut, err := mktree.Output()
	if err != nil {
		t.Fatalf("git mktree: %v\n%s", err, treeOut)
	}
	tree := strings.TrimSpace(string(treeOut))
	commit := func(msg string) string {
		return runGit(t, gitDir, append(append(commitEnv, "commit-tree", "-m", msg), tree)...)
	}
	baseOID, headOID := commit("base"), commit("head")
	if baseOID == headOID {
		t.Fatalf("distinct commits required, both %s", baseOID)
	}
	runGit(t, gitDir, "update-server-info")

	f := &verifyFixture{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/"+p.PlatformVerifyClaimPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("X-ClickVibe-Claim") != "" {
			http.Error(w, "unexpected authentication", http.StatusUnauthorized)
			return
		}
		var poll p.PlatformVerifyClaimPoll
		if err := json.NewDecoder(r.Body).Decode(&poll); err != nil {
			http.Error(w, "bad poll", http.StatusBadRequest)
			return
		}
		if err := poll.Validate(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.claims++
		if f.claimAck != nil {
			code, body := f.claimAck()
			w.WriteHeader(code)
			if body != nil {
				_ = json.NewEncoder(w).Encode(body)
			}
			return
		}
	})
	mux.HandleFunc("/api/v1/exec/"+p.PlatformVerifyReceiptPath, func(w http.ResponseWriter, r *http.Request) {
		lease := r.Header.Get(p.PlatformVerifyLeaseHeader)
		if lease == "" {
			http.Error(w, "missing verification lease", http.StatusUnauthorized)
			return
		}
		var receipt p.PlatformVerifyReceipt
		if err := json.NewDecoder(r.Body).Decode(&receipt); err != nil {
			http.Error(w, "bad receipt", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.receipts = append(f.receipts, receipt)
		f.leases = append(f.leases, lease)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(p.PlatformVerifyReceiptAck{Outcome: p.PlatformVerifyReceiptAccepted, Status: validVerifyStatus(t, receiptBindingRequest(receipt))})
	})
	mux.Handle("/api/v1/exec/", http.FileServer(http.Dir(tmp)))
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	f.client = NewClient(f.srv.URL, "test", "", filepath.Join(tmp, "runtime"))
	f.base, f.head = baseOID, headOID

	session := p.RunSession("origin-claim")
	ref, err := p.ProgressRef(issue)
	if err != nil {
		t.Fatalf("progress ref: %v", err)
	}
	req := p.PlatformVerifyRequest{
		RequestID: "verify1",
		Binding: p.PlatformVerifyBinding{
			Project:         "proj",
			Issue:           issue,
			OriginSession:   session,
			Head:            headOID,
			Base:            baseOID,
			Digest:          "digest-1",
			ProgressRef:     ref,
			ProgressVersion: baseOID,
		},
		Target:   p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH},
		Scope:    "missing macOS acceptance for #805",
		Commands: []p.PlatformVerifyCommand{{Name: "show-head", Argv: []string{"git", "rev-parse", "HEAD"}}},
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("request validate: %v", err)
	}
	return f, req
}

func (f *verifyFixture) claimResponse(t *testing.T, req p.PlatformVerifyRequest, attempt int) any {
	t.Helper()
	until := time.Now().Add(time.Minute).UTC()
	return p.PlatformVerifyClaim{
		Request: req, Attempt: attempt,
		Lease: "lease0001", LeaseUntil: until,
	}
}

func validVerifyStatus(t *testing.T, req p.PlatformVerifyRequest) p.PlatformVerifyStatus {
	t.Helper()
	return p.PlatformVerifyStatus{Request: req, State: p.PlatformVerifyPending, Deadline: time.Now().Add(time.Minute).UTC(), Applicable: true}
}

// receiptBindingRequest rebuilds the request-backed status shell the ack
// validator needs from the recorded receipt's own binding facts.
func receiptBindingRequest(r p.PlatformVerifyReceipt) p.PlatformVerifyRequest {
	return p.PlatformVerifyRequest{RequestID: r.RequestID, Binding: r.Binding, Target: p.PlatformTarget{HostOS: r.Actual.HostOS}, Scope: r.Scope, Commands: commandsOf(r)}
}

func commandsOf(r p.PlatformVerifyReceipt) []p.PlatformVerifyCommand {
	out := make([]p.PlatformVerifyCommand, 0, len(r.Commands))
	for _, c := range r.Commands {
		out = append(out, p.PlatformVerifyCommand{Name: c.Name, Argv: c.Argv})
	}
	return out
}

func TestPlatformVerifyClaimPoll(t *testing.T) {
	f, req := newVerifyFixture(t, "issue-1")
	claim := f.claimResponse(t, req, 1)
	f.mu.Lock()
	f.claimAck = func() (int, any) {
		if f.claims == 1 {
			return http.StatusNoContent, nil
		}
		return http.StatusOK, claim
	}
	f.mu.Unlock()

	got, err := f.client.claimPlatformVerify(t.Context())
	if err != nil || got != nil {
		t.Fatalf("first poll: got %v, %v; want no claim", got, err)
	}
	got, err = f.client.claimPlatformVerify(t.Context())
	if err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if got == nil || got.Attempt != 1 || got.Lease != "lease0001" || got.Request.RequestID != req.RequestID {
		t.Fatalf("second poll claim mismatch: %+v", got)
	}
}

// TestPlatformVerifyEndToEnd runs a whole attempt: claim, exact-head fetch
// through the Git channel, command execution on the checkout, receipt post
// with the lease.
func TestPlatformVerifyEndToEnd(t *testing.T) {
	f, req := newVerifyFixture(t, "issue-1")
	f.mu.Lock()
	f.claimAck = func() (int, any) { return http.StatusOK, f.claimResponse(t, req, 1) }
	f.mu.Unlock()

	cfg := Config{Runtime: filepath.Join(t.TempDir(), "runtime")}
	got, err := f.client.runPlatformVerify(t.Context(), cfg, mustClaim(t, f, req))
	if err != nil {
		t.Fatalf("runPlatformVerify: %v", err)
	}
	if got != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("receipt ack: %s", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.receipts) != 1 || len(f.leases) != 1 || f.leases[0] != "lease0001" {
		t.Fatalf("receipt postings: %d receipts, leases %v", len(f.receipts), f.leases)
	}
	r := f.receipts[0]
	if err := r.ValidateFor(req, 1); err != nil {
		t.Fatalf("receipt does not answer the request: %v", err)
	}
	if r.Outcome != p.PlatformVerifyPassed || len(r.Commands) != 1 ||
		r.Commands[0].Outcome != p.PlatformVerifyPassed || r.Commands[0].ExitCode == nil || *r.Commands[0].ExitCode != 0 {
		t.Fatalf("receipt outcome: %+v", r)
	}
	if r.Actual.HostOS != runtime.GOOS || r.Actual.HostArch != runtime.GOARCH {
		t.Fatalf("receipt actual platform: %+v", r.Actual)
	}
	if r.Entry != p.PlatformVerifyEntry || r.Binding != req.Binding || r.Attempt != 1 {
		t.Fatalf("receipt binding/entry/attempt: %+v", r)
	}
	// The attempt workspace is cleaned up after the attempt.
	entries, err := os.ReadDir(filepath.Join(cfg.Runtime, verifyDirName))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read attempt root: %v", err)
	}
	if err == nil && len(entries) != 0 {
		t.Fatalf("attempt workspace leftovers: %v", entries)
	}
}

// TestPlatformVerifyFetchFailurePostsUntested proves a missing or wrong
// candidate ends the attempt explicitly: the receipt marks every command
// untested with the bounded cause instead of failing or waiting silently.
func TestPlatformVerifyFetchFailurePostsUntested(t *testing.T) {
	f, req := newVerifyFixture(t, "issue-2")
	// A head the remote does not have: the fetch must fail closed.
	req.Binding.Head = strings.Repeat("ab", 20)
	req.Binding.ProgressVersion = req.Binding.Base
	if err := req.Validate(); err != nil {
		t.Fatalf("mutated request invalid: %v", err)
	}
	f.mu.Lock()
	f.claimAck = func() (int, any) { return http.StatusOK, f.claimResponse(t, req, 1) }
	f.mu.Unlock()

	cfg := Config{Runtime: filepath.Join(t.TempDir(), "runtime")}
	got, err := f.client.runPlatformVerify(t.Context(), cfg, mustClaim(t, f, req))
	if err != nil {
		t.Fatalf("runPlatformVerify: %v", err)
	}
	if got != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("receipt ack: %s", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.receipts[0]
	if r.Outcome != p.PlatformVerifyUntested {
		t.Fatalf("outcome: %s, want untested", r.Outcome)
	}
	for _, c := range r.Commands {
		if c.Outcome != p.PlatformVerifyUntested || c.Cause == "" || !c.StartedAt.IsZero() || c.ExitCode != nil {
			t.Fatalf("command result not explicitly untested: %+v", c)
		}
	}
	if !strings.Contains(r.Cause, "candidate fetch failed") {
		t.Fatalf("receipt cause: %q", r.Cause)
	}
}

// TestPlatformVerifyFailingCommandRecordsFacts proves a failing acceptance
// command reaches the original Team with its real exit code and a bounded,
// redacted cause — the evidence a Lead needs to judge the remaining gap.
func TestPlatformVerifyFailingCommandRecordsFacts(t *testing.T) {
	f, req := newVerifyFixture(t, "issue-3")
	req.Commands = []p.PlatformVerifyCommand{
		{Name: "show-head", Argv: []string{"git", "rev-parse", "HEAD"}},
		{Name: "must-fail", Argv: []string{"git", "rev-parse", "HEAD~999999"}},
	}
	f.mu.Lock()
	f.claimAck = func() (int, any) { return http.StatusOK, f.claimResponse(t, req, 1) }
	f.mu.Unlock()

	cfg := Config{Runtime: filepath.Join(t.TempDir(), "runtime")}
	if _, err := f.client.runPlatformVerify(t.Context(), cfg, mustClaim(t, f, req)); err != nil {
		t.Fatalf("runPlatformVerify: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.receipts[0]
	if err := r.ValidateFor(req, 1); err != nil {
		t.Fatalf("receipt does not answer the request: %v", err)
	}
	if r.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("outcome: %s, want failed", r.Outcome)
	}
	if r.Commands[0].Outcome != p.PlatformVerifyPassed {
		t.Fatalf("first command: %+v", r.Commands[0])
	}
	bad := r.Commands[1]
	if bad.Outcome != p.PlatformVerifyFailed || bad.ExitCode == nil || *bad.ExitCode == 0 || bad.Cause == "" {
		t.Fatalf("failing command result: %+v", bad)
	}
	if strings.Contains(r.Cause, f.srv.URL) {
		t.Fatalf("receipt cause carries the server URL: %q", r.Cause)
	}
}

// TestPlatformVerifyClaimPollOlderServer proves a 404 from an older Server
// classifies as a permanent server failure, the signal the poll loop uses to
// disable itself without touching ordinary claiming.
func TestPlatformVerifyClaimPollOlderServer(t *testing.T) {
	tmp := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	client := NewClient(srv.URL, "test", "", filepath.Join(tmp, "runtime"))
	claim, err := client.claimPlatformVerify(t.Context())
	if claim != nil {
		t.Fatalf("unexpected claim %+v", claim)
	}
	var sf *serverFailure
	if !errors.As(err, &sf) || sf.status != http.StatusNotFound {
		t.Fatalf("error: %v, want serverFailure 404", err)
	}
}

// mustClaim drives the claim poll until the fixture hands out its claim.
func mustClaim(t *testing.T, f *verifyFixture, req p.PlatformVerifyRequest) *p.PlatformVerifyClaim {
	t.Helper()
	claim, err := f.client.claimPlatformVerify(t.Context())
	if err != nil || claim == nil {
		t.Fatalf("claim poll: %v, %+v", err, claim)
	}
	if claim.Request.RequestID != req.RequestID {
		t.Fatalf("claim for another request: %+v", claim)
	}
	return claim
}
