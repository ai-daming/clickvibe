package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// ---- fake client ----

type fakeLabelClient struct {
	mu          sync.Mutex
	repoLabels  map[string][]string      // lower repo -> present label names
	issueLabels map[string][]string      // lower "repo#num" -> present label names
	calls       []string                 // attempted call ids in order
	ensureDefs  map[string]labelDef      // lower name -> exact requested definition
	errs        map[string]error         // call id -> injected failure
	blocks      map[string]time.Duration // call id -> simulated remote latency
	holds       map[string]chan struct{} // call id -> held until closed
	starts      chan string              // non-blocking notification of started calls
}

func newFakeLabelClient() *fakeLabelClient {
	return &fakeLabelClient{
		repoLabels:  map[string][]string{},
		issueLabels: map[string][]string{},
		ensureDefs:  map[string]labelDef{},
		errs:        map[string]error{},
		blocks:      map[string]time.Duration{},
		holds:       map[string]chan struct{}{},
		starts:      make(chan string, 256),
	}
}

func labelCallID(op, repo string, rest ...string) string {
	return op + ":" + strings.ToLower(repo) + ":" + strings.Join(rest, ":")
}

func (f *fakeLabelClient) before(ctx context.Context, id string) error {
	f.mu.Lock()
	f.calls = append(f.calls, id)
	delay := f.blocks[id]
	err := f.errs[id]
	hold := f.holds[id]
	f.mu.Unlock()
	select {
	case f.starts <- id:
	default:
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

// hold registers a channel that blocks the named call until it is closed;
// the call stays cancellation-aware while held.
func (f *fakeLabelClient) hold(id string) chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan struct{})
	f.holds[id] = ch
	return ch
}

func (f *fakeLabelClient) recordedCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeLabelClient) callCount(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, id := range f.calls {
		if strings.HasPrefix(id, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeLabelClient) exactCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, call := range f.calls {
		if call == id {
			n++
		}
	}
	return n
}

func (f *fakeLabelClient) setIssueLabels(repo string, number int, names ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issueLabels[strings.ToLower(repo)+"#"+strconv.Itoa(number)] = names
}

func (f *fakeLabelClient) currentIssueLabels(repo string, number int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.issueLabels[strings.ToLower(repo)+"#"+strconv.Itoa(number)]...)
}

func (f *fakeLabelClient) ListRepositoryLabels(ctx context.Context, repo config.Repo) ([]string, error) {
	if err := f.before(ctx, labelCallID("list-repo", repo.Repo)); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.repoLabels[strings.ToLower(repo.Repo)]...), nil
}

func (f *fakeLabelClient) EnsureLabel(ctx context.Context, repo config.Repo, name, color, description string) error {
	f.mu.Lock()
	f.ensureDefs[strings.ToLower(name)] = labelDef{name: name, color: color, description: description}
	f.mu.Unlock()
	if err := f.before(ctx, labelCallID("ensure", repo.Repo, name)); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.ToLower(repo.Repo)
	for _, existing := range f.repoLabels[key] {
		if strings.EqualFold(existing, name) {
			return nil
		}
	}
	f.repoLabels[key] = append(f.repoLabels[key], name)
	return nil
}

func (f *fakeLabelClient) ListIssueLabels(ctx context.Context, repo config.Repo, number int) ([]string, error) {
	if err := f.before(ctx, labelCallID("list-issue", repo.Repo, strconv.Itoa(number))); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.issueLabels[strings.ToLower(repo.Repo)+"#"+strconv.Itoa(number)]...), nil
}

func (f *fakeLabelClient) AddIssueLabel(ctx context.Context, repo config.Repo, number int, label string) error {
	if err := f.before(ctx, labelCallID("add", repo.Repo, strconv.Itoa(number), label)); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.ToLower(repo.Repo) + "#" + strconv.Itoa(number)
	f.issueLabels[key] = append(f.issueLabels[key], label)
	return nil
}

func (f *fakeLabelClient) RemoveIssueLabel(ctx context.Context, repo config.Repo, number int, label string) error {
	if err := f.before(ctx, labelCallID("remove", repo.Repo, strconv.Itoa(number), label)); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.ToLower(repo.Repo) + "#" + strconv.Itoa(number)
	kept := f.issueLabels[key][:0]
	for _, name := range f.issueLabels[key] {
		if !strings.EqualFold(name, label) {
			kept = append(kept, name)
		}
	}
	f.issueLabels[key] = kept
	return nil
}

// ---- fixtures ----

func newLabelFixture(t *testing.T, repos ...config.Repo) (*store.Store, *fakeLabelClient, *LabelProjector) {
	return newLabelFixtureWithRetention(t, 100, repos...)
}

func newLabelFixtureWithRetention(t *testing.T, retention int, repos ...config.Repo) (*store.Store, *fakeLabelClient, *LabelProjector) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), retention)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	resolved := make([]config.Repo, 0, len(repos))
	for _, repo := range repos {
		if repo.BaseBranch == "" {
			repo.BaseBranch = "main"
		}
		// Fields validateRepo enforces on any resolved repo; production
		// receives them from config.Load defaults, literals here do not.
		if repo.MergePolicy == "" {
			repo.MergePolicy = "manual"
		}
		if repo.MaxWorkersPerTask == 0 {
			repo.MaxWorkersPerTask = 1
		}
		if repo.WorkerTurnTimeoutMinutes == 0 {
			repo.WorkerTurnTimeoutMinutes = 30
		}
		if repo.MaxReviewRounds == 0 {
			repo.MaxReviewRounds = 2
		}
		if repo.Roles.Lead.Backend == "" {
			repo.Roles = config.Roles{Lead: config.Role{Backend: config.BackendPi},
				Worker: config.Role{Backend: config.BackendPi}, Reviewer: config.Role{Backend: config.BackendPi}}
		}
		resolved = append(resolved, repo)
	}
	client := newFakeLabelClient()
	projector := &LabelProjector{
		Client: client,
		Repos:  Repos{Config: config.Config{NodeID: "n", Repos: resolved}, Store: db},
	}
	return db, client, projector
}

func commitTask(t *testing.T, db *store.Store, repo string, number int, state string) store.Task {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	task := store.Task{IssueKey: fmt.Sprintf("%s#%d", repo, number), Repo: repo, IssueNumber: number,
		Title: "issue", State: state, CreatedAt: now}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{task}, nil); err != nil {
		t.Fatal(err)
	}
	stored, _, err := db.Tasks(ctx, store.Filter{Repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range stored {
		if candidate.IssueNumber == number {
			return candidate
		}
	}
	t.Fatalf("task %s#%d not committed", repo, number)
	return store.Task{}
}

func transitionTask(t *testing.T, db *store.Store, task store.Task, from, to string) store.Task {
	t.Helper()
	updated, err := db.UpdateTask(context.Background(), task.ID, from, func(task *store.Task) error {
		task.State = to
		return nil
	})
	if err != nil {
		t.Fatalf("transition %s->%s: %v", from, to, err)
	}
	return updated
}

// setRepoEnabled hot-toggles the repo enabled flag through the persisted
// override, the same path the control API uses.
func setRepoEnabled(t *testing.T, db *store.Store, repo string, enabled bool) {
	t.Helper()
	payload := fmt.Sprintf(`{"enabled":%t}`, enabled)
	err := db.Change(context.Background(), func(tx *store.Tx) error {
		expected := ""
		current, err := tx.Override(repo)
		if err == nil {
			expected = current.ETag
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.PutOverride(repo, expected, store.Override{Payload: []byte(payload), ETag: payload})
	})
	if err != nil {
		t.Fatalf("override enabled=%t for %s: %v", enabled, repo, err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func waitForCall(t *testing.T, client *fakeLabelClient, id string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case started := <-client.starts:
			if started == id {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for call %s to start", id)
		}
	}
}

func waitForLabels(t *testing.T, client *fakeLabelClient, repo string, number int, want string) {
	t.Helper()
	waitFor(t, fmt.Sprintf("labels %s#%d = %s", repo, number, want), func() bool {
		got := client.currentIssueLabels(repo, number)
		return len(got) == 1 && strings.EqualFold(got[0], want)
	})
}

// ---- mapping ----

func TestLifecycleTargetMappings(t *testing.T) {
	cases := []struct {
		state string
		want  string
		known bool
	}{
		{store.WaitingDeps, "clickvibe:queued", true},
		{store.Queued, "clickvibe:queued", true},
		{store.Running, "clickvibe:in-progress", true},
		{store.Reviewing, "clickvibe:in-progress", true},
		{store.Merging, "clickvibe:in-progress", true},
		{store.ReadyToMerge, "clickvibe:ready-to-merge", true},
		{store.NeedsInput, "clickvibe:blocked", true},
		{store.Reconcile, "clickvibe:blocked", true},
		{store.Merged, "clickvibe:merged", true},
		{store.Cancelled, "", true}, // cleanup only
		{"", "", false},
		{"legacy_pending", "", false}, // unknown states are skipped
	}
	managed := map[string]bool{}
	for _, def := range managedLabels {
		managed[def.name] = true
	}
	for _, c := range cases {
		target, known := lifecycleTarget(c.state)
		if known != c.known || target != c.want {
			t.Errorf("lifecycleTarget(%q) = (%q, %t), want (%q, %t)", c.state, target, known, c.want, c.known)
		}
		if target != "" && !managed[target] {
			t.Errorf("state %q maps to unmanaged label %q", c.state, target)
		}
	}
	if len(managedLabels) != 5 {
		t.Errorf("machine-managed vocabulary = %d labels, want exactly 5", len(managedLabels))
	}
	for _, def := range bootstrapDefs {
		if len(def.color) != 6 || def.description == "" {
			t.Errorf("definition %q lacks fixed color or description", def.name)
		}
	}
	if !hasLabelFold([]string{ignoreLabel.name}, ignoreLabel.name) || isManagedLabel(ignoreLabel.name) {
		t.Error("clickvibe:ignore must be bootstrapped but never machine-managed")
	}
	if isManagedLabel("clickvibe:ignored") {
		t.Error("the clickvibe:ignored alias must never be managed")
	}
}

// ---- bootstrap ----

func TestBootstrapCreatesExactDefinitionsOnEmptyRepo(t *testing.T) {
	_, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	projector.resolvePolicy(context.Background())
	for _, def := range bootstrapDefs {
		if got := client.ensureDefs[strings.ToLower(def.name)]; got != def {
			t.Errorf("definition %q created as %+v, want %+v", def.name, got, def)
		}
		if client.exactCount(labelCallID("ensure", "fixture/labels", def.name)) != 1 {
			t.Errorf("missing definition %q was not created exactly once", def.name)
		}
	}
	if _, ok := client.ensureDefs["clickvibe:ignored"]; ok {
		t.Error("the clickvibe:ignored alias must never be bootstrapped")
	}
}

func TestBootstrapPreservesExistingDefinitionsMixedCase(t *testing.T) {
	_, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	client.repoLabels["fixture/labels"] = []string{"Bug", "CLICKVIBE:IGNORED", "ClickVibe:Queued"}
	projector.resolvePolicy(context.Background())
	for _, name := range []string{"clickvibe:queued", "bug"} {
		if client.exactCount(labelCallID("ensure", "fixture/labels", name)) != 0 {
			t.Errorf("existing label %q was re-created", name)
		}
	}
	for _, want := range []string{"clickvibe:in-progress", "clickvibe:ready-to-merge", "clickvibe:blocked",
		"clickvibe:merged", "clickvibe:ignore"} {
		if client.exactCount(labelCallID("ensure", "fixture/labels", want)) != 1 {
			t.Errorf("missing definition %s was not created (mixed-case alias must not satisfy the canonical name)", want)
		}
	}
}

func TestBootstrapListFailureCreatesNothingAndRetriesRateLimited(t *testing.T) {
	_, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	clock := time.Unix(1000000, 0)
	projector.Now = func() time.Time { return clock }
	client.errs[labelCallID("list-repo", "fixture/labels")] = errors.New("gh: http 503 connection reset")
	ctx := context.Background()

	projector.resolvePolicy(ctx)
	if got := client.callCount("ensure:fixture/labels:"); got != 0 {
		t.Errorf("failed list still ran %d create calls", got)
	}
	// Within the retry interval neither idle passes nor the periodic policy
	// resolution re-attempt the listing.
	projector.resolvePolicy(ctx)
	clock = clock.Add(projector.interval() - time.Second)
	projector.resolvePolicy(ctx)
	if got := client.exactCount(labelCallID("list-repo", "fixture/labels")); got != 1 {
		t.Errorf("list retried %d times inside the rate-limit interval, want 1", got)
	}
	// After the interval the independent bootstrap reconciles from a fresh
	// list and creates the missing definitions.
	clock = clock.Add(2 * time.Second)
	delete(client.errs, labelCallID("list-repo", "fixture/labels"))
	projector.resolvePolicy(ctx)
	if got := client.exactCount(labelCallID("list-repo", "fixture/labels")); got != 2 {
		t.Errorf("list calls = %d, want a fresh attempt after the interval", got)
	}
	if got := client.callCount("ensure:fixture/labels:"); got != len(bootstrapDefs) {
		t.Errorf("ensure calls = %d, want %d", got, len(bootstrapDefs))
	}
}

func TestBootstrapHonorsEnabledPolicyAndIsolatesFailures(t *testing.T) {
	_, client, projector := newLabelFixture(t,
		config.Repo{Repo: "fixture/broken", Enabled: true},
		config.Repo{Repo: "fixture/labels", Enabled: true},
		config.Repo{Repo: "fixture/off", Enabled: false},
	)
	client.errs[labelCallID("list-repo", "fixture/broken")] = errors.New("gh: http 503 connection reset")
	projector.resolvePolicy(context.Background())
	if got := client.callCount("ensure:fixture/broken:"); got != 0 {
		t.Errorf("failed repo still ran %d create calls", got)
	}
	if got := client.callCount("ensure:fixture/off:"); got != 0 {
		t.Errorf("disabled repo ran %d create calls", got)
	}
	if got := client.callCount("ensure:fixture/labels:"); got != len(bootstrapDefs) {
		t.Errorf("healthy repo ensure calls = %d, want %d (failure not isolated)", got, len(bootstrapDefs))
	}
}

func TestBootstrapDefinitionFailureGatesReplacementButNotAvailableTargets(t *testing.T) {
	const broken, healthy = "fixture/broken", "fixture/labels"
	for _, mode := range []string{"5xx", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			db, client, projector := newLabelFixture(t,
				config.Repo{Repo: broken, Enabled: true},
				config.Repo{Repo: healthy, Enabled: true},
			)
			ctx := context.Background()
			client.setIssueLabels(broken, 1, "clickvibe:queued", "Bug")
			client.setIssueLabels(broken, 2, "clickvibe:queued", "Bug")
			failed := labelCallID("ensure", broken, "clickvibe:blocked")
			if mode == "5xx" {
				client.errs[failed] = errors.New("gh: http 503 connection reset")
			} else {
				client.blocks[failed] = time.Hour // escapes only via the call budget
				projector.CallTimeout = 40 * time.Millisecond
			}
			commitTask(t, db, broken, 1, store.Running)    // replacement to a confirmed definition
			commitTask(t, db, broken, 2, store.NeedsInput) // replacement to the failed definition
			commitTask(t, db, healthy, 3, store.NeedsInput)

			projector.fallback(ctx)

			if got := client.currentIssueLabels(broken, 1); len(got) != 2 ||
				!hasLabelFold(got, "clickvibe:in-progress") || !hasLabelFold(got, "Bug") {
				t.Errorf("issue 1 labels = %v, want replacement to in-progress with Bug kept", got)
			}
			if got := strings.Join(client.currentIssueLabels(broken, 2), ","); got != "clickvibe:queued,Bug" {
				t.Errorf("issue 2 labels = %s, want the prior managed label kept intact", got)
			}
			if got := client.callCount("remove:"+broken+":2:") + client.callCount("add:"+broken+":2:"); got != 0 {
				t.Errorf("gated replacement issued %d writes", got)
			}
			if got := client.currentIssueLabels(healthy, 3); len(got) != 1 || got[0] != "clickvibe:blocked" {
				t.Errorf("healthy repo labels = %v, want [clickvibe:blocked]", got)
			}

			// Later passes neither replay the uncertain create nor re-list the
			// already-bootstrapped episode, and issue 2 stays gated.
			lists, ensures := client.exactCount(labelCallID("list-repo", broken)), client.exactCount(failed)
			projector.fallback(ctx)
			projector.pass(ctx)
			if got := client.exactCount(failed); got != ensures {
				t.Errorf("uncertain create was replayed (%d -> %d)", ensures, got)
			}
			if got := client.exactCount(labelCallID("list-repo", broken)); got != lists {
				t.Errorf("bootstrapped episode was re-listed (%d -> %d)", lists, got)
			}
			if got := client.callCount("remove:" + broken + ":2:"); got != 0 {
				t.Errorf("gated transition ran %d removals on later passes", got)
			}
			if got := client.exactCount(labelCallID("list-issue", broken, "2")); got != 1 {
				t.Errorf("gated issue was re-read (%d total reads)", got)
			}

			// Re-enable resets the episode: a fresh list lands the definition
			// and the fallback projects the pending replacement.
			if mode == "5xx" {
				delete(client.errs, failed)
			} else {
				delete(client.blocks, failed)
			}
			setRepoEnabled(t, db, broken, false)
			projector.resolvePolicy(ctx)
			setRepoEnabled(t, db, broken, true)
			projector.fallback(ctx)
			if got := client.exactCount(labelCallID("list-repo", broken)); got != lists+1 {
				t.Errorf("re-enable did not list freshly (%d -> %d)", lists, got)
			}
			if got := client.exactCount(failed); got != ensures+1 {
				t.Errorf("definition was not reconciled after re-enable (%d -> %d)", ensures, got)
			}
			if got := client.currentIssueLabels(broken, 2); len(got) != 2 ||
				!hasLabelFold(got, "clickvibe:blocked") || !hasLabelFold(got, "Bug") {
				t.Errorf("issue 2 labels after re-enable = %v, want replacement to blocked with Bug kept", got)
			}
		})
	}
}

// ---- projection ----

func TestFullPassProjectsCurrentStatesAndCleansCancelled(t *testing.T) {
	db, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	states := map[int]string{
		1: store.WaitingDeps, 2: store.Queued, 3: store.Running, 4: store.Reviewing,
		5: store.Merging, 6: store.ReadyToMerge, 7: store.NeedsInput, 8: store.Reconcile,
	}
	for number, state := range states {
		commitTask(t, db, "fixture/labels", number, state)
	}
	// A task from an older database may have a legacy ID and no retained event.
	if err := db.Change(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO tasks (id, issue_key, repo, issue_number, title, state, created_at, updated_at)
			VALUES ('legacy-id', 'fixture/labels#9', 'Fixture/Labels', 9, 'older issue', ?, 1, 1)`, store.Merged)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cancelled := commitTask(t, db, "fixture/labels", 10, store.Queued)
	client.setIssueLabels("fixture/labels", 10, "clickvibe:queued", "clickvibe:in-progress",
		"clickvibe:ready-to-merge", "clickvibe:blocked", "clickvibe:merged",
		"Bug", "clickvibe:ignore", "clickvibe:ignored")
	transitionTask(t, db, cancelled, store.Queued, store.Cancelled)
	commitTask(t, db, "fixture/labels", 11, "future_state")

	projector.fallback(context.Background())

	want := map[int]string{
		1: "clickvibe:queued", 2: "clickvibe:queued", 3: "clickvibe:in-progress", 4: "clickvibe:in-progress",
		5: "clickvibe:in-progress", 6: "clickvibe:ready-to-merge", 7: "clickvibe:blocked",
		8: "clickvibe:blocked", 9: "clickvibe:merged",
	}
	for number, label := range want {
		got := client.currentIssueLabels("fixture/labels", number)
		if len(got) != 1 || !strings.EqualFold(got[0], label) {
			t.Errorf("issue #%d labels = %v, want [%s]", number, got, label)
		}
	}
	if got := strings.Join(client.currentIssueLabels("fixture/labels", 10), ","); got != "Bug,clickvibe:ignore,clickvibe:ignored" {
		t.Errorf("cancelled issue labels = %s, want Bug,clickvibe:ignore,clickvibe:ignored", got)
	}
	if got := client.callCount("list-issue:fixture/labels:11"); got != 0 {
		t.Errorf("unknown state issue got %d remote calls, want skip", got)
	}
}

func TestSameTargetDedupSkipsRepeatEvaluations(t *testing.T) {
	db, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	commitTask(t, db, "fixture/labels", 1, store.Queued)
	projector.fallback(context.Background())
	first := len(client.recordedCalls())
	if first == 0 {
		t.Fatal("first evaluation made no remote calls")
	}
	projector.fallback(context.Background())
	projector.pass(context.Background()) // idle hint tick: no snapshot, no calls
	projector.fallback(context.Background())
	if got := len(client.recordedCalls()); got != first {
		t.Errorf("repeat evaluations made %d extra remote calls", got-first)
	}
}

func TestRemoveBeforeAddPreservesManualLabelsAndCaseInsensitiveTarget(t *testing.T) {
	db, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	commitTask(t, db, "fixture/labels", 1, store.Running)
	client.setIssueLabels("fixture/labels", 1, "Bug", "ClickVibe:Queued", "help wanted", "clickvibe:ignore")
	projector.fallback(context.Background())

	calls := client.recordedCalls()
	joined := strings.Join(calls, ",")
	removeIdx := strings.Index(joined, "remove:fixture/labels:1:ClickVibe:Queued")
	addIdx := strings.Index(joined, "add:fixture/labels:1:clickvibe:in-progress")
	if removeIdx < 0 || addIdx < 0 {
		t.Fatalf("missing calls: %s", joined)
	}
	if removeIdx > addIdx {
		t.Errorf("obsolete label was removed after the add: %s", joined)
	}
	for _, manual := range []string{"Bug", "help wanted", "clickvibe:ignore"} {
		if strings.Contains(joined, "remove:fixture/labels:1:"+manual) {
			t.Errorf("manual/ignore label %q was touched: %s", manual, joined)
		}
	}
	got := client.currentIssueLabels("fixture/labels", 1)
	if len(got) != 4 {
		t.Errorf("labels = %v, want manual and ignore labels preserved plus one lifecycle label", got)
	}
}

func TestTargetAlreadyPresentSkipsAdd(t *testing.T) {
	db, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	commitTask(t, db, "fixture/labels", 1, store.Running)
	client.setIssueLabels("fixture/labels", 1, "CLICKVIBE:IN-PROGRESS")
	projector.fallback(context.Background())
	if got := client.callCount("add:fixture/labels:1:"); got != 0 {
		t.Errorf("target already present (case-insensitive) but %d add calls ran", got)
	}
}

func TestFailedOrUncertainRemovalPreventsAddAndOnlyTargetChangeRetries(t *testing.T) {
	db, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	projector.CallTimeout = 50 * time.Millisecond
	task := commitTask(t, db, "fixture/labels", 1, store.Queued)
	commitTask(t, db, "fixture/labels", 2, store.Queued)
	client.setIssueLabels("fixture/labels", 1, "clickvibe:merged")
	client.setIssueLabels("fixture/labels", 2, "clickvibe:merged")
	client.errs[labelCallID("remove", "fixture/labels", "1", "clickvibe:merged")] =
		errors.New("gh: http 503 connection reset")
	client.blocks[labelCallID("remove", "fixture/labels", "2", "clickvibe:merged")] = 400 * time.Millisecond

	projector.fallback(context.Background())
	if got := client.callCount("add:fixture/labels:"); got != 0 {
		t.Errorf("add ran despite failed or uncertain removals (%d calls)", got)
	}
	// Failed and uncertain attempts are never replayed by later full
	// evaluations or hint passes.
	projector.fallback(context.Background())
	projector.pass(context.Background())
	if got := client.exactCount(labelCallID("remove", "fixture/labels", "1", "clickvibe:merged")); got != 1 {
		t.Errorf("failed removal was replayed (%d attempts)", got)
	}
	if got := client.exactCount(labelCallID("remove", "fixture/labels", "2", "clickvibe:merged")); got != 1 {
		t.Errorf("uncertain removal was replayed (%d attempts)", got)
	}
	// A mapped target change is an independently triggered operation: it
	// re-reads the remote labels fresh and attempts the new target.
	transitionTask(t, db, task, store.Queued, store.Running)
	projector.pass(context.Background())
	if got := client.exactCount(labelCallID("list-issue", "fixture/labels", "1")); got != 2 {
		t.Errorf("target change did not trigger a fresh remote read (%d list calls)", got)
	}
	if got := client.callCount("add:fixture/labels:"); got != 0 {
		t.Errorf("add ran despite failing removals (%d calls)", got)
	}
}

func TestUncertainEnsureReconcilesOnTargetChangeWithFreshRead(t *testing.T) {
	db, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	task := commitTask(t, db, "fixture/labels", 1, store.Queued)
	projector.CallTimeout = 80 * time.Millisecond
	client.blocks[labelCallID("add", "fixture/labels", "1", "clickvibe:queued")] = 400 * time.Millisecond

	projector.fallback(context.Background())
	if got := client.currentIssueLabels("fixture/labels", 1); len(got) != 0 {
		t.Fatalf("uncertain add must not have landed: %v", got)
	}
	projector.fallback(context.Background())
	projector.pass(context.Background())
	if got := client.exactCount(labelCallID("add", "fixture/labels", "1", "clickvibe:queued")); got != 1 {
		t.Errorf("uncertain ensure was blindly replayed (%d attempts)", got)
	}

	// Target change: independently triggered operation reconciles with a
	// fresh remote read and lands the new target.
	transitionTask(t, db, task, store.Queued, store.Running)
	projector.pass(context.Background())
	got := client.currentIssueLabels("fixture/labels", 1)
	if len(got) != 1 || got[0] != "clickvibe:in-progress" {
		t.Errorf("reconciled labels = %v, want [clickvibe:in-progress]", got)
	}
}

// ---- event cursor / hints ----

func TestDrainHintConsumesOnlyCurrentStateAtomically(t *testing.T) {
	db, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	projector.resolvePolicy(context.Background()) // bootstrap and policy, cursor untouched
	task := commitTask(t, db, "fixture/labels", 1, store.Queued)
	transitionTask(t, db, task, store.Queued, store.Running)

	// Both committed events hint the same issue; targeted evaluation must
	// send only the current state.
	projector.pass(context.Background())
	got := client.currentIssueLabels("fixture/labels", 1)
	if len(got) != 1 || got[0] != "clickvibe:in-progress" {
		t.Fatalf("labels = %v, want [clickvibe:in-progress]", got)
	}
	if client.exactCount(labelCallID("add", "fixture/labels", "1", "clickvibe:queued")) != 0 {
		t.Error("stale historical state was projected")
	}
	if client.exactCount(labelCallID("list-issue", "fixture/labels", "1")) != 1 {
		t.Error("issue was read more than once for one hint page")
	}
	if projector.cursor != 2 {
		t.Errorf("cursor = %d, want the snapshot's own event id 2", projector.cursor)
	}
}

func TestDrainNonTaskPageInspectsOnlyPageIdsAndRechecksPromptly(t *testing.T) {
	const eventPageSize = 250
	db, client, projector := newLabelFixtureWithRetention(t, 1000, config.Repo{Repo: "fixture/labels", Enabled: true})
	projector.resolvePolicy(context.Background()) // bootstrap and policy, cursor untouched
	// One full page of non-task events followed by a task commit: the page
	// must advance through inspected ids only (never MAX(id)) and the
	// trailing hint must be picked up by the prompt re-check.
	err := db.Change(context.Background(), func(tx *store.Tx) error {
		for i := 0; i < eventPageSize; i++ {
			if err := tx.Event("node.heartbeat", "", nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	commitTask(t, db, "fixture/labels", 1, store.Queued)

	projector.pass(context.Background())
	waitFor(t, "hint projection", func() bool {
		return len(client.currentIssueLabels("fixture/labels", 1)) == 1
	})
	if got := client.exactCount(labelCallID("add", "fixture/labels", "1", "clickvibe:queued")); got != 1 {
		t.Errorf("trailing hint was lost (%d adds)", got)
	}
	if projector.cursor != eventPageSize+1 {
		t.Errorf("cursor = %d, want the inspected trailing id %d", projector.cursor, eventPageSize+1)
	}
}

func TestBacklogBeyondPageSizeProjectsCurrentStateOnly(t *testing.T) {
	db, client, projector := newLabelFixtureWithRetention(t, 1000, config.Repo{Repo: "fixture/labels", Enabled: true})
	projector.resolvePolicy(context.Background()) // bootstrap and policy, cursor untouched
	task := commitTask(t, db, "fixture/labels", 1, store.Queued)
	// 260 committed transitions: the backlog spans more than one 250-event
	// page and carries many old statuses.
	states := []string{store.Running, store.Reviewing}
	for i := 0; i < 260; i++ {
		from := store.Queued
		if i > 0 {
			from = states[(i-1)%2]
		}
		task = transitionTask(t, db, task, from, states[i%2])
	}

	projector.pass(context.Background())
	got := client.currentIssueLabels("fixture/labels", 1)
	if len(got) != 1 || got[0] != "clickvibe:in-progress" {
		t.Fatalf("labels = %v, want [clickvibe:in-progress]", got)
	}
	if got := client.exactCount(labelCallID("list-issue", "fixture/labels", "1")); got != 1 {
		t.Errorf("issue read %d times across the backlog, want exactly one fresh read", got)
	}
	if got := client.callCount("add:fixture/labels:1:"); got != 1 {
		t.Errorf("%d adds ran across the backlog, want only the current state", got)
	}
}

func TestRetentionGapRecoversFromTrimmedEvents(t *testing.T) {
	db, client, projector := newLabelFixtureWithRetention(t, 5, config.Repo{Repo: "fixture/labels", Enabled: true})
	projector.resolvePolicy(context.Background()) // bootstrap and policy, cursor untouched
	commitTask(t, db, "fixture/labels", 1, store.Queued)
	task2 := commitTask(t, db, "fixture/labels", 2, store.Queued)
	// Push enough transitions that retention trims events the projector never
	// inspected (cursor 0 vs. a trimmed-away oldest id).
	transitionTask(t, db, task2, store.Queued, store.Running)
	transitionTask(t, db, task2, store.Running, store.Reviewing)
	transitionTask(t, db, task2, store.Reviewing, store.Running)
	transitionTask(t, db, task2, store.Running, store.Reviewing)
	transitionTask(t, db, task2, store.Reviewing, store.Running)

	// Prove the gap: retention trimmed events the cursor never inspected.
	var oldestID int64
	if err := db.Change(context.Background(), func(tx *store.Tx) error {
		return tx.QueryRow("SELECT COALESCE(MIN(id),0) FROM api_events").Scan(&oldestID)
	}); err != nil {
		t.Fatal(err)
	}
	if oldestID < 2 {
		t.Fatalf("fixture drift: oldest retained event = %d, want a trimmed gap below the cursor", oldestID)
	}

	projector.pass(context.Background())
	if got := client.currentIssueLabels("fixture/labels", 1); len(got) != 1 || got[0] != "clickvibe:queued" {
		t.Errorf("gap-recovered task1 labels = %v, want [clickvibe:queued]", got)
	}
	if got := client.currentIssueLabels("fixture/labels", 2); len(got) != 1 || got[0] != "clickvibe:in-progress" {
		t.Errorf("gap-recovered task2 labels = %v, want [clickvibe:in-progress]", got)
	}
}

func TestSteadyStatePassProjectsOnlyHintedTaskIDs(t *testing.T) {
	const repo = "fixture/labels"
	db, client, projector := newLabelFixture(t, config.Repo{Repo: repo, Enabled: true})
	ctx := context.Background()
	task := commitTask(t, db, repo, 1, store.Queued)
	projector.fallback(ctx)

	// Simulate a legacy update that publishes no task hint.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET state=? WHERE id=?", store.Running, task.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before := len(client.recordedCalls())
	projector.pass(ctx)
	if got := len(client.recordedCalls()); got != before {
		t.Errorf("idle pass made %d remote calls", got-before)
	}

	commitTask(t, db, repo, 2, store.ReadyToMerge)
	projector.pass(ctx)
	if got := client.currentIssueLabels(repo, 2); len(got) != 1 || got[0] != "clickvibe:ready-to-merge" {
		t.Errorf("hinted task labels = %v, want [clickvibe:ready-to-merge]", got)
	}
	if got := client.exactCount(labelCallID("list-issue", repo, "1")); got != 1 {
		t.Errorf("unhinted issue was read again (%d total reads)", got)
	}
	if projector.cursor != 2 {
		t.Errorf("cursor = %d, want the last inspected event id 2", projector.cursor)
	}

	projector.fallback(ctx)
	if got := client.currentIssueLabels(repo, 1); len(got) != 1 || got[0] != "clickvibe:in-progress" {
		t.Errorf("unhinted task labels after fallback = %v, want [clickvibe:in-progress]", got)
	}
}

func TestOverrideDisableBetweenFallbackAndHintSuppressesWrites(t *testing.T) {
	db, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	ctx := context.Background()
	task := commitTask(t, db, "fixture/labels", 1, store.Queued)
	projector.fallback(ctx)
	if got := client.currentIssueLabels("fixture/labels", 1); len(got) != 1 || got[0] != "clickvibe:queued" {
		t.Fatalf("labels = %v, want [clickvibe:queued]", got)
	}
	writes := client.callCount("remove:fixture/labels:1:") + client.callCount("add:fixture/labels:1:")

	transitionTask(t, db, task, store.Queued, store.Running)
	setRepoEnabled(t, db, "fixture/labels", false) // disable between fallback and hint
	projector.pass(ctx)
	if got := client.callCount("remove:fixture/labels:1:") + client.callCount("add:fixture/labels:1:"); got != writes {
		t.Errorf("disabled override still issued %d extra writes on the hint pass", got-writes)
	}
	if got := client.currentIssueLabels("fixture/labels", 1); len(got) != 1 || got[0] != "clickvibe:queued" {
		t.Errorf("labels = %v, want the stale queued label untouched", got)
	}

	before := len(client.recordedCalls())
	projector.pass(ctx)
	if got := len(client.recordedCalls()); got != before {
		t.Errorf("idle pass after the live disable issued %d calls", got-before)
	}

	setRepoEnabled(t, db, "fixture/labels", true)
	projector.fallback(ctx)
	if got := client.exactCount(labelCallID("list-repo", "fixture/labels")); got != 2 {
		t.Errorf("repository list calls = %d, want one each at startup and re-enable", got)
	}
	if got := client.currentIssueLabels("fixture/labels", 1); len(got) != 1 || got[0] != "clickvibe:in-progress" {
		t.Errorf("labels after re-enable = %v, want [clickvibe:in-progress]", got)
	}
}

func TestDisabledOrUnknownRepoTasksAreSkipped(t *testing.T) {
	db, client, projector := newLabelFixture(t,
		config.Repo{Repo: "fixture/labels", Enabled: true},
		config.Repo{Repo: "fixture/off", Enabled: false},
	)
	commitTask(t, db, "fixture/off", 1, store.Queued)
	commitTask(t, db, "unmanaged/other", 2, store.Queued)
	commitTask(t, db, "fixture/labels", 3, store.Queued)

	projector.resolvePolicy(context.Background()) // bootstrap enabled policy only
	projector.pass(context.Background())
	joined := strings.Join(client.recordedCalls(), ",")
	if strings.Contains(joined, "fixture/off") || strings.Contains(joined, "unmanaged/other") {
		t.Errorf("disabled or unmanaged repos were projected: %s", joined)
	}
	if got := client.currentIssueLabels("fixture/labels", 3); len(got) != 1 {
		t.Errorf("enabled repo task not projected: %v", got)
	}
}

// ---- run loop ----

func TestRunBlockedReadCommitsProgressWithoutReplay(t *testing.T) {
	db, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	task1 := commitTask(t, db, "fixture/labels", 1, store.Queued)
	task2 := commitTask(t, db, "fixture/labels", 2, store.WaitingDeps)
	projector.HintPoll = 2 * time.Millisecond
	projector.Interval = 50 * time.Millisecond
	projector.CallTimeout = 5 * time.Second // release happens via the hold channel

	hold := client.hold(labelCallID("list-issue", "fixture/labels", "1"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		projector.Run(ctx)
	}()

	// Wait until the startup evaluation's read for issue #1 has started, then
	// commit task progress while the context-aware fake is still blocked.
	waitForCall(t, client, labelCallID("list-issue", "fixture/labels", "1"))
	transitionTask(t, db, task1, store.Queued, store.Running)

	close(hold) // release the read; committed hints drive convergence
	waitForLabels(t, client, "fixture/labels", 1, "clickvibe:in-progress")
	waitForLabels(t, client, "fixture/labels", 2, "clickvibe:queued")
	if got := client.exactCount(labelCallID("add", "fixture/labels", "1", "clickvibe:queued")); got != 0 {
		t.Errorf("issue #1 received stale queued label after the blocked read (%d adds)", got)
	}

	listsBefore := client.exactCount(labelCallID("list-issue", "fixture/labels", "1"))
	addsBefore := client.exactCount(labelCallID("add", "fixture/labels", "1", "clickvibe:in-progress"))

	// Same-target committed event for task1 must not replay; an unrelated
	// task2 transition proves passes keep running while task1 stays untouched.
	transitionTask(t, db, task1, store.Running, store.Running)
	transitionTask(t, db, task2, store.WaitingDeps, store.NeedsInput)
	waitForLabels(t, client, "fixture/labels", 2, "clickvibe:blocked")

	if got := client.exactCount(labelCallID("list-issue", "fixture/labels", "1")); got != listsBefore {
		t.Errorf("same-target event replayed the read (%d -> %d)", listsBefore, got)
	}
	if got := client.exactCount(labelCallID("add", "fixture/labels", "1", "clickvibe:in-progress")); got != addsBefore {
		t.Errorf("same-target event replayed the add (%d -> %d)", addsBefore, got)
	}
	if got := client.currentIssueLabels("fixture/labels", 1); len(got) != 1 || got[0] != "clickvibe:in-progress" {
		t.Errorf("task1 labels = %v, want untouched [clickvibe:in-progress]", got)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not join after cancellation")
	}
}

func TestCancellationAbortsPassAndStopsRun(t *testing.T) {
	db, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	commitTask(t, db, "fixture/labels", 1, store.Queued)
	commitTask(t, db, "fixture/labels", 2, store.Queued)
	projector.resolvePolicy(context.Background()) // bootstrap and policy, cursor untouched
	projector.CallTimeout = 5 * time.Second
	client.hold(labelCallID("list-issue", "fixture/labels", "1"))

	ctx, cancel := context.WithCancel(context.Background())
	passDone := make(chan struct{})
	go func() {
		defer close(passDone)
		projector.pass(ctx)
	}()
	waitForCall(t, client, labelCallID("list-issue", "fixture/labels", "1"))
	cancel()
	select {
	case <-passDone:
	case <-time.After(2 * time.Second):
		t.Fatal("pass did not observe cancellation")
	}
	if got := client.callCount("list-issue:fixture/labels:2"); got != 0 {
		t.Errorf("pass continued past cancellation (%d calls for issue #2)", got)
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	runCancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		projector.Run(runCtx)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}

func TestRuntimeJoinsLabelProjectorOnCancellation(t *testing.T) {
	db, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	projector.HintPoll = 5 * time.Millisecond
	projector.Interval = 100 * time.Millisecond
	repos := Repos{Config: config.Config{NodeID: "n",
		Repos: []config.Repo{{Repo: "fixture/labels", Enabled: true}}}, Store: db}
	rt := NewRuntime(repos)
	rt.Interval = 20 * time.Millisecond
	rt.Discover = func(context.Context, config.Repo) error { return nil }
	rt.Labels = projector

	ctx, cancel := context.WithCancel(context.Background())
	done := rt.StartOwned(ctx, ctx, nil)
	waitFor(t, "projector bootstrap", func() bool {
		return client.exactCount(labelCallID("list-repo", "fixture/labels")) == 1
	})
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("runtime did not join the label projector on cancellation")
	}
}

// ---- failure logging ----

func TestProjectorLogsBoundedRedactedSingleLineCause(t *testing.T) {
	db, client, projector := newLabelFixture(t, config.Repo{Repo: "fixture/labels", Enabled: true})
	commitTask(t, db, "fixture/labels", 1, store.Queued)
	projector.resolvePolicy(context.Background()) // bootstrap and policy, cursor untouched
	secret := "ghp_" + strings.Repeat("a1BcD2eF3gH4iJ5kL6mN7oP8qR9s", 3)
	client.errs[labelCallID("list-issue", "fixture/labels", "1")] =
		errors.New("gh: http 503\n  remote: token=" + secret + " " + strings.Repeat("tail ", 200))

	var buf bytes.Buffer
	log.SetOutput(&buf)
	prevFlags := log.Flags()
	log.SetFlags(0)
	defer func() {
		log.SetOutput(os.Stderr)
		log.SetFlags(prevFlags)
	}()
	projector.pass(context.Background())

	line := strings.TrimSpace(buf.String())
	if line == "" {
		t.Fatal("projector failure was not logged")
	}
	if strings.Count(line, "\n") != 0 {
		t.Errorf("cause log is not single-line: %q", line)
	}
	if strings.Contains(line, secret) {
		t.Errorf("cause log leaked credentials: %q", line)
	}
	if !strings.Contains(line, "http 503") || !strings.Contains(line, "fixture/labels#1") {
		t.Errorf("cause log lost the evidence or repo#number identity: %q", line)
	}
	if len([]rune(line)) > 400 {
		t.Errorf("cause log exceeded the bounded length (%d runes)", len([]rune(line)))
	}
}
