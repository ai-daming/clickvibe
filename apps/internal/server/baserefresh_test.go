package server

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// baseRefreshRaceHost models the GitHub host's shared remote-tracking ref:
// a refresh writes the ref and then resolves it. Without the repository
// boundary a second refresh can overwrite the ref between the first
// request's write and resolve, handing the first caller another request's
// baseline.
type baseRefreshRaceHost struct {
	*fixture
	mu            sync.Mutex
	calls         int
	active        int
	maxActive     int
	ref           string
	base1, base2  string
	firstEntered  chan struct{}
	secondEntered chan struct{}
	releaseFirst  chan struct{}
}

func (h *baseRefreshRaceHost) Base(ctx context.Context) (string, error) {
	h.mu.Lock()
	h.calls++
	n := h.calls
	h.active++
	if h.active > h.maxActive {
		h.maxActive = h.active
	}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.active--
		h.mu.Unlock()
	}()

	switch n {
	case 1:
		h.mu.Lock()
		h.ref = h.base1
		h.mu.Unlock()
		close(h.firstEntered)
		select {
		case <-h.releaseFirst:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	case 2:
		close(h.secondEntered)
		h.mu.Lock()
		h.ref = h.base2
		h.mu.Unlock()
	default:
		h.mu.Lock()
		h.ref = h.base2
		h.mu.Unlock()
	}
	h.mu.Lock()
	sha := h.ref
	h.mu.Unlock()
	return sha, nil
}

func TestConcurrentBaseRefreshKeepsEachBaseline(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &baseRefreshRaceHost{
		fixture:       f,
		base1:         seed.base,
		base2:         seed.head,
		firstEntered:  make(chan struct{}),
		secondEntered: make(chan struct{}),
		releaseFirst:  make(chan struct{}),
	}
	s.hosts[pr.Name] = h
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	type result struct {
		sha string
		err error
	}
	firstDone := make(chan result, 1)
	go func() {
		sha, err := s.projectBase(ctx, pr)
		firstDone <- result{sha, err}
	}()
	select {
	case <-h.firstEntered:
	case <-ctx.Done():
		t.Fatal("first refresh never reached the host")
	}
	secondDone := make(chan result, 1)
	go func() {
		sha, err := s.projectBase(ctx, pr)
		secondDone <- result{sha, err}
	}()
	overlapped := false
	select {
	case <-h.secondEntered:
		overlapped = true
	case <-time.After(100 * time.Millisecond):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(h.releaseFirst)
	first := <-firstDone
	second := <-secondDone
	if overlapped {
		t.Fatal("a concurrent baseline refresh entered the shared repository while another held it")
	}
	if first.err != nil || second.err != nil {
		t.Fatalf("refreshes failed: %v %v", first.err, second.err)
	}
	if first.sha != h.base1 || second.sha != h.base2 {
		t.Fatalf("refreshes crossed baselines: first=%s want=%s, second=%s want=%s", first.sha, h.base1, second.sha, h.base2)
	}
	h.mu.Lock()
	maxActive := h.maxActive
	h.mu.Unlock()
	if maxActive != 1 {
		t.Fatalf("repository refresh overlapped %d times", maxActive)
	}
}

// baseRefreshBlockingHost lets one direct projectBase call hold the
// repository boundary while a claim-bound base call waits on it. Every
// host Base invocation is counted so a stale waiter cannot refresh.
type baseRefreshBlockingHost struct {
	*fixture
	mu        sync.Mutex
	calls     int
	blockCall int
	entered   chan struct{}
	release   chan struct{}
}

func (h *baseRefreshBlockingHost) Base(ctx context.Context) (string, error) {
	h.mu.Lock()
	h.calls++
	n := h.calls
	h.mu.Unlock()
	if n == h.blockCall {
		close(h.entered)
		select {
		case <-h.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return h.fixture.Base(ctx)
}

func (h *baseRefreshBlockingHost) baseCalls() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

func TestBaseRefreshRechecksClaimAfterWaiting(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"revoke", "expire"} {
		t.Run(mode, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			j, err := s.Claim(ctx)
			if err != nil || j.Claim == "" {
				t.Fatalf("claim: %+v %v", j, err)
			}
			h := &baseRefreshBlockingHost{
				fixture:   f,
				blockCall: 1,
				entered:   make(chan struct{}),
				release:   make(chan struct{}),
			}
			s.hosts[pr.Name] = h
			// A direct projectBase holds the repository refresh lock without
			// the project lock, so the claim-bound base call below reaches
			// the repository wait.
			holderDone := make(chan error, 1)
			go func() {
				_, err := s.projectBase(ctx, pr)
				holderDone <- err
			}()
			select {
			case <-h.entered:
			case <-ctx.Done():
				t.Fatal("holder never entered Base")
			}

			real := s.now
			var mu sync.Mutex
			clockCalls := 0
			parked := make(chan struct{})
			s.now = func() time.Time {
				mu.Lock()
				clockCalls++
				n := clockCalls
				mu.Unlock()
				if n == 2 {
					close(parked)
				}
				return real()
			}
			waiterDone := make(chan error, 1)
			go func() {
				_, err := s.base(ctx, j.Claim)
				waiterDone <- err
			}()
			select {
			case <-parked:
			case <-ctx.Done():
				t.Fatal("waiter never passed the pre-wait lease checks")
			}
			switch mode {
			case "revoke":
				s.leases.Lock()
				delete(s.active, j.Claim)
				s.leases.Unlock()
			case "expire":
				mu.Lock()
				s.now = func() time.Time { return real().Add(ttl + time.Second) }
				mu.Unlock()
			}
			close(h.release)
			if err := <-holderDone; err != nil {
				t.Fatalf("holder refresh: %v", err)
			}
			err = <-waiterDone
			if !errors.Is(err, ErrStale) {
				t.Fatalf("stale waiter got %v, want ErrStale", err)
			}
			if mode == "expire" {
				if !errors.Is(err, errLeaseExpired) {
					t.Fatalf("expired waiter lost the expiry distinction: %v", err)
				}
			} else if errors.Is(err, errLeaseExpired) {
				t.Fatalf("revoked waiter looked expired: %v", err)
			}
			if got := h.baseCalls(); got != 1 {
				t.Fatalf("stale waiter executed a refresh: Base calls = %d, want 1", got)
			}
		})
	}
}

// baseRefreshScriptedHost returns scripted base outcomes in order.
type baseRefreshScriptedHost struct {
	*fixture
	mu    sync.Mutex
	steps []struct {
		sha string
		err error
	}
	calls int
}

func (h *baseRefreshScriptedHost) Base(ctx context.Context) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	if len(h.steps) == 0 {
		return "", errors.New("no scripted base")
	}
	step := h.steps[0]
	if len(h.steps) > 1 {
		h.steps = h.steps[1:]
	}
	return step.sha, step.err
}

func TestBaseRefreshFailureSemantics(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	refreshErr := waitErr("github fetch base: fatal: unable to access remote")
	resolveErr := errors.New("github resolve base: empty base revision")
	h := &baseRefreshScriptedHost{fixture: f}
	h.steps = []struct {
		sha string
		err error
	}{
		{err: refreshErr},
		{err: resolveErr},
	}
	s.hosts[pr.Name] = h

	sha, err := s.projectBase(ctx, pr)
	if sha != "" || !errors.Is(err, refreshErr) || !p.IsTransient(err) || errors.Is(err, ErrStale) {
		t.Fatalf("refresh failure = %q, %v; want original transient refresh error", sha, err)
	}
	sha, err = s.projectBase(ctx, pr)
	if sha != "" || !errors.Is(err, resolveErr) || p.IsTransient(err) || errors.Is(err, ErrStale) {
		t.Fatalf("resolve failure = %q, %v; want distinct resolve error", sha, err)
	}

	// A resolved SHA that is not a commit is rejected by the immutable
	// object check outside the refresh boundary; no old SHA is returned.
	tree := gitTest(t, pr.Path, "rev-parse", seed.base+"^{tree}")
	h.steps = []struct {
		sha string
		err error
	}{{sha: tree}}
	sha, err = s.projectBase(ctx, pr)
	if err == nil || sha != "" || errors.Is(err, ErrStale) {
		t.Fatalf("non-commit base = %q, %v; want object verification failure", sha, err)
	}

	// A later successful refresh still returns the advanced target.
	advanced := gitTest(t, pr.Path, "commit-tree", tree, "-p", seed.base, "-m", "advanced base")
	h.steps = []struct {
		sha string
		err error
	}{{sha: advanced}}
	sha, err = s.projectBase(ctx, pr)
	if err != nil || sha != advanced {
		t.Fatalf("later refresh = %q, %v; want %s", sha, err, advanced)
	}
}

func TestMaintenanceSkipsWhileRepositoryRefreshHeld(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	branchName, head := deliverMerged(t, s, f)

	rl := s.repoLock(pr)
	rl.Lock()
	s.maintainGitRound(ctx)
	rl.Unlock()

	rep := gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 1 {
		t.Fatalf("busy repository round not counted as a skip: %+v", rep)
	}
	out, err := git(ctx, pr.Path, nil, "for-each-ref", "refs/heads/"+branchName)
	if err != nil || out == "" {
		t.Fatalf("delivered branch was touched while a refresh held the repository: %q %v", out, err)
	}
	if tip := gitTest(t, pr.Path, "rev-parse", "refs/heads/"+branchName); tip != head {
		t.Fatalf("branch tip moved while refresh held the repository: %s", tip)
	}

	s.maintainGitRound(ctx)
	rep = gitReport(t, root, "demo")
	if rep.ConsecutiveFailures != 0 {
		t.Fatalf("maintenance did not recover after the refresh released the repository: %+v", rep)
	}
	out, err = git(ctx, pr.Path, nil, "for-each-ref", "refs/heads/"+branchName)
	if err != nil || out != "" {
		t.Fatalf("delivered branch kept after refresh released the repository: %q %v", out, err)
	}
}

func TestBaseRefreshParkedCandidateOnAdvancedBase(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	advanced := advance(t, f, pr, "base-advance.txt", "moved")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatalf("advanced base was not revalidated before publication: %+v", f)
	}
	slot := laneOf(t, pr, j.Issue.ID)
	if slot == nil || slot.Stage != laneWait || slot.Base != r.Review.Base || slot.Head != r.Head {
		t.Fatalf("advanced base did not park the candidate for re-verification: %+v", slot)
	}
	// Rebuild the lane from the persisted decision: its provenance keeps the
	// reviewed baseline while the current target is the advanced commit.
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "queue" || d.Lane == nil || d.Lane.Base != r.Review.Base {
		t.Fatalf("parked lane lost its reviewed baseline: %+v", d)
	}
	if advanced == r.Review.Base {
		t.Fatal("test setup did not advance the base")
	}
}
