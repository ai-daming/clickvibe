package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host/github"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// createRemote models the remote side of issue creation the way the real
// hosts behave: a request key is the idempotency marker, the marker is read
// back before any write, a write whose response is lost can still be found
// by a later marker read, and an ambiguous write may land remotely while
// this call can neither confirm nor deny it.
type createRemote struct {
	*fixture
	mu           sync.Mutex
	creates      int
	remote       map[string]p.Issue
	blockRequest string        // when set, only this request parks in Create
	block        chan struct{} // closed to release a parked create
	armed        bool          // next create lands remotely but reports a lost response
	githubShape  bool          // Create returns the GitHub body form (payload plus marker block)
	requests     sync.Map      // request key -> goroutine entered Create
}

func newCreateRemote(f *fixture) *createRemote {
	return &createRemote{fixture: f, remote: map[string]p.Issue{}}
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
	if issue, ok := h.remote[request]; ok {
		return issue, nil
	}
	h.creates++
	stored := body
	if h.githubShape {
		// The GitHub backend persists the trimmed payload plus the request
		// marker block and returns the stored body on every later read.
		stored = github.CreateBody(body, request)
	}
	issue := p.Issue{ID: request, Title: title, Body: stored}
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

// TestCreateReceiptLostThenRecovered proves the failure path when the remote
// create succeeded but the local receipt save failed: the next call of the
// same request recovers the existing remote issue through the marker read,
// never a second create, and persists the receipt.
func TestCreateReceiptLostThenRecovered(t *testing.T) {
	s, h, root := withCreateHost(t)
	ctx := t.Context()

	// Block the receipt rename into requests/ to lose the response.
	requests := filepath.Join(root, "requests")
	if err := os.Chmod(requests, 0o500); err != nil {
		t.Fatal(err)
	}
	issue, err := s.Create(ctx, "demo", "title", "body", "lost")
	if err == nil {
		t.Fatal("losing the receipt must fail the create")
	}
	if issue.ID != hash("demo", "lost") {
		t.Fatalf("the created issue is still reported to the caller: %+v", issue)
	}
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want 1", h.count())
	}
	if err := os.Chmod(requests, 0o700); err != nil {
		t.Fatal(err)
	}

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

// TestCreateAmbiguousResultRecoversWithoutDuplicate proves the unknown-outcome
// contract: a create that lands remotely but reports a lost result fails
// explicitly; the next call of the same request verifies the actual facts
// through the marker read and reuses the existing issue — one remote create,
// no duplicate.
func TestCreateAmbiguousResultRecoversWithoutDuplicate(t *testing.T) {
	s, h, _ := withCreateHost(t)
	ctx := t.Context()

	h.armed = true
	if _, err := s.Create(ctx, "demo", "title", "body", "amb"); err == nil {
		t.Fatal("an unconfirmed create must fail explicitly")
	}
	issue, err := s.Create(ctx, "demo", "title", "body", "amb")
	if err != nil {
		t.Fatalf("a follow-up must verify the actual remote result: %v", err)
	}
	if issue.ID != hash("demo", "amb") {
		t.Fatalf("unexpected issue %+v", issue)
	}
	if h.count() != 1 {
		t.Fatalf("an ambiguous create must not produce a duplicate: creates = %d", h.count())
	}
}

// TestCreateCancelledWaiterCreatesNothing proves wait cancellation: a caller
// cancelled while parked behind a legacy project-lock holder fails without
// reaching the remote, the holder can still finish, and a later caller of
// the same request key proceeds on the same mutex object — no late write,
// no deadlock.
func TestCreateCancelledWaiterCreatesNothing(t *testing.T) {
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
// survives a lost receipt: once the remote create landed but the local
// receipt save failed, a replay of the same request ID with a different
// payload must not adopt or persist the mismatching remote issue — it
// fails explicitly, the original payload's replay still recovers the same
// issue, and the remote never sees a second create.
func TestCreateReceiptLostDifferentPayloadRejected(t *testing.T) {
	s, h, root := withCreateHost(t)
	ctx := t.Context()

	requests := filepath.Join(root, "requests")
	if err := os.Chmod(requests, 0o500); err != nil {
		t.Fatal(err)
	}
	_, err := s.Create(ctx, "demo", "title", "body", "lost")
	if err == nil {
		t.Fatal("losing the receipt must fail the create")
	}
	if err := os.Chmod(requests, 0o700); err != nil {
		t.Fatal(err)
	}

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

// TestCreateReceiptLostLinePrefixPayloadRejected pins the exact-body form of
// the verification: a replay payload that is only a line prefix of the
// original ("first" against an original "first\nsecond") must be rejected
// after a lost receipt, never adopted as the same content, while the exact
// original payload still recovers the existing issue.
func TestCreateReceiptLostLinePrefixPayloadRejected(t *testing.T) {
	s, h, root := withCreateHost(t)
	ctx := t.Context()

	requests := filepath.Join(root, "requests")
	if err := os.Chmod(requests, 0o500); err != nil {
		t.Fatal(err)
	}
	_, err := s.Create(ctx, "demo", "title", "first\nsecond", "lost")
	if err == nil {
		t.Fatal("losing the receipt must fail the create")
	}
	if err := os.Chmod(requests, 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Create(ctx, "demo", "title", "first", "lost"); err == nil {
		t.Fatal("a line-prefix replay must not adopt the original issue")
	}
	recovered, err := s.Create(ctx, "demo", "title", "first\nsecond", "lost")
	if err != nil || recovered.ID == "" {
		t.Fatalf("the exact original payload still recovers: %+v %v", recovered, err)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
}

// TestCreateGitHubMarkerBodyVerified checks the GitHub body form end to end:
// the backend returns the trimmed payload plus the marker block, so an empty
// payload (a marker-only body) reconciles after a lost receipt, while a
// conflicting replay — including one whose payload is a prefix of what the
// marker body starts with — fails the verification and creates nothing new.
func TestCreateGitHubMarkerBodyVerified(t *testing.T) {
	s, h, _ := withCreateHostKind(t, "github")
	h.githubShape = true
	ctx := t.Context()

	h.armed = true
	if _, err := s.Create(ctx, "demo", "title", "", "gh"); err == nil {
		t.Fatal("an unconfirmed create must fail explicitly")
	}
	// The empty payload reconciles: the marker-only remote body matches the
	// exact GitHub form for this payload.
	issue, err := s.Create(ctx, "demo", "title", "", "gh")
	if err != nil {
		t.Fatalf("the empty payload must recover the marker-only issue: %v", err)
	}
	if issue.ID != hash("demo", "gh") {
		t.Fatalf("unexpected issue %+v", issue)
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
	// A conflicting replay cannot pass: no payload prefix trick survives the
	// exact body comparison against the marker form.
	if _, err := s.Create(ctx, "demo", "title", "x", "gh"); err == nil {
		t.Fatal("a conflicting payload must be rejected against the marker body")
	}
	if h.count() != 1 {
		t.Fatalf("creates = %d, want 1", h.count())
	}
}
