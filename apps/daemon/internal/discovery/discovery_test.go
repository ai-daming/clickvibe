package discovery

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// ---- fakes ----

type fakeSource struct {
	listed   []Issue
	listErr  error
	listFrom time.Time
	issues   map[string]Issue // by issue key
	getErrs  map[string]error
	// call records per canonical key, used to assert which Source methods
	// a scan triggered (base-only vs. dependency-backed reads).
	baseCalls []string
	depsCalls []string
}

func (f *fakeSource) ListIssues(_ context.Context, _ config.Repo, since time.Time) ([]Issue, error) {
	f.listFrom = since
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.listed, nil
}

func (f *fakeSource) get(key string, calls *[]string) (Issue, error) {
	*calls = append(*calls, key)
	if err, ok := f.getErrs[key]; ok {
		return Issue{}, err
	}
	is, ok := f.issues[key]
	if !ok {
		return Issue{}, errors.New("not found: " + key)
	}
	return is, nil
}

func (f *fakeSource) GetIssue(_ context.Context, _ config.Repo, key string) (Issue, error) {
	return f.get(key, &f.baseCalls)
}

func (f *fakeSource) GetIssueWithDependencies(_ context.Context, _ config.Repo, key string) (Issue, error) {
	return f.get(key, &f.depsCalls)
}

type fakeStore struct {
	cursor     store.Cursor
	deferred   []string
	waiting    []store.Task
	tasks      []store.Task
	commitCall int
	lastTasks  []store.Task
	lastDefer  []string
	lastCursor time.Time
	unblocked  []string
	mergedRead func(string) (bool, error)
}

func (f *fakeStore) IsTaskMerged(_ context.Context, key string) (bool, error) {
	if f.mergedRead != nil {
		return f.mergedRead(key)
	}
	return false, nil
}

func (f *fakeStore) GetOrStartCursor(_ context.Context, repo string, now time.Time) (store.Cursor, error) {
	if f.cursor.Repo == "" {
		return store.Cursor{Repo: repo, StartedAt: now, Cursor: now}, nil
	}
	return f.cursor, nil
}

func (f *fakeStore) GetDeferred(_ context.Context, _ string) ([]string, error) {
	return f.deferred, nil
}

func (f *fakeStore) CommitDiscovery(_ context.Context, repo string, cursor time.Time, tasks []store.Task, deferred []string) error {
	f.commitCall++
	f.lastCursor = cursor
	f.lastTasks = tasks
	f.lastDefer = deferred
	f.tasks = append(f.tasks, tasks...)
	f.deferred = deferred
	f.cursor = store.Cursor{Repo: repo, StartedAt: cursor, Cursor: cursor}
	return nil
}

func (f *fakeStore) WaitingTasks(_ context.Context, _ string) ([]store.Task, error) {
	return f.waiting, nil
}

func (f *fakeStore) Unblock(_ context.Context, id string) (bool, error) {
	f.unblocked = append(f.unblocked, id)
	return true, nil
}

func newScanner(src *fakeSource, st *fakeStore, now time.Time) *Scanner {
	return &Scanner{Source: src, Store: st, Now: func() time.Time { return now }}
}

func testRepo() config.Repo {
	return config.Repo{Repo: "ai-daming/clickvibe"}
}

// ---- tests ----

func TestScanSpecOptIn(t *testing.T) {
	now := time.Now().UTC()
	repo := testRepo()
	for _, enabled := range []bool{false, true} {
		repo.RequireSpec = enabled
		source := &fakeSource{listed: []Issue{{Repo: repo.Repo, Number: 1, State: "open", CreatedAt: now, Body: "evidence"},
			{Repo: repo.Repo, Number: 2, State: "open", CreatedAt: now, Labels: []string{"clickvibe:ignore"}}}}
		storage := &fakeStore{}
		if err := newScanner(source, storage, now).Scan(t.Context(), repo); err != nil {
			t.Fatal(err)
		}
		if len(storage.lastTasks) != 1 || (storage.lastTasks[0].SpecInput != nil) != enabled {
			t.Fatalf("pilot=%v got %+v", enabled, storage.lastTasks)
		}
	}
}

func TestScanFirstRunAdmissionAndPRFilter(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	src := &fakeSource{listed: []Issue{
		{Repo: "ai-daming/clickvibe", Number: 1, Title: "feat: a", State: "open", CreatedAt: now.Add(time.Second)},
		{Repo: "ai-daming/clickvibe", Number: 2, Title: "[wip] thing", State: "open", CreatedAt: now.Add(time.Second)},                   // title prefix
		{Repo: "ai-daming/clickvibe", Number: 3, Title: "ok", Labels: []string{"draft"}, State: "open", CreatedAt: now.Add(time.Second)}, // ignore label
		{Repo: "ai-daming/clickvibe", Number: 4, Title: "PR", IsPullRequest: true, State: "open", CreatedAt: now.Add(time.Second)},
		{Repo: "ai-daming/clickvibe", Number: 5, Title: "opt", Labels: []string{"clickvibe:ignore"}, State: "open", CreatedAt: now.Add(time.Second)},
		{Repo: "ai-daming/clickvibe", Number: 6, Title: "old issue", State: "open", CreatedAt: now.Add(-time.Second)},
		{Repo: "elsewhere/clickvibe", Number: 7, Title: "wrong repo", State: "open", CreatedAt: now.Add(time.Second)},
		{Repo: "ai-daming/clickvibe", Number: 8, Title: "closed", State: "closed", CreatedAt: now.Add(time.Second)},
	}}
	st := &fakeStore{}
	if err := newScanner(src, st, now).Scan(context.Background(), testRepo()); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(st.lastTasks) != 1 || st.lastTasks[0].IssueKey != "ai-daming/clickvibe#1" {
		t.Fatalf("unexpected tasks: %+v", st.lastTasks)
	}
	if st.lastTasks[0].State != StateQueued {
		t.Fatalf("state = %s", st.lastTasks[0].State)
	}
	wantDeferred := map[string]bool{"ai-daming/clickvibe#2": true, "ai-daming/clickvibe#3": true, "ai-daming/clickvibe#5": true}
	if len(st.lastDefer) != len(wantDeferred) {
		t.Fatalf("deferred = %v", st.lastDefer)
	}
	for _, k := range st.lastDefer {
		if !wantDeferred[k] {
			t.Fatalf("unexpected deferred %s", k)
		}
	}
	if !st.lastCursor.Equal(now) {
		t.Fatalf("cursor = %v", st.lastCursor)
	}
	if len(st.unblocked) != 0 {
		t.Fatalf("unexpected unblocks: %v", st.unblocked)
	}
}

func TestScanUsesOverlapWindowOnLaterRuns(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-2 * time.Hour)
	st := &fakeStore{cursor: store.Cursor{Repo: "ai-daming/clickvibe", StartedAt: started, Cursor: now.Add(-30 * time.Minute)}}
	src := &fakeSource{}
	if err := newScanner(src, st, now).Scan(context.Background(), testRepo()); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if !src.listFrom.Equal(now.Add(-30 * time.Minute).Add(-OverlapWindow)) {
		t.Fatalf("since = %v", src.listFrom)
	}
}

func TestScanRespectsStartedAtFloor(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	st := &fakeStore{cursor: store.Cursor{Repo: "ai-daming/clickvibe", StartedAt: now.Add(-time.Minute), Cursor: now.Add(-time.Minute)}}
	src := &fakeSource{}
	if err := newScanner(src, st, now).Scan(context.Background(), testRepo()); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if !src.listFrom.Equal(now.Add(-time.Minute)) {
		t.Fatalf("since = %v, want started_at floor", src.listFrom)
	}
}

func TestDeferredReAdmittedAfterOptOutRemoved(t *testing.T) {
	now := time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC)
	key := "ai-daming/clickvibe#7"
	st := &fakeStore{
		cursor:   store.Cursor{Repo: "ai-daming/clickvibe", StartedAt: now.Add(-24 * time.Hour), Cursor: now.Add(-time.Hour)},
		deferred: []string{key},
	}
	// Outside the created overlap window: the list returns nothing; the
	// direct refetch must still re-admit the issue after label removal.
	src := &fakeSource{
		issues: map[string]Issue{
			key: {Repo: "ai-daming/clickvibe", Number: 7, Title: "re-admit me", State: "open", CreatedAt: now.Add(-24 * time.Hour)},
		},
	}
	if err := newScanner(src, st, now).Scan(context.Background(), testRepo()); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(st.lastTasks) != 1 || st.lastTasks[0].IssueKey != key || st.lastTasks[0].State != StateQueued {
		t.Fatalf("tasks = %+v", st.lastTasks)
	}
	if len(st.lastDefer) != 0 {
		t.Fatalf("deferred = %v", st.lastDefer)
	}
}

func TestDeferredKeptWhenRefetchFails(t *testing.T) {
	now := time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC)
	key := "ai-daming/clickvibe#9"
	st := &fakeStore{
		cursor:   store.Cursor{Repo: "ai-daming/clickvibe", StartedAt: now.Add(-time.Hour), Cursor: now.Add(-time.Hour)},
		deferred: []string{key},
	}
	src := &fakeSource{getErrs: map[string]error{key: errors.New("boom")}}
	if err := newScanner(src, st, now).Scan(context.Background(), testRepo()); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(st.lastDefer) != 1 || st.lastDefer[0] != key {
		t.Fatalf("deferred = %v", st.lastDefer)
	}
}

func TestDeferredReAdmissionKeepsNativeDependencies(t *testing.T) {
	now := time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC)
	key := "ai-daming/clickvibe#7"
	dep := "other/service#34"
	st := &fakeStore{
		cursor:   store.Cursor{Repo: "ai-daming/clickvibe", StartedAt: now.Add(-24 * time.Hour), Cursor: now.Add(-time.Hour)},
		deferred: []string{key},
	}
	// Outside the created overlap window: the list returns nothing; the
	// dependency-backed refetch must re-admit the issue without losing its
	// GitHub-native blocked_by edge.
	src := &fakeSource{
		issues: map[string]Issue{
			key: {Repo: "ai-daming/clickvibe", Number: 7, Title: "re-admit me", State: "open", CreatedAt: now.Add(-24 * time.Hour), Dependencies: []string{dep}},
			dep: {Repo: "other/service", Number: 34, State: "open"},
		},
	}
	if err := newScanner(src, st, now).Scan(context.Background(), testRepo()); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(st.lastTasks) != 1 || st.lastTasks[0].IssueKey != key {
		t.Fatalf("tasks = %+v", st.lastTasks)
	}
	if !slices.Contains(st.lastTasks[0].DependsOn, dep) {
		t.Fatalf("native dependency lost: DependsOn = %v", st.lastTasks[0].DependsOn)
	}
	if st.lastTasks[0].State != StateWaitingDeps {
		t.Fatalf("task bypassed the open dependency: state = %s", st.lastTasks[0].State)
	}
	if len(src.depsCalls) != 1 || src.depsCalls[0] != key || len(src.baseCalls) != 1 || src.baseCalls[0] != dep {
		t.Fatalf("source calls: base=%v deps=%v", src.baseCalls, src.depsCalls)
	}
}

func TestDeferredReAdmissionFailsClosedOnIdentityMismatch(t *testing.T) {
	now := time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC)
	key := "ai-daming/clickvibe#7"
	st := &fakeStore{
		cursor:   store.Cursor{Repo: "ai-daming/clickvibe", StartedAt: now.Add(-24 * time.Hour), Cursor: now.Add(-time.Hour)},
		deferred: []string{key},
	}
	src := &fakeSource{issues: map[string]Issue{
		key: {Repo: "ai-daming/clickvibe", Number: 8, State: "open", CreatedAt: now.Add(-time.Hour)},
	}}
	if err := newScanner(src, st, now).Scan(context.Background(), testRepo()); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(st.lastTasks) != 0 || len(st.lastDefer) != 1 || st.lastDefer[0] != key {
		t.Fatalf("mismatched refetch admitted a task: tasks=%v defer=%v", st.lastTasks, st.lastDefer)
	}
}

func TestDepsAllClosedChecksUseBaseIssueOnly(t *testing.T) {
	now := time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC)
	dep := "ai-daming/clickvibe#11"
	st := &fakeStore{
		cursor:  store.Cursor{Repo: "ai-daming/clickvibe", StartedAt: now.Add(-24 * time.Hour), Cursor: now.Add(-time.Hour)},
		waiting: []store.Task{{ID: "w1", IssueKey: "ai-daming/clickvibe#5", Repo: "ai-daming/clickvibe", DependsOn: []string{dep}}},
	}
	src := &fakeSource{issues: map[string]Issue{
		dep: {Repo: "ai-daming/clickvibe", Number: 11, State: "closed"},
	}}
	if err := newScanner(src, st, now).Scan(context.Background(), testRepo()); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(st.unblocked) != 1 || st.unblocked[0] != "w1" {
		t.Fatalf("unblocked = %v", st.unblocked)
	}
	// Upstream closed-state checks must never trigger dependency queries.
	if len(src.depsCalls) != 0 {
		t.Fatalf("unexpected dependency-backed reads: %v", src.depsCalls)
	}
	if len(src.baseCalls) != 1 || src.baseCalls[0] != dep {
		t.Fatalf("base calls = %v", src.baseCalls)
	}
}

func TestDependsOnParsingSameAndCrossRepo(t *testing.T) {
	body := "Do it.\n\nDepends-on: #12\n- Depends-on: other/repo#34, #12\nDepends-on: bad-ref\n"
	got := ParseDependencies("ai-daming/clickvibe", body, []string{"ai-daming/clickvibe#12", "native/repo#99"})
	want := []string{"ai-daming/clickvibe#12", "other/repo#34", "native/repo#99"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("deps = %v want %v", got, want)
	}
}

func TestOpenDependencyGatesToWaiting(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	src := &fakeSource{
		listed: []Issue{
			{Repo: "ai-daming/clickvibe", Number: 10, Title: "child", State: "open",
				Body: "Depends-on: #11", CreatedAt: now.Add(time.Second)},
		},
		issues: map[string]Issue{
			"ai-daming/clickvibe#11": {Repo: "ai-daming/clickvibe", Number: 11, State: "open"},
		},
	}
	st := &fakeStore{}
	if err := newScanner(src, st, now).Scan(context.Background(), testRepo()); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(st.lastTasks) != 1 {
		t.Fatalf("tasks = %+v", st.lastTasks)
	}
	tk := st.lastTasks[0]
	if tk.State != StateWaitingDeps {
		t.Fatalf("state = %s", tk.State)
	}
	if len(tk.DependsOn) != 1 || tk.DependsOn[0] != "ai-daming/clickvibe#11" {
		t.Fatalf("deps = %v", tk.DependsOn)
	}
}

func TestUnknownDependencyFailsClosed(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	dep := "ai-daming/clickvibe#404"
	remoteErr := errors.New("read failed")
	src := &fakeSource{
		listed: []Issue{
			{Repo: "ai-daming/clickvibe", Number: 10, Title: "child", State: "open",
				Body: "Depends-on: #404", CreatedAt: now.Add(time.Second)},
			{Repo: "ai-daming/clickvibe", Number: 12, Title: "unrelated", State: "open", CreatedAt: now.Add(time.Second)},
		},
		getErrs: map[string]error{dep: remoteErr},
	}
	st := &fakeStore{}
	// The local task state reads cleanly (no merge recorded), so the failed
	// GitHub closure fallback must surface even though the local read
	// succeeded.
	err := newScanner(src, st, now).Scan(context.Background(), testRepo())
	if !errors.Is(err, remoteErr) || !strings.Contains(err.Error(), dep) {
		t.Fatalf("scan must report the remote dependency failure with its canonical identity: %v", err)
	}
	if st.commitCall != 1 {
		t.Fatalf("commit calls = %d", st.commitCall)
	}
	states := make(map[int]string)
	for _, tk := range st.lastTasks {
		states[tk.IssueNumber] = tk.State
	}
	if states[10] != StateWaitingDeps {
		t.Fatalf("failed fallback must keep the new task waiting: %+v", st.lastTasks)
	}
	if states[12] != StateQueued {
		t.Fatalf("unrelated discovery must still commit: %+v", st.lastTasks)
	}
	// One cached GitHub read for the shared dependency identity.
	if len(src.baseCalls) != 1 || src.baseCalls[0] != dep {
		t.Fatalf("base calls = %v", src.baseCalls)
	}
}

func TestClosedDependencyAdmitsQueued(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	src := &fakeSource{
		listed: []Issue{
			{Repo: "ai-daming/clickvibe", Number: 10, Title: "child", State: "open",
				Body: "Depends-on: company/repo#3", CreatedAt: now.Add(time.Second)},
		},
		issues: map[string]Issue{
			"company/repo#3": {Repo: "company/repo", Number: 3, State: "closed"},
		},
	}
	st := &fakeStore{}
	if err := newScanner(src, st, now).Scan(context.Background(), testRepo()); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(st.lastTasks) != 1 || st.lastTasks[0].State != StateQueued {
		t.Fatalf("tasks = %+v", st.lastTasks)
	}
}

func TestWaitingTaskPromotedWhenCrossRepoDependencyCloses(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 50)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo := testRepo()
	// The list repeats the same Issue. An idempotent re-admission does not
	// itself advance an existing task already persisted as waiting_deps.
	src := &fakeSource{
		listed: []Issue{{
			Repo: repo.Repo, Number: 10, Title: "child", State: "open",
			CreatedAt: now, Body: "Depends-on: other/repo#11",
		}},
		issues: map[string]Issue{
			"other/repo#11": {Repo: "other/repo", Number: 11, State: "open"},
		},
	}
	scanner := Scanner{Source: src, Store: db, Now: func() time.Time { return now }}
	if err := scanner.Scan(ctx, repo); err != nil {
		t.Fatalf("scan while blocked: %v", err)
	}
	limits := []string{repo.Repo}
	if _, ok, err := db.Claim(ctx, 1, limits); ok || err != nil {
		t.Fatalf("blocked task was claimable: ok=%v err=%v", ok, err)
	}
	waiting, err := db.WaitingTasks(ctx, repo.Repo)
	if err != nil || len(waiting) != 1 {
		t.Fatalf("unexpected dependency wait: %+v %v", waiting, err)
	}

	now = now.Add(time.Minute)
	src.issues["other/repo#11"] = Issue{Repo: "other/repo", Number: 11, State: "closed"}
	if err := scanner.Scan(ctx, repo); err != nil {
		t.Fatalf("scan after dependency closure: %v", err)
	}
	task, ok, err := db.Claim(ctx, 1, limits)
	if err != nil || !ok || task.ID != waiting[0].ID || task.State != store.Running {
		t.Fatalf("wanted the original task to become claimable: %+v ok=%v err=%v", task, ok, err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{Repo: repo.Repo})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("duplicate task admission: %+v %v", tasks, err)
	}
}

func TestWaitingTaskStaysWhenDepUnknown(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	dep := "ai-daming/clickvibe#11"
	remoteErr := errors.New("boom")
	waiting := store.Task{
		ID: "waiting-task", IssueKey: "ai-daming/clickvibe#10", Repo: "ai-daming/clickvibe",
		IssueNumber: 10, Title: "child", State: StateWaitingDeps,
		CreatedAt: now.Add(-time.Hour), DependsOn: []string{dep},
	}
	st := &fakeStore{
		cursor:  store.Cursor{Repo: "ai-daming/clickvibe", StartedAt: now.Add(-2 * time.Hour), Cursor: now.Add(-time.Hour)},
		waiting: []store.Task{waiting},
	}
	src := &fakeSource{getErrs: map[string]error{dep: remoteErr}}
	// The local task record reads fine but proves no merge, so the failed
	// GitHub closure fallback must surface instead of being swallowed while
	// the scan still commits and keeps the task waiting.
	err := newScanner(src, st, now).Scan(context.Background(), testRepo())
	if !errors.Is(err, remoteErr) || !strings.Contains(err.Error(), dep) {
		t.Fatalf("scan must report the remote dependency failure with its canonical identity: %v", err)
	}
	if st.commitCall != 1 {
		t.Fatalf("commit calls = %d", st.commitCall)
	}
	if slices.Contains(st.unblocked, waiting.ID) {
		t.Fatalf("waiting task must not be promoted: %v", st.unblocked)
	}
	// One cached GitHub read for the shared dependency identity.
	if len(src.baseCalls) != 1 || src.baseCalls[0] != dep {
		t.Fatalf("base calls = %v", src.baseCalls)
	}
}

func TestRequiredLabelStillHonorsBuiltInOptOut(t *testing.T) {
	repo := testRepo()
	repo.RequiredLabel = "ready"
	for _, issue := range []Issue{
		{Labels: []string{"ready", "ClickVibe:Ignore"}},
		{Labels: []string{"ready", "Draft"}},
		{Labels: []string{"ready", "wontfix"}},
		{Labels: []string{"ready", "question"}},
		{Labels: []string{"ready"}, Title: "[WIP] working"},
		{Labels: []string{"ready"}, Title: "[Draft] first pass"},
	} {
		if admits(repo, issue) {
			t.Errorf("built-in opt-out was ignored: %+v", issue)
		}
	}
}

func TestIgnoredAliasExcludedWithRequiredLabelPrecedence(t *testing.T) {
	repo := testRepo()
	repo.RequiredLabel = "ready"
	for _, issue := range []Issue{
		{Labels: []string{"ready", "ClickVibe:Ignored"}},
		{Labels: []string{"ready", "CLICKVIBE:IGNORED"}},
		{Labels: []string{"ClickVibe:Ignored"}},
	} {
		if admits(repo, issue) {
			t.Errorf("clickvibe:ignored alias was admitted: %+v", issue)
		}
	}
	if !admits(repo, Issue{Labels: []string{"ready"}}) {
		t.Error("issue carrying only the required label must be admitted")
	}
	// A required_label exactly equal to the canonical ignore label or its
	// alias must not override the built-in opt-out: the exclusion wins.
	for _, tc := range []struct{ required, label string }{
		{"clickvibe:ignore", "clickvibe:ignore"},
		{"ClickVibe:Ignore", "CLICKVIBE:IGNORE"},
		{"clickvibe:ignored", "ClickVibe:Ignored"},
	} {
		optOut := testRepo()
		optOut.RequiredLabel = tc.required
		if admits(optOut, Issue{Labels: []string{tc.label}, Title: "plain", State: "open"}) {
			t.Errorf("required_label %q satisfied by ignore label %q was admitted", tc.required, tc.label)
		}
	}
}

func TestScanDefersIgnoredAliasAndKeepsRequiredLabelPrecedence(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	repo := testRepo()
	repo.RequiredLabel = "clickvibe:go"
	src := &fakeSource{listed: []Issue{
		{Repo: "ai-daming/clickvibe", Number: 1, Title: "alias opt out", Labels: []string{"clickvibe:go", "ClickVibe:Ignored"}, State: "open", CreatedAt: now.Add(time.Second)},
		{Repo: "ai-daming/clickvibe", Number: 2, Title: "missing required label", Labels: []string{"ClickVibe:Ignored"}, State: "open", CreatedAt: now.Add(time.Second)},
		{Repo: "ai-daming/clickvibe", Number: 3, Title: "admitted", Labels: []string{"ClickVibe:Go"}, State: "open", CreatedAt: now.Add(time.Second)},
	}}
	st := &fakeStore{}
	if err := newScanner(src, st, now).Scan(context.Background(), repo); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(st.lastTasks) != 1 || st.lastTasks[0].IssueKey != "ai-daming/clickvibe#3" {
		t.Fatalf("tasks = %+v", st.lastTasks)
	}
	if slices.Contains(st.lastDefer, "ai-daming/clickvibe#3") || !slices.Contains(st.lastDefer, "ai-daming/clickvibe#1") {
		t.Fatalf("deferred = %v", st.lastDefer)
	}
}

func TestRequiredLabelFiltersOpenIssues(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	repo := testRepo()
	repo.RequiredLabel = "clickvibe:go"
	src := &fakeSource{listed: []Issue{
		{Repo: "ai-daming/clickvibe", Number: 1, Title: "no label", State: "open", CreatedAt: now.Add(time.Second)},
		{Repo: "ai-daming/clickvibe", Number: 2, Title: "has label", Labels: []string{"ClickVibe:Go"}, State: "open", CreatedAt: now.Add(time.Second)},
	}}
	st := &fakeStore{}
	if err := newScanner(src, st, now).Scan(context.Background(), repo); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(st.lastTasks) != 1 || st.lastTasks[0].IssueKey != "ai-daming/clickvibe#2" {
		t.Fatalf("tasks = %+v", st.lastTasks)
	}
	if len(st.lastDefer) != 1 || st.lastDefer[0] != "ai-daming/clickvibe#1" {
		t.Fatalf("deferred = %v", st.lastDefer)
	}
}

func TestSourceListErrorFailsScanWithoutCommit(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	src := &fakeSource{listErr: errors.New("gh down")}
	st := &fakeStore{}
	if err := newScanner(src, st, now).Scan(context.Background(), testRepo()); err == nil {
		t.Fatal("expected error")
	}
	if st.commitCall != 0 {
		t.Fatalf("commit calls = %d", st.commitCall)
	}
}

func TestNormalizeRef(t *testing.T) {
	cases := []struct {
		repo, ref, want string
		ok              bool
	}{
		{"ai-daming/clickvibe", "#12", "ai-daming/clickvibe#12", true},
		{"ai-daming/clickvibe", "Other/Repo#3", "other/repo#3", true},
		{"ai-daming/clickvibe", "12", "", false},
		{"ai-daming/clickvibe", "repo#x", "", false},
	}
	for _, c := range cases {
		got, ok := normalizeRef(c.repo, c.ref)
		if ok != c.ok || got != c.want {
			t.Fatalf("normalizeRef(%q,%q) = %q,%v want %q,%v", c.repo, c.ref, got, ok, c.want, c.ok)
		}
	}
}

func TestIgnoreLabelRemovalResumesDespiteLegacyComment(t *testing.T) {
	now := time.Now().UTC()
	repo := testRepo()
	repo.RequiredLabel = "ready"
	key := "ai-daming/clickvibe#534"
	is := Issue{Repo: repo.Repo, Number: 534, State: "open", Title: "author", Body: "<!-- clickvibe:ignore -->", Labels: []string{"ready", "clickvibe:ignore"}, CreatedAt: now}
	src := &fakeSource{listed: []Issue{is}}
	st := &fakeStore{}
	if err := newScanner(src, st, now).Scan(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	if len(st.lastTasks) != 0 || len(st.lastDefer) != 1 || st.lastDefer[0] != key {
		t.Fatalf("ignored: %v %v", st.lastTasks, st.lastDefer)
	}
	src.listed = nil
	is.Labels = []string{"ready"}
	is.Dependencies = []string{"ai-daming/clickvibe#22"}
	src.issues = map[string]Issue{key: is, "ai-daming/clickvibe#22": {Repo: repo.Repo, Number: 22, State: "open"}}
	st.waiting = []store.Task{{ID: "old", IssueKey: key}}
	if err := newScanner(src, st, now.Add(time.Hour)).Scan(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	if len(st.lastTasks) != 1 || st.lastTasks[0].State != StateWaitingDeps || len(st.lastDefer) != 0 || len(st.unblocked) != 0 {
		t.Fatalf("re-admission lost dependency or remained ignored: tasks=%v deferred=%v unblocked=%v", st.lastTasks, st.lastDefer, st.unblocked)
	}
}
