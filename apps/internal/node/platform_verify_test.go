package node

// Platform-verify runner-side tests (#828): the idle claim poll, the exact
// head fetch through a lease-scoped Smart HTTP Git channel that mirrors the
// Server's upload-pack contract (every want line must name the pinned
// candidate head), isolated command execution and the receipt posting, plus
// the failure paths (fetch failure, failing command, closed lease window,
// revoked runner, credential-free command environment).

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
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
	_, env, _ := verifyTestEnv(t, t.TempDir())
	joined := strings.Join(env, "\n")
	for _, leak := range []string{"CV_SERVER_TOKEN", "CLICKVIBE_ADMIN_PASSWORD", "MY_SERVICE_TOKEN", "AWS_SECRET_ACCESS_KEY", "DB_PASSWORD"} {
		if strings.Contains(joined, leak) {
			t.Fatalf("verify attempt environment leaked %s: %v", leak, env)
		}
	}
	if strings.Contains(joined, "SAFE_VARIABLE=kept") {
		t.Fatalf("an unlisted host variable entered the verify attempt environment: %v", env)
	}
}

// verifyTestEnv builds the attempt-scoped managed scratch and environment a
// direct runVerifyCommand call runs under, exactly the way
// executePlatformVerify composes it for a real attempt.
func verifyTestEnv(t testing.TB, work string) (string, []string, []string) {
	t.Helper()
	scratch, err := os.MkdirTemp("", "cv-verify-test-")
	if err != nil {
		t.Fatalf("attempt scratch: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(scratch) })
	env, toolPath, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		t.Fatalf("verify attempt environment: %v", err)
	}
	return scratch, env, toolPath
}

// verifyFixture builds a two-commit bare repository under tmp and serves it
// over the Server's Git path as a lease-scoped Smart HTTP upload-pack
// channel, mirroring the Server's contract: Bearer authentication, the
// verification lease header, and want lines limited to the pinned candidate
// head of the served request.
type verifyFixture struct {
	t       testing.TB
	srv     *httptest.Server
	client  *Client
	bare    string
	base    string
	headOID string

	mu       sync.Mutex
	claims   int
	receipts []p.PlatformVerifyReceipt
	leases   []string
	// postAttempts keeps every receipt body the Runner posted, including
	// ones the Server-side contract refused, so failure tests can inspect
	// the built receipt directly.
	postAttempts []p.PlatformVerifyReceipt
	claimAck     func() (int, any)
	// reqHead is the pinned candidate head of the served request; every
	// upload-pack want line must name it.
	reqHead string
	// wants records each fetch request's want lines; protocols records the
	// Git-Protocol header values seen, so tests can prove the fetch never
	// opens a want-less version-2 negotiation the channel would reject.
	wants     [][]string
	protocols []string
	// problems collects contract violations the Git handler rejected.
	problems []string
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := gitexec.Command(t.Context(), args...)
	cmd.Dir = dir
	// Stdout only: on a managed host the shim /usr/bin/git can emit xcrun
	// cache warnings on stderr even when it succeeds, which must never
	// corrupt a consumed SHA or path. Failures keep the stderr in the cause.
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("git %v: %v\nstdout: %s\nstderr: %s", args, err, out, exitErr.Stderr)
		}
		t.Fatalf("git %v: %v\nstdout: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newVerifyFixture prepares the candidate repository (base commit with a
// file, head commit editing it) and the fake Server: platform-verify/claim
// returns claimAck's answer, platform-verify/receipt records the receipt and
// the lease header, and the Git path serves the bare repository through a
// lease-scoped upload-pack channel.
func newVerifyFixture(t *testing.T, issue string) (*verifyFixture, p.PlatformVerifyRequest) {
	t.Helper()
	return newVerifyFixtureFiles(t, issue, nil)
}

// newVerifyFixtureFiles is newVerifyFixture with extra files added to the
// candidate head commit, so tests can exercise real checkenv declarations
// (for example .node-version) and checkout-local files on the exact fetched
// candidate.
func newVerifyFixtureFiles(t *testing.T, issue string, extra map[string]string) (*verifyFixture, p.PlatformVerifyRequest) {
	t.Helper()
	ctx := t.Context()
	tmp := t.TempDir()
	bare := filepath.Join(tmp, "bare.git")
	runGit(t, tmp, "init", "-q", "--bare", "--template=", "--object-format=sha1", bare)
	blobPath := filepath.Join(tmp, "file.txt")
	if err := os.WriteFile(blobPath, []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	blob := runGit(t, bare, "hash-object", "-w", blobPath)
	commitEnv := []string{"-c", "user.name=test", "-c", "user.email=test@example.invalid"}
	makeTree := func(entries map[string]string) string {
		t.Helper()
		lines := []string{"100644 blob " + blob + "\tfile.txt\n"}
		names := make([]string, 0, len(entries))
		for name := range entries {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			f, err := os.CreateTemp(tmp, "extra-*")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(entries[name]); err != nil {
				f.Close()
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			oid := runGit(t, bare, "hash-object", "-w", f.Name())
			_ = os.Remove(f.Name())
			lines = append(lines, "100644 blob "+oid+"\t"+name+"\n")
		}
		mktree := gitexec.Command(ctx, "mktree")
		mktree.Dir = bare
		mktree.Stdin = strings.NewReader(strings.Join(lines, ""))
		treeOut, err := mktree.Output()
		if err != nil {
			t.Fatalf("git mktree: %v\n%s", err, treeOut)
		}
		return strings.TrimSpace(string(treeOut))
	}
	baseTree := makeTree(nil)
	headTree := baseTree
	if len(extra) > 0 {
		headTree = makeTree(extra)
	}
	commit := func(msg, tree string) string {
		return runGit(t, bare, append(append(commitEnv, "commit-tree", "-m", msg), tree)...)
	}
	baseOID, headOID := commit("base", baseTree), commit("head", headTree)
	if baseOID == headOID {
		t.Fatalf("distinct commits required, both %s", baseOID)
	}
	// A real project repository carries refs; the smart advertisement of an
	// empty repository would answer nothing.
	runGit(t, bare, "update-ref", "refs/heads/candidate", headOID)

	f := &verifyFixture{t: t, bare: bare, headOID: headOID, reqHead: headOID}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/"+p.PlatformVerifyClaimPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("X-ClickVibe-Claim") != "" {
			http.Error(w, "unexpected authentication", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-ClickVibe-Runner-ID") == "" {
			http.Error(w, "runner identity required", http.StatusBadRequest)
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
		w.WriteHeader(http.StatusNoContent)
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
		f.postAttempts = append(f.postAttempts, receipt)
		f.receipts = append(f.receipts, receipt)
		f.leases = append(f.leases, lease)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(p.PlatformVerifyReceiptAck{Outcome: p.PlatformVerifyReceiptAccepted, Status: validVerifyStatus(t, receiptBindingRequest(receipt))})
	})
	mux.HandleFunc("/api/v1/exec/"+p.ExecGitPath, f.serveVerifyGit)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	f.client = NewClient(f.srv.URL, "test", "", filepath.Join(tmp, "runtime"))
	f.client.runnerID = "runner-a"
	f.client.runnerName = "Runner A"
	f.base = baseOID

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

// parseVerifyWants mirrors the Server's lease-scoped upload-pack want scan:
// one stateless request body's want lines, with malformed pkt-lines making
// the whole request unparseable.
func parseVerifyWants(body []byte) ([]string, bool) {
	var wants []string
	for i := 0; i+4 <= len(body); {
		n := 0
		for _, c := range body[i : i+4] {
			switch {
			case c >= '0' && c <= '9':
				n = n*16 + int(c-'0')
			case c >= 'a' && c <= 'f':
				n = n*16 + int(c-'a') + 10
			default:
				return nil, false
			}
		}
		if n == 0 {
			break // flush-pkt: the wants are complete
		}
		if n < 4 || i+n > len(body) {
			return nil, false
		}
		line := bytes.TrimRight(body[i+4:i+n], "\n")
		if fields := strings.Fields(string(line)); len(fields) > 0 && fields[0] == "want" {
			if len(fields) < 2 {
				return nil, false
			}
			wants = append(wants, fields[1])
		}
		i += n
	}
	return wants, true
}

// serveVerifyGit is the fixture's lease-scoped Git Smart HTTP channel. It
// answers the advertisement and the fetch of the bare repository exactly
// like the Server: read-only upload-pack under the verification lease, and
// every want line must name the served request's pinned candidate head.
func (f *verifyFixture) serveVerifyGit(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test" {
		http.Error(w, "unexpected authentication", http.StatusUnauthorized)
		return
	}
	if lease := r.Header.Get(p.PlatformVerifyLeaseHeader); lease == "" {
		http.Error(w, "verification lease is not active", http.StatusForbidden)
		return
	}
	advertise := strings.HasSuffix(r.URL.Path, "/info/refs")
	if (advertise && r.Method != http.MethodGet) || (!advertise && r.Method != http.MethodPost) {
		http.Error(w, "Git method not allowed", http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	if v := r.Header.Get("Git-Protocol"); v != "" {
		f.protocols = append(f.protocols, v)
	}
	f.mu.Unlock()
	reply := &gitHTTPFixture{w: w, prefix: "001e# service=git-upload-pack\n0000"}
	var input io.Reader
	if advertise {
		if r.URL.Query().Get("service") != "git-upload-pack" {
			http.Error(w, "only git-upload-pack is available", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
	} else {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "Git request read failed", http.StatusBadRequest)
			return
		}
		wants, ok := parseVerifyWants(body)
		f.mu.Lock()
		f.wants = append(f.wants, wants)
		head := f.reqHead
		f.mu.Unlock()
		if !ok || len(wants) == 0 {
			f.note("upload-pack request without parseable wants")
			http.Error(w, "verification fetch must want the pinned candidate", http.StatusForbidden)
			return
		}
		for _, want := range wants {
			if want != head {
				f.note("upload-pack want outside the pinned candidate: " + want)
				http.Error(w, "verification fetch is limited to the pinned candidate head", http.StatusForbidden)
				return
			}
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		reply.prefix = ""
		input = bytes.NewReader(body)
	}
	f.mu.Lock()
	bare := f.bare
	f.mu.Unlock()
	args := []string{"-c", "uploadpack.allowAnySHA1InWant=true", "upload-pack", "--stateless-rpc"}
	if advertise {
		args = append(args, "--advertise-refs")
	}
	cmd := gitexec.Command(r.Context(), append(args, "--", bare)...)
	cmd.Stdin, cmd.Stdout = input, reply
	if v := r.Header.Get("Git-Protocol"); v == "version=2" || v == "version=1" {
		cmd.Env = append(cmd.Env, "GIT_PROTOCOL="+v)
	}
	var diag bytes.Buffer
	cmd.Stderr = &diag
	if err := cmd.Run(); err != nil {
		phase := "fetch"
		if advertise {
			phase = "advertise"
		}
		f.note(phase + " upload-pack failed: err=" + err.Error() + " diag=" + diag.String() + " bare=" + bare)
	}
}

// gitHTTPFixture prepends the smart-HTTP service header to the first write.
type gitHTTPFixture struct {
	w      http.ResponseWriter
	prefix string
}

func (g *gitHTTPFixture) Write(data []byte) (int, error) {
	if g.prefix != "" {
		if _, err := io.WriteString(g.w, g.prefix); err != nil {
			return 0, err
		}
		g.prefix = ""
	}
	return g.w.Write(data)
}

func (f *verifyFixture) note(problem string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.problems = append(f.problems, problem)
}

// claimResponse builds the fixture's claim answer and repins the served
// candidate head. The caller already holds f.mu (the claim handler) or is
// the only goroutine touching the fixture.
func (f *verifyFixture) claimResponse(t *testing.T, req p.PlatformVerifyRequest, attempt int) any {
	t.Helper()
	f.reqHead = req.Binding.Head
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

// TestPlatformVerifyClaimRevokedStopsPolling proves a 409 on the
// platform-verify channel classifies as a genuine revocation, the signal the
// poll loop uses to stop beside the ordinary claim loop.
func TestPlatformVerifyClaimRevokedStopsPolling(t *testing.T) {
	f, _ := newVerifyFixture(t, "issue-1")
	f.mu.Lock()
	f.claimAck = func() (int, any) { return http.StatusConflict, nil }
	f.mu.Unlock()
	_, err := f.client.claimPlatformVerify(t.Context())
	if !errors.Is(err, ErrRevoked) {
		t.Fatalf("claim poll error: %v, want ErrRevoked", err)
	}
}

// TestPlatformVerifyEndToEnd runs a whole attempt against the lease-scoped
// Smart HTTP channel: claim, single-want exact-head fetch, command execution
// on the checkout, receipt post with the lease, workspace cleanup.
func TestPlatformVerifyEndToEnd(t *testing.T) {
	t.Helper()
	useTeamSandboxStandin(t)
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
	// The fetch wanted exactly the pinned head — never the base, never a
	// want-less version-2 negotiation round the channel would reject.
	if len(f.wants) != 1 || len(f.wants[0]) != 1 || f.wants[0][0] != req.Binding.Head {
		t.Fatalf("upload-pack wants: %v, want exactly [%s]", f.wants, req.Binding.Head)
	}
	for _, proto := range f.protocols {
		if proto == "version=2" {
			t.Fatalf("fetch opened a version-2 negotiation the lease channel rejects: %v", f.protocols)
		}
	}
	if len(f.problems) != 0 {
		t.Fatalf("git channel contract violations: %v", f.problems)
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
	t.Helper()
	useTeamSandboxStandin(t)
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

// TestPlatformVerifyLeaseWindowClosedPostsUntested proves a lease whose
// window no longer admits a command is answered honestly: the command is
// reported unstarted with an explicit gap, never passed or silently failed.
func TestPlatformVerifyLeaseWindowClosedPostsUntested(t *testing.T) {
	f, req := newVerifyFixture(t, "issue-5")
	f.mu.Lock()
	f.claimAck = func() (int, any) {
		f.reqHead = req.Binding.Head
		return http.StatusOK, p.PlatformVerifyClaim{
			Request: req, Attempt: 1,
			Lease: "lease0001", LeaseUntil: time.Now().Add(5 * time.Second).UTC(),
		}
	}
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
	if len(r.Gaps) != 1 || !strings.Contains(r.Gaps[0], "not started on this platform: "+req.Commands[0].Name) {
		t.Fatalf("receipt gaps: %v", r.Gaps)
	}
	for _, c := range r.Commands {
		if c.Outcome != p.PlatformVerifyUntested || c.Cause == "" || !c.StartedAt.IsZero() {
			t.Fatalf("command not honestly untested: %+v", c)
		}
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
