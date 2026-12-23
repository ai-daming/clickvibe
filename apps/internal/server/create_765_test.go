package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host/github"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// requestLabel mirrors the local backend's marker label form.
func requestLabel(requestID string) string {
	sum := sha256.Sum256([]byte(requestID))
	return hex.EncodeToString(sum[:16])
}

// stripReceipt rewrites a completed receipt down to digest-only state, the
// on-disk shape left by a remote create that succeeded but whose receipt
// save never completed.
func stripReceipt(t *testing.T, root, project, id string) {
	t.Helper()
	path := filepath.Join(root, "requests", hash(project, id))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var r requestReceipt
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	r.Issue = p.Issue{}
	if data, err = json.Marshal(r); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// createRemote models the remote side of issue creation the way the real
// hosts behave: a request key is the idempotency marker, the marker is read
// back before any write, a write whose response is lost can still be found
// by a later marker read, and an ambiguous write may land remotely while
// this call can neither confirm nor deny it. laggy models a backend whose
// marker read cannot yet see a landed write (GitHub search indexing), so
// marker scans miss until the lag clears.
type createRemote struct {
	*fixture
	mu            sync.Mutex
	creates       int
	remote        map[string]p.Issue
	blockRequest  string        // when set, only this request parks in Create
	block         chan struct{} // closed to release a parked create
	armed         bool          // next create lands remotely but reports a lost response
	failNext      error         // next create fails definitively without landing
	failPreflight error         // next create fails its read-only preflight before any mutation
	laggy         bool          // when set, the marker scan cannot see landed writes
	githubShape   bool          // Create returns the GitHub body form (payload plus marker block)
	requests      sync.Map      // request key -> goroutine entered Create
}

func newCreateRemote(f *fixture) *createRemote {
	return &createRemote{fixture: f, remote: map[string]p.Issue{}}
}

// List mirrors the real backends for marker reconciliation: the local store
// exposes landed writes synchronously, while a laggy backend hides them.
func (h *createRemote) List(ctx context.Context) ([]p.Issue, error) {
	issues, err := h.fixture.List(ctx)
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.laggy {
		for _, i := range h.remote {
			issues = append(issues, i)
		}
	}
	return issues, err
}

func (h *createRemote) FindCreate(ctx context.Context, request string) (p.Issue, bool, error) {
	issues, err := h.List(ctx)
	if err != nil {
		return p.Issue{}, false, err
	}
	label := "request:" + requestLabel(request)
	for _, i := range issues {
		if h.githubShape {
			if strings.Contains(i.Body, github.RequestMarker(request)) {
				return i, true, nil
			}
		} else if slices.Contains(i.Labels, label) {
			return i, true, nil
		}
	}
	return p.Issue{}, false, nil
}

func (h *createRemote) Create(ctx context.Context, title, body, request string) (p.Issue, error) {
	h.requests.Store(request, true)
	if h.block != nil && request == h.blockRequest {
		select {
		case <-h.block:
		case <-ctx.Done():
			return p.Issue{}, ctx.Err()
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failPreflight != nil {
		e := h.failPreflight
		h.failPreflight = nil
		// A read-only preflight failure: the marker search failed before any
		// mutation was attempted, exactly like a failing gh issue list.
		return p.Issue{}, &p.PreflightError{Err: e}
	}
	if h.failNext != nil {
		e := h.failNext
		h.failNext = nil
		return p.Issue{}, e
	}
	if issue, ok := h.remote[request]; ok {
		return issue, nil
	}
	h.creates++
	stored := body
	if h.githubShape {
		// The GitHub backend persists the trimmed payload plus the request
		// marker block and returns the stored body on every later read.
		stored = strings.TrimSpace(body) + "\n\n" + github.RequestMarker(request)
	}
	// The local backend attaches the request marker as a label; the fake
	// mirrors it for both shapes so marker reconciliation can match.
	issue := p.Issue{ID: request, Title: title, Body: stored, Labels: []string{"request:" + requestLabel(request)}}
	if h.armed {
		h.armed = false
		h.remote[request] = issue
		return p.Issue{}, errors.New("create result lost")
	}
	h.remote[request] = issue
	return issue, nil
}

func (h *createRemote) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.creates
}

func withCreateHost(t *testing.T) (*Server, *createRemote, string) {
	t.Helper()
	return withCreateHostKind(t, "local")
}

func withCreateHostKind(t *testing.T, kind string) (*Server, *createRemote, string) {
	t.Helper()
	d := testRepo(t)
	project := p.Project{Name: "demo", Kind: kind, Path: d, Base: "main"}
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	h := newCreateRemote(f)
	root := t.TempDir()
	s, err := New(root, []p.Project{project}, map[string]p.Host{"demo": h}, true)
	if err != nil {
		t.Fatal(err)
	}
	return s, h, root
}

func requestRefs(t *testing.T, s *Server, project, request string) int {
	t.Helper()
	return s.keyLocks.refs(lockKey{project: project, kind: lockKindRequest, id: request})
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestCreateDistinctRequestsAdvanceIndependently proves the migrated Create
// no longer serializes on the project lock: while request "a" is parked in
// the remote create, request "b" in the same project completes and both
// issues come back distinct.
func TestCreateDistinctRequestsAdvanceIndependently(t *testing.T) {
	t.Parallel()
	s, h, _ := withCreateHost(t)
	ctx := t.Context()
	h.blockRequest = hash("demo", "a")
	h.block = make(chan struct{})

	doneA := make(chan p.Issue, 1)
	errA := make(chan error, 1)
	go func() {
		issue, err := s.Create(ctx, "demo", "title a", "body a", "a")
		doneA <- issue
		errA <- err
	}()
	waitFor(t, "request a to reach the remote create", func() bool {
		_, ok := h.requests.Load(hash("demo", "a"))
		return ok
	})

	issueB, err := s.Create(ctx, "demo", "title b", "body b", "b")
	if err != nil {
		t.Fatalf("request b must advance while a is in flight: %v", err)
	}
	close(h.block)
	issueA := <-doneA
	if err := <-errA; err != nil {
		t.Fatalf("request a: %v", err)
	}
	if issueA.ID == issueB.ID {
		t.Fatalf("distinct requests must create distinct issues: %q", issueA.ID)
	}
	if h.count() != 2 {
		t.Fatalf("remote creates = %d, want 2", h.count())
	}
}

// TestCreateConcurrentSameRequestReusesOneIssue proves same-request
// concurrency: the second caller parks on the request key, and after the
// holder lands the receipt the parked caller reuses it — exactly one
// remote create, both callers see the same issue.
func TestCreateConcurrentSameRequestReusesOneIssue(t *testing.T) {
	t.Parallel()
	s, h, _ := withCreateHost(t)
	ctx := t.Context()
	h.blockRequest = hash("demo", "same")
	h.block = make(chan struct{})

	first := make(chan p.Issue, 1)
	firstErr := make(chan error, 1)
	go func() {
		issue, err := s.Create(ctx, "demo", "title", "body", "same")
		first <- issue
		firstErr <- err
	}()
	waitFor(t, "request same to reach the remote create", func() bool {
		_, ok := h.requests.Load(hash("demo", "same"))
		return ok
	})

	second := make(chan p.Issue, 1)
	secondErr := make(chan error, 1)
	go func() {
		issue, err := s.Create(ctx, "demo", "title", "body", "same")
		second <- issue
		secondErr <- err
	}()
	// The second caller is parked on the same request-key mutex object
	// before the holder releases, so no split mutex can let it through.
	waitFor(t, "second caller to queue on the request key", func() bool {
		return requestRefs(t, s, "demo", "same") == 2
	})

	close(h.block)
	issueA := <-first
	if err := <-firstErr; err != nil {
		t.Fatalf("first caller: %v", err)
	}
	issueB := <-second
	if err := <-secondErr; err != nil {
		t.Fatalf("second caller: %v", err)
	}
	if !reflect.DeepEqual(issueA, issueB) {
		t.Fatalf("same request must reuse one result: %+v vs %+v", issueA, issueB)
	}
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want 1", h.count())
	}
}

// TestCreateSameRequestDifferentPayloadRejected proves the content conflict
// survives the migration: after a request ID has been used, the same ID with
// different content is rejected without touching the remote, and a caller
// queued behind a same-ID holder also sees the rejection, never the write.
func TestCreateSameRequestDifferentPayloadRejected(t *testing.T) {
	t.Parallel()
	s, h, _ := withCreateHost(t)
	ctx := t.Context()
	if _, err := s.Create(ctx, "demo", "title", "body", "dup"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, "demo", "title", "other body", "dup"); err == nil {
		t.Fatal("same ID with different content must be rejected")
	}
	if _, err := s.Create(ctx, "demo", "other title", "body", "dup"); err == nil {
		t.Fatal("same ID with different title must be rejected")
	}
	if h.count() != 1 {
		t.Fatalf("conflicting replays must not create remotely: creates = %d", h.count())
	}
}

// TestCreateReceiptLostThenRecovered proves the digest-only state left by a
// lost receipt save: the exact original payload recovers the existing remote
// issue through the marker read — never a second create — the receipt is
// persisted again, and later replays are answered from the receipt alone.
func TestCreateReceiptLostThenRecovered(t *testing.T) {
	t.Parallel()
	s, h, root := withCreateHost(t)
	ctx := t.Context()

	issue, err := s.Create(ctx, "demo", "title", "body", "lost")
	if err != nil {
		t.Fatal(err)
	}
	stripReceipt(t, root, "demo", "lost")

	recovered, err := s.Create(ctx, "demo", "title", "body", "lost")
	if err != nil {
		t.Fatalf("retry must recover through the remote marker read: %v", err)
	}
	if !reflect.DeepEqual(recovered, issue) {
		t.Fatalf("recovered issue %+v differs from the created one %+v", recovered, issue)
	}
	if h.count() != 1 {
		t.Fatalf("a lost receipt must never double-create: creates = %d", h.count())
	}

	// The persisted receipt now answers replays without the remote.
	receipt, err := s.Create(ctx, "demo", "title", "body", "lost")
	if err != nil || !reflect.DeepEqual(receipt, issue) {
		t.Fatalf("receipt replay: %+v %v", receipt, err)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
}

// TestCreateAmbiguousResultRecoversImmediately proves the unknown-outcome
// contract when the actual result is verifiable: a create that lands
// remotely but reports a lost response is reconciled against the real
// marker before any further write, so the caller gets the landed issue,
// the receipt is persisted, and exactly one remote create happened.
func TestCreateAmbiguousResultRecoversImmediately(t *testing.T) {
	t.Parallel()
	s, h, _ := withCreateHost(t)
	ctx := t.Context()

	h.armed = true
	issue, err := s.Create(ctx, "demo", "title", "body", "amb")
	if err != nil {
		t.Fatalf("a verifiable ambiguous create must recover its real result: %v", err)
	}
	if issue.ID != hash("demo", "amb") {
		t.Fatalf("unexpected issue %+v", issue)
	}
	if h.count() != 1 {
		t.Fatalf("an ambiguous create must not produce a duplicate: creates = %d", h.count())
	}
	// The receipt was persisted with the recovered result.
	again, err := s.Create(ctx, "demo", "title", "body", "amb")
	if err != nil || !reflect.DeepEqual(again, issue) {
		t.Fatalf("receipt replay: %+v %v", again, err)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
}

// TestCreateCancelledWaiterCreatesNothing proves wait cancellation: a caller
// cancelled while parked behind a legacy project-lock holder fails without
// reaching the remote, the holder can still finish, and a later caller of
// the same request key proceeds on the same mutex object — no late write,
// no deadlock.
func TestCreateCancelledWaiterCreatesNothing(t *testing.T) {
	t.Parallel()
	s, h, _ := withCreateHost(t)
	ctx := t.Context()
	legacy := s.pl("demo")
	legacy.Lock()

	waitCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := s.Create(waitCtx, "demo", "title", "body", "late")
		done <- err
	}()
	waitFor(t, "the create caller to queue on the shared gate", func() bool {
		legacy.gate.mu.Lock()
		defer legacy.gate.mu.Unlock()
		return len(legacy.gate.waiters) == 1
	})
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter must fail with context.Canceled: %v", err)
	}
	if h.count() != 0 {
		t.Fatalf("a cancelled waiter must not create: creates = %d", h.count())
	}

	legacy.Unlock()
	issue, err := s.Create(ctx, "demo", "title", "body", "late")
	if err != nil || issue.ID == "" {
		t.Fatalf("late caller after cancellation: %+v %v", issue, err)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
}

// TestCreateReceiptLostDifferentPayloadRejected proves the conflict rule
// survives a lost receipt: once the payload is digest-bound (here stripped
// to digest-only state, the shape of a lost receipt save), a replay of the
// same request ID with a different payload must not adopt or persist the
// mismatching remote issue — it fails explicitly, the original payload's
// replay still recovers the same issue, and the remote never sees a second
// create.
func TestCreateReceiptLostDifferentPayloadRejected(t *testing.T) {
	t.Parallel()
	s, h, root := withCreateHost(t)
	ctx := t.Context()

	if _, err := s.Create(ctx, "demo", "title", "body", "lost"); err != nil {
		t.Fatal(err)
	}
	stripReceipt(t, root, "demo", "lost")

	if _, err := s.Create(ctx, "demo", "different title", "different body", "lost"); err == nil {
		t.Fatal("a different payload under a receipt-lost request ID must be rejected")
	}

	recovered, err := s.Create(ctx, "demo", "title", "body", "lost")
	if err != nil || recovered.ID == "" {
		t.Fatalf("the original payload still recovers the created issue: %+v %v", recovered, err)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
}

// TestCreateReceiptLostWhitespacePayloadRejected pins the discrimination the
// exact-body inference could not make: GitHub stores the trimmed payload, so
// a whitespace-only variant of the original content (here a trailing
// newline) produces the identical remote body. The digest bound to the raw
// payload before the remote mutation still rejects it, while the exact
// original payload recovers the existing issue.
func TestCreateReceiptLostWhitespacePayloadRejected(t *testing.T) {
	t.Parallel()
	s, h, root := withCreateHostKind(t, "github")
	h.githubShape = true
	ctx := t.Context()

	if _, err := s.Create(ctx, "demo", "title", "first\nsecond", "lost"); err != nil {
		t.Fatal(err)
	}
	stripReceipt(t, root, "demo", "lost")

	if _, err := s.Create(ctx, "demo", "title", "first\nsecond\n", "lost"); err == nil {
		t.Fatal("a whitespace-only conflicting replay must be rejected")
	}
	recovered, err := s.Create(ctx, "demo", "title", "first\nsecond", "lost")
	if err != nil || recovered.ID == "" {
		t.Fatalf("the exact original payload still recovers: %+v %v", recovered, err)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
}

// TestCreateUncertainReconcileOnlyUntilMarkerVisible proves the GitHub
// uncertainty contract: after an ambiguous write whose marker is not yet
// visible (search indexing lag), every retry is reconcile-only — repeated
// unknown marker misses fail explicitly with zero second writes — and once
// the marker becomes visible, a later retry recovers the original result
// without ever creating again.
func TestCreateUncertainReconcileOnlyUntilMarkerVisible(t *testing.T) {
	t.Parallel()
	s, h, _ := withCreateHostKind(t, "github")
	h.githubShape = true
	h.laggy = true
	ctx := t.Context()

	h.armed = true
	_, err := s.Create(ctx, "demo", "title", "body", "lag")
	if err == nil || !strings.Contains(err.Error(), "could not be confirmed") {
		t.Fatalf("an unverifiable create must fail with the uncertainty: %v", err)
	}
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want 1", h.count())
	}

	// While the marker stays invisible, retries are reconcile-only.
	for i := 0; i < 3; i++ {
		_, err := s.Create(ctx, "demo", "title", "body", "lag")
		if err == nil || !strings.Contains(err.Error(), "not creating again") {
			t.Fatalf("retry %d must stay reconcile-only: %v", i, err)
		}
		if h.count() != 1 {
			t.Fatalf("an unknown marker miss must never write again: creates = %d", h.count())
		}
	}

	// The lag clears: the same retry recovers the original landed issue.
	h.laggy = false
	issue, err := s.Create(ctx, "demo", "title", "body", "lag")
	if err != nil {
		t.Fatalf("a visible marker must recover the original result: %v", err)
	}
	if issue.ID != hash("demo", "lag") {
		t.Fatalf("unexpected issue %+v", issue)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
}

// TestCreateRetryAfterDefiniteFailureRecovers proves the definite-failure
// path the uncertainty distinction protects: on a backend whose marker miss
// is a fact, a failed create that provably never landed is retried with one
// new create, and no duplicate appears.
func TestCreateRetryAfterDefiniteFailureRecovers(t *testing.T) {
	t.Parallel()
	s, h, _ := withCreateHost(t)
	ctx := t.Context()

	h.failNext = errors.New("create refused")
	if _, err := s.Create(ctx, "demo", "title", "body", "def"); err == nil {
		t.Fatal("a definite create failure must fail the call")
	}
	if h.count() != 0 {
		t.Fatalf("a create that never landed must not count: creates = %d", h.count())
	}

	// The miss is a fact on this backend, so the retry owns the one create.
	issue, err := s.Create(ctx, "demo", "title", "body", "def")
	if err != nil || issue.ID != hash("demo", "def") {
		t.Fatalf("retry after a definite failure must create: %+v %v", issue, err)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
	// The receipt answers later replays without the remote.
	if _, err := s.Create(ctx, "demo", "title", "body", "def"); err != nil {
		t.Fatal(err)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
}

// TestCreatePreflightFailureWritesNothing pins the preflight boundary: when
// the digest cannot even be bound (requests dir unwritable), the create
// fails as a definite preflight failure before any remote mutation.
func TestCreatePreflightFailureWritesNothing(t *testing.T) {
	s, h, root := withCreateHost(t)
	ctx := t.Context()

	requests := filepath.Join(root, "requests")
	if err := os.Chmod(requests, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chmod(requests, 0o700); err != nil {
			t.Fatal(err)
		}
	}()
	if _, err := s.Create(ctx, "demo", "title", "body", "pre"); err == nil {
		t.Fatal("a preflight digest failure must fail the create")
	}
	if h.count() != 0 {
		t.Fatalf("a preflight failure must not reach the remote: creates = %d", h.count())
	}
}

// TestCreateFailedPreflightStaysRetryable is the fake-gh regression for the
// failed/unparsable read-only preflight: a marker search (gh issue list)
// that fails before any mutation used to leave the digest-only state
// permanently reconcile-only, although retrying could never duplicate
// anything. The preflight failure must unbind the digest-only receipt so
// the next call retries the whole create, and the eventual success must
// create exactly one issue that later replays reuse.
func TestCreateFailedPreflightStaysRetryable(t *testing.T) {
	t.Parallel()
	s, h, root := withCreateHostKind(t, "github")
	h.githubShape = true
	ctx := t.Context()
	path := filepath.Join(root, "requests", hash("demo", "pre"))

	// The read-only marker search fails (gh error). No mutation happened.
	h.failPreflight = errors.New("gh: HTTP 503: Service Unavailable")
	_, err := s.Create(ctx, "demo", "title", "body", "pre")
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("a failed preflight must fail the create: %v", err)
	}
	if strings.Contains(err.Error(), "not creating again") {
		t.Fatalf("a preflight failure must not become reconcile-only: %v", err)
	}
	if h.count() != 0 {
		t.Fatalf("a failed preflight must not reach the remote: creates = %d", h.count())
	}
	if data, rerr := os.ReadFile(path); rerr == nil {
		t.Fatalf("the digest-only receipt must be removed after a preflight failure, got %s", data)
	} else if !os.IsNotExist(rerr) {
		t.Fatal(rerr)
	}

	// The search works again: the retry owns the one create.
	issue, err := s.Create(ctx, "demo", "title", "body", "pre")
	if err != nil || issue.ID != hash("demo", "pre") {
		t.Fatalf("retry after a failed preflight must create: %+v %v", issue, err)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
	// The completed receipt answers later replays without the remote.
	if _, err := s.Create(ctx, "demo", "title", "body", "pre"); err != nil {
		t.Fatal(err)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
}

// TestCreateUnparsablePreflightStaysRetryable pins the same regression for
// the unparsable-search form of the preflight failure.
func TestCreateUnparsablePreflightStaysRetryable(t *testing.T) {
	t.Parallel()
	s, h, _ := withCreateHostKind(t, "github")
	h.githubShape = true
	ctx := t.Context()

	h.failPreflight = errors.New("idempotency search returned unparsable output")
	if _, err := s.Create(ctx, "demo", "title", "body", "parse"); err == nil {
		t.Fatal("an unparsable preflight must fail the create")
	}
	if h.count() != 0 {
		t.Fatalf("creates = %d, want 0", h.count())
	}
	h.failPreflight = nil
	if _, err := s.Create(ctx, "demo", "title", "body", "parse"); err != nil {
		t.Fatalf("the retry after an unparsable preflight must create: %v", err)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
}
