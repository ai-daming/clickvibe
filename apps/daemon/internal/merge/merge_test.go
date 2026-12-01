package merge

import (
	"context"
	"errors"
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
	if f.onMerge != nil {
		f.onMerge(number, expectedHead)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mergeErr != nil {
		return f.mergeErr
	}
	f.merged = true
	return nil
}

func openPR() PullRequest {
	return PullRequest{
		Number:      7,
		URL:         "https://github.com/acme/widgets/pull/7",
		State:       "open",
		HeadSHA:     "abc123",
		BaseSHA:     "def456",
		BaseBranch:  "main",
		HeadBranch:  "clickvibe/issue-42",
		ChecksGreen: true,
	}
}

var testRepo = config.Repo{Repo: "acme/widgets", BaseBranch: "main"}

func noopBegin() error { return nil }

func TestMergeSuccess(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	g := New(fr)

	beginCalled := false
	pr, err := g.Merge(context.Background(), testRepo, 7, "abc123", func() error {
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

	if _, err := g.Merge(context.Background(), testRepo, 7, "abc123", noopBegin); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if gotHead != "abc123" {
		t.Fatalf("expectedHead = %q, want abc123", gotHead)
	}
}

func TestMergeStaleReview(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, "old-sha", noopBegin)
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

	_, err := g.Merge(context.Background(), testRepo, 7, "abc123", noopBegin)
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

	_, err := g.Merge(context.Background(), testRepo, 7, "abc123", noopBegin)
	if !errors.Is(err, ErrChecksPending) {
		t.Fatalf("err = %v, want ErrChecksPending", err)
	}
}

func TestMergeChecksFailed(t *testing.T) {
	pr := openPR()
	pr.ChecksGreen = false
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, "abc123", noopBegin)
	if !errors.Is(err, ErrChecksFailed) {
		t.Fatalf("err = %v, want ErrChecksFailed", err)
	}
}

func TestMergeAlreadyMergedMatchingIdentity(t *testing.T) {
	pr := openPR()
	pr.State = "merged"
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	got, err := g.Merge(context.Background(), testRepo, 7, "abc123", func() error {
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
}

func TestMergeAlreadyMergedMismatchedIdentity(t *testing.T) {
	pr := openPR()
	pr.State = "merged"
	pr.HeadSHA = "other-sha"
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, "abc123", noopBegin)
	if !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("err = %v, want ErrUnknownOutcome", err)
	}
}

func TestMergeClosedPRIsUnknownOutcome(t *testing.T) {
	pr := openPR()
	pr.State = "closed"
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, "abc123", noopBegin)
	if !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("err = %v, want ErrUnknownOutcome", err)
	}
}

func TestMergeErrorIsUnknownOutcomeAndNoRetry(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	fr.mergeErr = errors.New("gh: connection reset")
	g := New(fr)

	_, err := g.Merge(context.Background(), testRepo, 7, "abc123", noopBegin)
	if !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("err = %v, want ErrUnknownOutcome", err)
	}
	if fr.getCall != 1 || fr.merges.Load() != 1 {
		t.Fatalf("calls: get=%d merge=%d, want one of each", fr.getCall, fr.merges.Load())
	}
}

func TestMergeBeginErrorAborts(t *testing.T) {
	fr := &fakeRemote{pr: openPR()}
	g := New(fr)

	beginErr := errors.New("db locked")
	_, err := g.Merge(context.Background(), testRepo, 7, "abc123", func() error { return beginErr })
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

	_, err := g.Merge(context.Background(), testRepo, 7, "abc123", func() error {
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
			if _, err := g.Merge(context.Background(), testRepo, 7, "abc123", noopBegin); err != nil {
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
	g := New(remoteFuncs{
		get: func(_ context.Context, repo config.Repo, _ int) (PullRequest, error) {
			pr := openPR()
			pr.BaseBranch = repo.BaseBranch
			return pr, nil
		},
		merge: func(ctx context.Context, _ config.Repo, _ int, _ string) error {
			started <- struct{}{}
			select {
			case <-release:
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
			_, err := g.Merge(ctx, repo, 7, "abc123", noopBegin)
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
			_, err := New(fr).Merge(context.Background(), testRepo, 7, "abc123", func() error {
				t.Error("begin called for a different target")
				return nil
			})
			if err == nil || (test.want != nil && !errors.Is(err, test.want)) {
				t.Fatalf("err = %v, expected target mismatch", err)
			}
			if fr.merged {
				t.Fatal("remote merge should not be invoked")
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
		_, _ = g.Merge(context.Background(), testRepo, 7, "abc123", noopBegin)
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
	if _, err := g.Merge(ctx, testRepo, 7, "abc123", noopBegin); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded while waiting", err)
	}
}

func TestLockReleasedAfterError(t *testing.T) {
	pr := openPR()
	pr.Conflicting = true
	fr := &fakeRemote{pr: pr}
	g := New(fr)

	if _, err := g.Merge(context.Background(), testRepo, 7, "abc123", noopBegin); !errors.Is(err, ErrConflict) {
		t.Fatalf("first merge err = %v", err)
	}
	// The lock must have been released; a subsequent attempt must not hang.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := g.Merge(ctx, testRepo, 7, "abc123", noopBegin); !errors.Is(err, ErrConflict) {
		t.Fatalf("second merge err = %v, want ErrConflict (lock was released)", err)
	}
}
