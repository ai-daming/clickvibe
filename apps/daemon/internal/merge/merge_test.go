package merge

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

type fakeRemote struct {
	mu sync.Mutex

	pr      PullRequest
	getErr  error
	getCall int

	mergeErr error
	merged   bool
	merges   atomic.Int32

	onMerge func(n int, head string)
}

func (f *fakeRemote) GetPR(ctx context.Context, repo config.Repo, number int) (PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCall++
	if f.getErr != nil {
		return PullRequest{}, f.getErr
	}
	return f.pr, nil
}

func (f *fakeRemote) MergePR(ctx context.Context, repo config.Repo, number int, expectedHead string) error {
	f.merges.Add(1)
	f.mu.Lock()
	if f.mergeErr != nil {
		f.mu.Unlock()
		return f.mergeErr
	}
	f.merged = true
	// Like the real host, a completed merge is observable by the next read:
	// the guard's post-PUT readback must observe it through GetPR.
	f.pr.State = "merged"
	f.mu.Unlock()
	if f.onMerge != nil {
		f.onMerge(number, expectedHead)
	}
	return nil
}

func (f *fakeRemote) getCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getCall
}

func openPR() PullRequest {
	return PullRequest{
		Number:      7,
		URL:         "https://github.com/acme/widgets/pull/7",
		State:       "open",
		HeadSHA:     "abc123",
		BaseSHA:     baseSHA,
		BaseBranch:  "main",
		HeadBranch:  "clickvibe/issue-42",
		ChecksGreen: true,
	}
}

var testRepo = config.Repo{Repo: "acme/widgets", BaseBranch: "main"}

const (
	reviewedHead = "abc123"
	baseSHA      = "def456"
)

// noopFetch reports the frozen base as still current: no drift.
func noopFetch(_ context.Context) (string, error) { return baseSHA, nil }

func noopBegin() error { return nil }

func TestMergeSuccess(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	g := New(fr)

	beginCalled := false
	pr, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, func() error {
		beginCalled = true
		return nil
	})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if !beginCalled {
		t.Fatal("begin was not called")
	}
	if pr.State != "merged" {
		t.Fatalf("state = %q, want merged", pr.State)
	}
	if !fr.merged {
		t.Fatal("remote merge was not invoked")
	}
}

func TestMergePassesExpectedHead(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	var gotHead string
	fr.onMerge = func(n int, head string) { gotHead = head }
	g := New(fr)

	if _, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if gotHead != reviewedHead {
		t.Fatalf("expectedHead = %q, want %q", gotHead, reviewedHead)
	}
}

func TestMergeStaleReview(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, "old-sha", baseSHA, noopFetch, noopBegin)
	if !errors.Is(err, ErrStaleReview) {
		t.Fatalf("err = %v, want ErrStaleReview", err)
	}
	if fr.merged {
		t.Fatal("merged despite stale review")
	}
}

func TestMergeConflict(t *testing.T) {
	pr := openPR()
	pr.Conflicting = true
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if fr.merged {
		t.Fatal("merged despite conflict")
	}
}

func TestMergeChecksPending(t *testing.T) {
	pr := openPR()
	pr.ChecksPending = true
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, func() error {
		t.Fatal("the pre-write hook ran during CI polling")
		return nil
	})
	if !errors.Is(err, ErrChecksPending) {
		t.Fatalf("err = %v, want ErrChecksPending", err)
	}
}

func TestMergeChecksFailed(t *testing.T) {
	pr := openPR()
	pr.ChecksGreen = false
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin)
	if !errors.Is(err, ErrChecksFailed) {
		t.Fatalf("err = %v, want ErrChecksFailed", err)
	}
}

func TestMergeBaseBranchStale(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	g := New(fr)

	beginCalled := false
	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA,
		func(_ context.Context) (string, error) { return "moved-on", nil },
		func() error { beginCalled = true; return nil })
	var stale *BaseBranchStaleError
	if !errors.As(err, &stale) {
		t.Fatalf("err = %v, want *BaseBranchStaleError", err)
	}
	if stale.CurrentSHA != "moved-on" || stale.ReviewedSHA != baseSHA {
		t.Fatalf("stale = %+v, want current moved-on reviewed %s", stale, baseSHA)
	}
	if beginCalled || fr.merged {
		t.Fatal("no intent or merge may happen while the base is stale")
	}
}

// Drift must outrank the other open-PR gates so a simultaneously drifted
// merge is routed to the Lead's baseline sync (base_branch_stale) instead of
// a plain re-review.
func TestDriftWinsOverOtherOpenPRGates(t *testing.T) {
	for _, test := range []struct {
		name   string
		update func(*PullRequest)
	}{
		{"stale head", func(pr *PullRequest) { pr.HeadSHA = "other-head" }},
		{"conflict", func(pr *PullRequest) { pr.Conflicting = true }},
		{"checks pending", func(pr *PullRequest) { pr.ChecksPending = true }},
		{"checks failed", func(pr *PullRequest) { pr.ChecksGreen = false }},
	} {
		t.Run(test.name, func(t *testing.T) {
			pr := openPR()
			test.update(&pr)
			fr := &fakeRemote{pr: pr}
			g := New(fr)

			_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA,
				func(_ context.Context) (string, error) { return "moved-on", nil }, noopBegin)
			var stale *BaseBranchStaleError
			if !errors.As(err, &stale) {
				t.Fatalf("err = %v, want drift to take priority", err)
			}
			if fr.merged {
				t.Fatal("merged despite drift")
			}
		})
	}
}

// Drift is reported even when the PR snapshot's own base SHA would also
// disagree with the fetched head: the authoritative fetch decides first.
func TestDriftWinsOverBaseSHAEvidence(t *testing.T) {
	pr := openPR()
	pr.BaseSHA = "stale-evidence"
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA,
		func(_ context.Context) (string, error) { return "moved-on", nil }, noopBegin)
	var stale *BaseBranchStaleError
	if !errors.As(err, &stale) {
		t.Fatalf("err = %v, want drift before evidence mismatch", err)
	}
}

func TestMergeFetchBaseErrorIsNotDrift(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	g := New(fr)

	beginCalled := false
	fetchErr := errors.New("network unreachable")
	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA,
		func(_ context.Context) (string, error) { return "", fetchErr },
		func() error { beginCalled = true; return nil })
	if !errors.Is(err, ErrFetchBase) {
		t.Fatalf("err = %v, want ErrFetchBase", err)
	}
	if !errors.Is(err, fetchErr) {
		t.Fatalf("err = %v, want it to wrap the fetch cause", err)
	}
	var stale *BaseBranchStaleError
	if errors.As(err, &stale) {
		t.Fatal("a failed fetch must never surface as drift")
	}
	if beginCalled || fr.merged {
		t.Fatal("no intent or merge may happen when the base cannot be fetched")
	}
}

// The PR's BaseSHA is corroborating evidence: with the authoritative fetch
// confirming the reviewed base, a disagreeing snapshot must fail closed.
func TestMergeBaseSHAEvidenceMismatchFailsClosed(t *testing.T) {
	pr := openPR()
	pr.BaseSHA = "stale-evidence"
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	beginCalled := false
	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch,
		func() error { beginCalled = true; return nil })
	if !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("err = %v, want ErrUnknownOutcome on evidence mismatch", err)
	}
	var stale *BaseBranchStaleError
	if errors.As(err, &stale) {
		t.Fatal("a matching fetched base must not be reported as drift")
	}
	if beginCalled || fr.merged {
		t.Fatal("no intent or merge may happen on inconsistent evidence")
	}
}

// An empty PR BaseSHA carries no evidence either way and must not fail.
func TestMergeEmptyBaseSHASkipsEvidenceCheck(t *testing.T) {
	pr := openPR()
	pr.BaseSHA = ""
	fr := &fakeRemote{pr: pr}
	if _, err := New(fr).Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin); err != nil {
		t.Fatalf("Merge: %v", err)
	}
}

// A merge advances the base by definition, so an already-merged PR with the
// exact reviewed head is a definitive success without re-verifying the base.
func TestMergeAlreadyMergedMatchingIdentity(t *testing.T) {
	pr := openPR()
	pr.State = "merged"
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	got, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA,
		func(_ context.Context) (string, error) {
			t.Error("fetchBase should not run for an already merged PR")
			return "moved-on", nil
		}, func() error {
			t.Error("begin should not be called for an already merged PR")
			return nil
		})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if got.State != "merged" {
		t.Fatalf("state = %q, want merged", got.State)
	}
	if fr.merged {
		t.Fatal("remote merge should not be invoked for already-merged PR")
	}
	if got := fr.getCalls(); got != 1 {
		t.Fatalf("GetPR calls = %d, want 1 (the legacy already-merged identity is definitive without a readback)", got)
	}
}

func TestMergeAlreadyMergedMismatchedIdentity(t *testing.T) {
	pr := openPR()
	pr.State = "merged"
	pr.HeadSHA = "other-sha"
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin)
	if !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("err = %v, want ErrUnknownOutcome", err)
	}
}

func TestMergeClosedPRIsUnknownOutcome(t *testing.T) {
	pr := openPR()
	pr.State = "closed"
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin)
	if !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("err = %v, want ErrUnknownOutcome", err)
	}
}

// Only open PRs get the drift route: a closed PR is reconcile territory even
// if the base advanced meanwhile.
func TestClosedPRStateGateBeforeDrift(t *testing.T) {
	pr := openPR()
	pr.State = "closed"
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA,
		func(_ context.Context) (string, error) { return "moved-on", nil }, noopBegin)
	if !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("err = %v, want ErrUnknownOutcome for a closed PR", err)
	}
}

func TestMergeErrorIsUnknownOutcomeAndNoRetry(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	fr.mergeErr = errors.New("gh: connection reset")
	g := New(fr)

	fetches := 0
	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA,
		func(_ context.Context) (string, error) { fetches++; return baseSHA, nil }, noopBegin)
	if !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("err = %v, want ErrUnknownOutcome", err)
	}
	if fr.getCalls() != 1 || fetches != 1 || fr.merges.Load() != 1 {
		t.Fatalf("calls: get=%d fetch=%d merge=%d, want one of each", fr.getCalls(), fetches, fr.merges.Load())
	}
}

// An acknowledged PUT is not proof: the guard must read the PR back and
// return the fresh snapshot it observed, not its pre-merge local copy.
func TestMergeReturnsFreshReadbackSnapshot(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	fr.onMerge = func(_ int, _ string) {
		fr.mu.Lock()
		defer fr.mu.Unlock()
		fr.pr.Body = "evidence produced by the merge itself"
	}
	g := New(fr)

	got, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if got.Number != 7 || got.State != "merged" || got.HeadSHA != reviewedHead || got.BaseBranch != "main" {
		t.Fatalf("readback snapshot = %+v, want the observed merged evidence", got)
	}
	if got.Body != "evidence produced by the merge itself" {
		t.Fatalf("returned snapshot is the stale pre-merge copy: %+v", got)
	}
	if got := fr.getCalls(); got != 2 {
		t.Fatalf("GetPR calls = %d, want the locked pre-merge read plus the readback", got)
	}
	if fr.merges.Load() != 1 {
		t.Fatalf("merge PUTs = %d, want exactly one", fr.merges.Load())
	}
}

// The readback must prove merged state, the exact number, the reviewed HEAD
// and the configured base: any absent or mismatched evidence is an
// indeterminate outcome for reconciliation, never a success.
func TestMergeReadbackEvidenceMismatchIsUnknown(t *testing.T) {
	for _, test := range []struct {
		name   string
		update func(*PullRequest)
	}{
		{"absent snapshot", func(pr *PullRequest) { *pr = PullRequest{} }},
		{"still open", func(pr *PullRequest) { pr.State = "open" }},
		{"closed without merge", func(pr *PullRequest) { pr.State = "closed" }},
		{"different number", func(pr *PullRequest) { pr.Number = 8 }},
		{"head moved past the reviewed sha", func(pr *PullRequest) { pr.HeadSHA = "moved" }},
		{"retargeted to another base", func(pr *PullRequest) { pr.BaseBranch = "release" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			fr := &fakeRemote{pr: openPR()}
			fr.onMerge = func(_ int, _ string) {
				fr.mu.Lock()
				defer fr.mu.Unlock()
				// The host acknowledged the PUT and now reports merged; the
				// readback must still observe the rest of the required evidence.
				test.update(&fr.pr)
			}
			g := New(fr)

			beginCalled := false
			_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch,
				func() error { beginCalled = true; return nil })
			if !errors.Is(err, ErrUnknownOutcome) {
				t.Fatalf("err = %v, want ErrUnknownOutcome for %s", err, test.name)
			}
			if !beginCalled || fr.merges.Load() != 1 || fr.getCalls() != 2 {
				t.Fatalf("calls: begin=%v put=%d get=%d, want acknowledged intent with one PUT and one readback",
					beginCalled, fr.merges.Load(), fr.getCalls())
			}
		})
	}
}

// A failed readback is unavailable evidence, not a confirmed merge: the
// unknown outcome must wrap the underlying cause and no further writes may
// follow.
func TestMergeReadbackFailureWrapsCause(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	readErr := errors.New("gh: read timeout after credential [REDACTED]")
	fr.onMerge = func(_ int, _ string) {
		fr.mu.Lock()
		defer fr.mu.Unlock()
		fr.getErr = readErr
	}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin)
	if !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("err = %v, want ErrUnknownOutcome", err)
	}
	if !errors.Is(err, readErr) {
		t.Fatalf("err = %v, want it to wrap the readback cause", err)
	}
	if fr.merges.Load() != 1 || fr.getCalls() != 2 {
		t.Fatalf("calls: put=%d get=%d, want one acknowledged PUT and one failed readback with no retry",
			fr.merges.Load(), fr.getCalls())
	}
}

func TestMergeBeginErrorAborts(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	g := New(fr)

	beginErr := errors.New("db locked")
	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, func() error { return beginErr })
	if !errors.Is(err, beginErr) {
		t.Fatalf("err = %v, want beginErr", err)
	}
	if fr.merged {
		t.Fatal("merged despite begin failure")
	}
}

func TestGuardPersistsIntentBeforeMerge(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	var order []string
	fr.onMerge = func(n int, head string) { order = append(order, "merge") }
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, func() error {
		order = append(order, "begin")
		return nil
	})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if len(order) != 2 || order[0] != "begin" || order[1] != "merge" {
		t.Fatalf("order = %v, want [begin merge]", order)
	}
}

// The base verification must happen after begin is deferred but before any
// write: with drift, begin must never run.
func TestFetchBaseRunsBeforeBegin(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	var order []string
	fr.onMerge = func(n int, head string) { order = append(order, "merge") }
	g := New(fr)

	fetchErr := errors.New("fetch failed")
	_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA,
		func(_ context.Context) (string, error) {
			order = append(order, "fetch")
			return "", fetchErr
		}, func() error {
			order = append(order, "begin")
			return nil
		})
	if !errors.Is(err, ErrFetchBase) {
		t.Fatalf("err = %v, want ErrFetchBase", err)
	}
	if len(order) != 1 || order[0] != "fetch" {
		t.Fatalf("order = %v, want fetch only (before begin and merge)", order)
	}
}

func TestMergeRequiresReviewedBaseAndFetch(t *testing.T) {
	for _, test := range []struct {
		name             string
		reviewedSHA      string
		reviewedBaseSHA  string
		fetchBase        func(context.Context) (string, error)
		begin            func() error
		wantValidInputOK bool
	}{
		{"empty reviewed sha", "", baseSHA, noopFetch, noopBegin, false},
		{"empty reviewed base sha", reviewedHead, "", noopFetch, noopBegin, false},
		{"nil fetch callback", reviewedHead, baseSHA, nil, noopBegin, false},
		{"valid inputs", reviewedHead, baseSHA, noopFetch, noopBegin, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fr := &fakeRemote{pr: openPR()}
			_, err := New(fr).Merge(context.Background(), testRepo, 7, test.reviewedSHA, test.reviewedBaseSHA, test.fetchBase, test.begin)
			if test.wantValidInputOK {
				if err != nil {
					t.Fatalf("Merge: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected rejection of invalid inputs")
			}
			if fr.getCalls() != 0 {
				t.Fatalf("GetPR called %d times, want 0 before input validation", fr.getCalls())
			}
		})
	}
}

func TestSameRepoBaseSerializes(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	var active, maxActive int
	var mu sync.Mutex
	fr.onMerge = func(n int, head string) {
		mu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		active--
		mu.Unlock()
	}
	g := New(fr)

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin); err != nil {
				t.Errorf("Merge: %v", err)
			}
		}()
	}
	wg.Wait()

	if maxActive != 1 {
		t.Fatalf("max concurrent merges on same repo/base = %d, want 1", maxActive)
	}
}

type remoteFuncs struct {
	get   func(context.Context, config.Repo, int) (PullRequest, error)
	merge func(context.Context, config.Repo, int, string) error
}

func (r remoteFuncs) GetPR(ctx context.Context, repo config.Repo, number int) (PullRequest, error) {
	return r.get(ctx, repo, number)
}

func (r remoteFuncs) MergePR(ctx context.Context, repo config.Repo, number int, head string) error {
	return r.merge(ctx, repo, number, head)
}

// testRepoKey keys the fake merge state by normalized repo and base branch,
// mirroring the guard's lock granularity.
func testRepoKey(repo config.Repo) string {
	return repoKey(repo) + "/" + strings.TrimSpace(repo.BaseBranch)
}

func TestDifferentReposAndBasesProceedConcurrently(t *testing.T) {
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var merged sync.Map
	g := New(remoteFuncs{
		get: func(_ context.Context, repo config.Repo, n int) (PullRequest, error) {
			pr := openPR()
			pr.BaseBranch = repo.BaseBranch
			if _, done := merged.Load(testRepoKey(repo)); done {
				pr.State = "merged"
			}
			return pr, nil
		},
		merge: func(ctx context.Context, repo config.Repo, n int, _ string) error {
			started <- struct{}{}
			select {
			case <-release:
				merged.Store(testRepoKey(repo), struct{}{})
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})

	repos := []config.Repo{
		testRepo,
		{Repo: "acme/other", BaseBranch: "main"},
		{Repo: "ACME/widgets", BaseBranch: "develop"},
	}
	results := make(chan error, len(repos))
	for _, repo := range repos {
		go func() {
			_, err := g.Merge(ctx, repo, 7, reviewedHead, baseSHA, noopFetch, noopBegin)
			results <- err
		}()
	}
	for i := range repos {
		select {
		case <-started:
		case err := <-results:
			t.Fatalf("merge %d exited before all entered: %v", i, err)
		case <-ctx.Done():
			t.Fatalf("merge %d did not start", i)
		}
	}
	close(release)
	for range repos {
		if err := <-results; err != nil {
			t.Fatalf("parallel merge failed: %v", err)
		}
	}
}

func TestWrongBaseAndNumberNeverWrite(t *testing.T) {
	for _, test := range []struct {
		name   string
		update func(*PullRequest)
		want   error
	}{
		{"wrong base", func(pr *PullRequest) { pr.BaseBranch = "develop" }, ErrWrongBase},
		{"wrong base already merged", func(pr *PullRequest) {
			pr.BaseBranch = "develop"
			pr.State = "merged"
		}, ErrWrongBase},
		{"wrong PR number", func(pr *PullRequest) { pr.Number++ }, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			pr := openPR()
			test.update(&pr)
			fr := &fakeRemote{pr: pr}
			_, err := New(fr).Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, func() error {
				t.Error("begin called for a different target")
				return nil
			})
			if err == nil || (test.want != nil && !errors.Is(err, test.want)) {
				t.Fatalf("err = %v, expected target mismatch", err)
			}
			if fr.merged {
				t.Fatal("remote merge should not be invoked")
			}
			if got := fr.getCalls(); got != 1 {
				t.Fatalf("GetPR calls = %d, want the single locked pre-write read", got)
			}
		})
	}
}

func TestRepoKeyNormalization(t *testing.T) {
	a := repoKey(config.Repo{Repo: "Acme/Widgets"})
	b := repoKey(config.Repo{Repo: "acme/widgets", BaseBranch: "main"})
	if a != b {
		t.Fatalf("repoKey mismatch: %q vs %q", a, b)
	}
}

func TestWaitingCancelledByContext(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	started := make(chan struct{})
	release := make(chan struct{})
	fr.onMerge = func(_ int, _ string) {
		close(started)
		<-release
	}
	g := New(fr)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin)
	}()
	defer func() {
		close(release)
		<-done
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first merge did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := g.Merge(ctx, testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded while waiting", err)
	}
}

func TestLockReleasedAfterError(t *testing.T) {
	pr := openPR()
	pr.Conflicting = true
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	if _, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin); !errors.Is(err, ErrConflict) {
		t.Fatalf("first merge err = %v", err)
	}
	// The lock must have been released; a subsequent attempt must not hang.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := g.Merge(ctx, testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin); !errors.Is(err, ErrConflict) {
		t.Fatalf("second merge err = %v, want ErrConflict (lock was released)", err)
	}
}

// The strict base check must run inside the (repo, base) lock: while one
// Merge is inside fetchBase, a second Merge on the same repo and base may not
// even observe the remote — it has to wait for the lock first.
func TestBaseVerificationRunsUnderLock(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	g := New(fr)

	inFetch := make(chan struct{})
	releaseFetch := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA,
			func(_ context.Context) (string, error) {
				close(inFetch)
				<-releaseFetch
				return baseSHA, nil
			}, noopBegin)
		firstDone <- err
	}()
	<-inFetch

	secondDone := make(chan error, 1)
	go func() {
		_, err := g.Merge(context.Background(), testRepo, 7, reviewedHead, baseSHA, noopFetch, noopBegin)
		secondDone <- err
	}()

	// The second merge must stay parked on the lock: no GetPR, no fetch, no
	// completion while the first one is verifying the base.
	select {
	case err := <-secondDone:
		t.Fatalf("second merge finished while the first held the lock inside fetchBase: %v", err)
	case <-time.After(75 * time.Millisecond):
	}
	if got := fr.getCalls(); got != 1 {
		t.Fatalf("GetPR calls while first merge verifies base = %d, want 1 (second must wait for the lock)", got)
	}

	close(releaseFetch)
	if err := <-firstDone; err != nil {
		t.Fatalf("first merge: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second merge: %v", err)
	}
}
