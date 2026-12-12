package hitl

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// waitNoticeFixture parks one task of the shared test repo on a waitable
// failure and fires the episode's once-per-episode informational notice, so
// only the GitHub delivery of that notice remains.
func waitNoticeFixture(t *testing.T, failedAt time.Time) (context.Context, *store.Store, string, store.Task) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "wait-notice.sqlite")
	db, err := store.Open(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, testRepo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, testRepo, now, []store.Task{{
		IssueKey: testRepo + "#6", Repo: testRepo, IssueNumber: 6, Title: "waiting task",
		State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	// A park interrupts an active attempt: claim the fresh task first, park
	// with a due-instant far in the future, then fire the notice horizon.
	claimed, ok, err := db.Claim(ctx, 1, []string{testRepo})
	if err != nil || !ok {
		t.Fatalf("claim fixture task: %t (%v)", ok, err)
	}
	parked, err := db.ParkExternalWait(ctx, claimed, store.ExternalWaitPark{
		Class: store.WaitClassWaitable, CauseKey: "transfer reset",
		Reason:   "fetch: connection was reset",
		FailedAt: failedAt, NextAttempt: now.Add(time.Hour),
		ResumePhase: store.Running, ResumeAction: reconcile.Resume,
	})
	if err != nil {
		t.Fatalf("park fixture task: %v", err)
	}
	if noticed, err := db.NoticeDueExternalWaits(ctx, now, time.Hour); err != nil || len(noticed) != 1 {
		t.Fatalf("notice fixture: %+v (%v)", noticed, err)
	}
	fresh, err := db.Task(ctx, parked.ID)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, db, path, fresh
}

func waitNoticeExpectedMarker(task store.Task, failedAt time.Time) string {
	return fmt.Sprintf("%stask=%s failed=%d -->", waitNoticeMarkerPrefix, task.ID, failedAt.UnixNano())
}

// waitNoticeDeliveryState reads the episode's persisted GitHub delivery
// state back.
func waitNoticeDeliveryState(t *testing.T, db *store.Store, taskID string) string {
	t.Helper()
	task, err := db.Task(t.Context(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.WaitEpisode == nil {
		return ""
	}
	return task.WaitEpisode.NoticeGithub
}

// The qualifying episode publishes exactly one informational comment: the
// body carries issue, phase, elapsed wait, attempts and the scheduled next
// attempt, closes with the no-action statement, invites no reply, names no
// commands and ends with the reserved marker; a settled delivery never
// repeats across further passes or a restart.
func TestGitHubWaitNoticePublishesOncePerEpisode(t *testing.T) {
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	ctx, db, path, parked := waitNoticeFixture(t, failedAt)
	host := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}

	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("first tick: %v", err)
	}
	if host.posts != 1 {
		t.Fatalf("first tick posts = %d, want 1", host.posts)
	}
	body := host.comments[0].Body
	marker := waitNoticeExpectedMarker(parked, failedAt)
	for _, want := range []string{
		"#6", "Development", "fetch: connection was reset", "elapsed ", "Attempts: 1",
		"Next attempt: ", "No action is needed", marker,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("notice body %q misses %q", body, want)
		}
	}
	if strings.Contains(strings.ToLower(body), "reply") || strings.Contains(body, "/resume") ||
		strings.Contains(body, "/cancel") || strings.Contains(body, "@") {
		t.Fatalf("notice body must invite no reply and name no commands: %q", body)
	}
	trimmed := strings.TrimSpace(body)
	if lastLine := trimmed[strings.LastIndex(trimmed, "\n")+1:]; lastLine != marker {
		t.Fatalf("notice body must end with the marker line: %q", lastLine)
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != "10" {
		t.Fatalf("delivery state = %q, want the posted comment id 10", got)
	}

	// Repeated passes and a restart stay silent: the settled state persists.
	for i := 0; i < 2; i++ {
		if err := poller.Tick(ctx); err != nil {
			t.Fatalf("repeat tick %d: %v", i, err)
		}
	}
	if host.posts != 1 {
		t.Fatalf("repeat ticks posted again: %d", host.posts)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// The restart reopens the same database: the settled delivery state
	// persists, and a fresh host proves the silence comes from the persisted
	// delivery identity, not memory.
	reopened, err := store.Open(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	// The reopened database carries the settled state; a fresh host proves
	// the silence comes from the persisted delivery identity, not memory.
	restartedHost := &fakeGitHub{}
	restarted := &Poller{Store: reopened, GitHub: restartedHost, Resolve: repoResolver(true)}
	if err := restarted.Tick(ctx); err != nil {
		t.Fatalf("restarted tick: %v", err)
	}
	if restartedHost.posts != 0 {
		t.Fatalf("restart re-published the notice: %d posts", restartedHost.posts)
	}
}

// A repository without github_comment_feedback never receives the notice;
// enabling the channel mid-episode lets the pending notice publish once.
func TestGitHubWaitNoticeDisabledRepoStaysPending(t *testing.T) {
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	ctx, db, _, parked := waitNoticeFixture(t, failedAt)
	host := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(false)}

	for i := 0; i < 3; i++ {
		if err := poller.Tick(ctx); err != nil {
			t.Fatalf("disabled tick %d: %v", i, err)
		}
	}
	if host.posts != 0 {
		t.Fatalf("disabled repo received %d posts", host.posts)
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != "" {
		t.Fatalf("disabled repo advanced the delivery state to %q", got)
	}

	poller.Resolve = repoResolver(true)
	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("enabled tick: %v", err)
	}
	if host.posts != 1 {
		t.Fatalf("enabled repo posts = %d, want exactly 1", host.posts)
	}
}

// A POST whose outcome stayed unknown is reconciled through the marker
// read-back: when GitHub actually accepted the comment, the next pass
// settles on the found marker and never posts a duplicate.
func TestGitHubWaitNoticeUnknownOutcomeSettlesWithoutDuplicate(t *testing.T) {
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	ctx, db, _, parked := waitNoticeFixture(t, failedAt)
	// The fake appends the comment before returning the error: exactly the
	// "GitHub accepted, the daemon lost the response" window.
	host := &fakeGitHub{postError: errors.New("gh: connection reset while reading the response")}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}

	if err := poller.Tick(ctx); err == nil {
		t.Fatal("the unknown post outcome must surface as an error")
	}
	if host.posts != 1 {
		t.Fatalf("failed posts = %d, want the single attempt", host.posts)
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != store.WaitNoticeGithubAttempted {
		t.Fatalf("delivery state = %q, want attempted", got)
	}

	host.postError = nil
	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("reconcile tick: %v", err)
	}
	if host.posts != 1 {
		t.Fatalf("reconcile posted again: %d posts, want the read-back settle only", host.posts)
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != "10" {
		t.Fatalf("delivery state = %q, want the found comment id 10", got)
	}
	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("settled tick: %v", err)
	}
	if host.posts != 1 {
		t.Fatalf("settled tick posted again: %d posts", host.posts)
	}
}

// A POST proven absent over the complete read-back replays exactly once;
// the replay still answers the live gates, so an episode that recovered
// between the read-back and the write never publishes a stale notice.
func TestGitHubWaitNoticeReplaysOnceAfterProvenAbsence(t *testing.T) {
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	ctx, db, path, parked := waitNoticeFixture(t, failedAt)
	host := &fakeGitHub{postError: errors.New("gh: connection reset while posting")}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}

	if err := poller.Tick(ctx); err == nil {
		t.Fatal("the failed post must surface as an error")
	}
	// The remote never received the comment: drop what the fake recorded.
	host.comments = nil
	host.postError = nil
	// The unknown attempt survives the restart: the reopened database still
	// selects the episode for reconciliation, and the read-back replays
	// exactly once.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path, 20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	poller = &Poller{Store: reopened, GitHub: host, Resolve: repoResolver(true)}

	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("replay tick: %v", err)
	}
	if host.posts != 2 {
		t.Fatalf("posts = %d, want the failed attempt plus exactly one replay", host.posts)
	}
	if got := waitNoticeDeliveryState(t, reopened, parked.ID); got != "10" {
		t.Fatalf("delivery state = %q, want the replayed comment id 10", got)
	}
	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("settled tick: %v", err)
	}
	if host.posts != 2 {
		t.Fatalf("settled tick posted again: %d posts", host.posts)
	}

	// A recovery confirmed after an unknown attempt stops the delivery:
	// no replay, no error, and the possibly-landed comment is never
	// re-published.
	failedAt2 := time.Now().UTC().Add(-2 * time.Hour)
	_, db2, _, parked2 := waitNoticeFixture(t, failedAt2)
	host2 := &fakeGitHub{postError: errors.New("gh: connection reset while posting")}
	poller2 := &Poller{Store: db2, GitHub: host2, Resolve: repoResolver(true)}
	if err := poller2.Tick(ctx); err == nil {
		t.Fatal("the failed post must surface as an error")
	}
	// Proven progress: the due admission succeeds and the attempt clears
	// the episode, exactly the automatic recovery path.
	if _, err := db2.RetryExternalWait(ctx, parked2.ID, time.Now().UTC()); err != nil {
		t.Fatalf("retry now: %v", err)
	}
	admitted, ok, err := db2.Claim(ctx, 1, []string{testRepo})
	if err != nil || !ok || admitted.ID != parked2.ID {
		t.Fatalf("recovery admission: %t (%v)", ok, err)
	}
	if _, err := db2.ClearWaitEpisode(ctx, admitted); err != nil {
		t.Fatalf("proven progress clears the episode: %v", err)
	}
	host2.postError = nil
	if err := poller2.Tick(ctx); err != nil {
		t.Fatalf("post-recovery tick: %v", err)
	}
	if host2.posts != 1 {
		t.Fatalf("post-recovery posts = %d, want the silent unknown attempt only", host2.posts)
	}
}

// A definitive deterministic refusal parks the delivery permanently: the
// failure is reported once with its phase and redacted cause, and no later
// pass retries the write.
func TestGitHubWaitNoticeDeterministicRefusalParks(t *testing.T) {
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	ctx, db, _, parked := waitNoticeFixture(t, failedAt)
	host := &fakeGitHub{postError: gitexec.WithFailureClass(
		errors.New("gh: HTTP 422: issue is locked"), gitexec.FailureDeterministic)}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}

	if err := poller.Tick(ctx); err == nil {
		t.Fatal("the deterministic refusal must surface as an error")
	}
	if host.posts != 1 {
		t.Fatalf("refused posts = %d, want the single attempt", host.posts)
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != store.WaitNoticeGithubRefused {
		t.Fatalf("delivery state = %q, want refused", got)
	}
	host.postError = nil
	for i := 0; i < 2; i++ {
		if err := poller.Tick(ctx); err != nil {
			t.Fatalf("post-refusal tick %d: %v", i, err)
		}
	}
	if host.posts != 1 {
		t.Fatalf("post-refusal posts = %d, want no retry", host.posts)
	}
}

// An attempt in progress has no scheduled next attempt: the notice says so
// instead of rendering an instant, and the episode's surviving state still
// delivers once.
func TestGitHubWaitNoticeMidAttemptReportsNoSchedule(t *testing.T) {
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	ctx, db, _, parked := waitNoticeFixture(t, failedAt)
	// Cross the due gate before the delivery pass: the admission consumes
	// the parked overlay while the episode keeps the fired notice.
	if _, err := db.RetryExternalWait(ctx, parked.ID, time.Now().UTC()); err != nil {
		t.Fatalf("retry now: %v", err)
	}
	admitted, ok, err := db.Claim(ctx, 1, []string{testRepo})
	if err != nil || !ok || admitted.ID != parked.ID || admitted.ExternalWait != nil {
		t.Fatalf("mid-attempt admission: %t (%v)", ok, err)
	}
	host := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}
	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("mid-attempt tick: %v", err)
	}
	if host.posts != 1 {
		t.Fatalf("mid-attempt posts = %d, want 1", host.posts)
	}
	body := host.comments[0].Body
	if !strings.Contains(body, "currently in progress") || strings.Contains(body, "Next attempt: 2") {
		t.Fatalf("mid-attempt body must explain the in-progress attempt: %q", body)
	}
}

// The published notice is never reply prose: the daemon ignores its own
// comment, and a responder quote that embeds the reserved marker is not
// feedback either.
func TestGitHubWaitNoticeIsNeverFeedbackProse(t *testing.T) {
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	ctx, db, _, parked := waitNoticeFixture(t, failedAt)
	host := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}
	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("publish tick: %v", err)
	}
	marker := waitNoticeExpectedMarker(parked, failedAt)

	// A responder quote-reply carries the whole notice, marker included.
	host.comments = append(host.comments, github.Comment{
		ID: 11, Author: "maintainer", CreatedAt: time.Now().UTC(),
		Body: "> 🤖 ClickVibe — external wait in progress\n> No action is needed\n\n" + marker + "\n\nthanks for the update",
	})
	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("quote tick: %v", err)
	}
	messages, err := db.PendingActorMessages(ctx, parked.ID, store.LeadActorID(parked.ID))
	if err != nil || len(messages) != 0 {
		t.Fatalf("quoted notice became feedback: %d messages (%v)", len(messages), err)
	}
	all, err := db.GitHubTaskCommentReceipts(ctx, parked.ID)
	if err != nil || len(all) != 0 {
		t.Fatalf("reserved notice comments were consumed: %v (%v)", all, err)
	}
	if host.posts != 1 {
		t.Fatalf("feedback pass posted: %d posts", host.posts)
	}
}

// Waiting versus deterministic reconcile: a parked wait produces no
// attention and no publication beyond its own notice — no "paused for
// reconciliation" comment — while the notice pass never selects an episode
// whose informational notice has not fired.
func TestParkedWaitProducesNoReconcileAttentionOrAudit(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "no-attention.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, testRepo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, testRepo, now, []store.Task{{
		IssueKey: testRepo + "#6", Repo: testRepo, IssueNumber: 6, Title: "waiting task",
		State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := db.Claim(ctx, 1, []string{testRepo})
	if err != nil || !ok {
		t.Fatalf("claim fixture task: %t (%v)", ok, err)
	}
	if _, err := db.ParkExternalWait(ctx, claimed, store.ExternalWaitPark{
		Class: store.WaitClassWaitable, CauseKey: "transfer reset",
		Reason:   "fetch: connection was reset",
		FailedAt: now.Add(-30 * time.Minute), NextAttempt: now.Add(time.Hour),
		ResumePhase: store.Running, ResumeAction: reconcile.Resume,
	}); err != nil {
		t.Fatalf("park fixture task: %v", err)
	}

	host := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}
	// The informational notice has not fired yet: nothing publishes, and no
	// attention exists to route the parked wait anywhere.
	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("pre-notice tick: %v", err)
	}
	if host.posts != 0 {
		t.Fatalf("pre-notice posts = %d, want silence", host.posts)
	}
	open, err := db.OpenAttentions(ctx)
	if err != nil || len(open) != 0 {
		t.Fatalf("parked wait produced attentions: %+v (%v)", open, err)
	}
	// Firing the notice publishes exactly the informational comment. The
	// horizon is evaluated at a pinned later instant: the park happened
	// deliberately before the episode's notice hour.
	noticed, err := db.NoticeDueExternalWaits(ctx, now.Add(2*time.Hour), time.Hour)
	if err != nil || len(noticed) != 1 {
		t.Fatalf("notice fixture: %+v (%v)", noticed, err)
	}
	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("noticed tick: %v", err)
	}
	if host.posts != 1 {
		t.Fatalf("noticed posts = %d, want exactly the informational comment", host.posts)
	}
	body := host.comments[0].Body
	if strings.Contains(strings.ToLower(body), "paused for reconciliation") ||
		strings.Contains(body, "Check the pending operation") {
		t.Fatalf("the wait published a pause comment: %q", body)
	}
	open, err = db.OpenAttentions(ctx)
	if err != nil || len(open) != 0 {
		t.Fatalf("noticed wait produced attentions: %+v (%v)", open, err)
	}
}

// flipResolver counts Resolve calls and hands out the caller's snapshots in
// order, so a repository gate can flip deterministically between the pass
// start and the post-lookup re-check.
func flipResolver(t *testing.T, snapshots ...config.Repo) func(context.Context, string) (config.Repo, error) {
	t.Helper()
	var calls int
	return func(_ context.Context, ref string) (config.Repo, error) {
		snapshot := snapshots[min(calls, len(snapshots)-1)]
		calls++
		snapshot.Repo = ref
		return snapshot, nil
	}
}

func enabledRepo() config.Repo {
	return config.Repo{Enabled: true, GitHubCommentFeedback: true,
		AuthorizedResponders: []string{"maintainer", "daemon-bot"}}
}

// Stale writes are suppressed on every path: an episode that ends during
// the slow lookup or before the send never publishes, a read failure before
// the send fails closed with a named redacted diagnostic, and an episode
// that already ended before the pass leaves nothing selected. The replay
// claim is never spent by a suppressed write.
func TestGitHubWaitNoticeSuppressesStaleWrites(t *testing.T) {
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	ctx, db, _, parked := waitNoticeFixture(t, failedAt)
	host := &fakeGitHub{dropFailedPost: true, postError: errors.New("gh: connection reset while posting")}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}
	if err := poller.Tick(ctx); err == nil {
		t.Fatal("the ambiguous initial write must surface as an error")
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != store.WaitNoticeGithubAttempted {
		t.Fatalf("delivery state = %q, want attempted", got)
	}

	// The episode ends inside the slow read-back window: absence is proven,
	// but the fresh re-read before the send finds the episode gone and
	// suppresses the replay without spending its claim.
	host.onComments = func() {
		current, err := db.Task(ctx, parked.ID)
		if err == nil && current.WaitEpisode != nil {
			current.ExternalWait = nil
			current.WaitDue = time.Time{}
			current.WaitEpisode = nil
			if err := db.Change(ctx, func(tx *store.Tx) error { return tx.SaveTask(&current) }); err != nil {
				t.Errorf("end episode during lookup: %v", err)
			}
		}
	}
	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("ended-during-lookup tick: %v", err)
	}
	if host.posts != 1 {
		t.Fatalf("posts = %d, want the ambiguous initial write only", host.posts)
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != "" {
		t.Fatalf("delivery state = %q, want the cleared episode", got)
	}

	// A read failure before the send fails closed: the fresh re-read after
	// an accepted-looking lookup errors and no write is issued, with the
	// phase named in a redacted single-line diagnostic.
	failedAt2 := time.Now().UTC().Add(-2 * time.Hour)
	ctx2, db2, path2, parked2 := waitNoticeFixture(t, failedAt2)
	host2 := &fakeGitHub{dropFailedPost: true, postError: errors.New("gh: connection reset while posting")}
	poller2 := &Poller{Store: db2, GitHub: host2, Resolve: repoResolver(true)}
	if err := poller2.Tick(ctx2); err == nil {
		t.Fatal("the ambiguous initial write must surface as an error")
	}
	host2.onComments = func() { _ = db2.Close() }
	err2 := poller2.Tick(ctx2)
	if err2 == nil {
		t.Fatal("the failed fresh re-read must surface as an error")
	}
	if !strings.Contains(err2.Error(), "re-read task before GitHub wait notice replay") {
		t.Fatalf("read failure must name its phase: %v", err2)
	}
	if host2.posts != 1 {
		t.Fatalf("posts = %d, want no write past the failed re-read", host2.posts)
	}
	// The fixture store is closed by the injected read failure: reopen the
	// same database to read the persisted delivery state back.
	reopened, err := store.Open(path2, 20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if got := waitNoticeDeliveryState(t, reopened, parked2.ID); got != store.WaitNoticeGithubAttempted {
		t.Fatalf("delivery state = %q, want attempted with the replay unspent", got)
	}

	// An episode that already ended before any pass selects nothing.
	failedAt3 := time.Now().UTC().Add(-2 * time.Hour)
	ctx3, db3, _, parked3 := waitNoticeFixture(t, failedAt3)
	host3 := &fakeGitHub{}
	poller3 := &Poller{Store: db3, GitHub: host3, Resolve: repoResolver(true)}
	if _, err := db3.RetryExternalWait(ctx3, parked3.ID, time.Now().UTC()); err != nil {
		t.Fatalf("retry now: %v", err)
	}
	admitted, ok, err := db3.Claim(ctx3, 1, []string{testRepo})
	if err != nil || !ok || admitted.ID != parked3.ID {
		t.Fatalf("recovery admission: %t (%v)", ok, err)
	}
	if _, err := db3.ClearWaitEpisode(ctx3, admitted); err != nil {
		t.Fatalf("proven progress clears the episode: %v", err)
	}
	if err := poller3.Tick(ctx3); err != nil {
		t.Fatalf("ended-before-send tick: %v", err)
	}
	if host3.posts != 0 {
		t.Fatalf("posts = %d, want silence for the ended episode", host3.posts)
	}
}

// The repository enable/feedback/identity gate is re-checked live after the
// slow comment read-back and before the replay send: a channel disabled
// during the lookup suspends the replay without spending its claim, and the
// notice publishes once the gate holds again.
func TestGitHubWaitNoticeGateChangeDuringLookupSuspendsReplay(t *testing.T) {
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	ctx, db, _, parked := waitNoticeFixture(t, failedAt)
	host := &fakeGitHub{dropFailedPost: true, postError: errors.New("gh: connection reset while posting")}
	// Resolve order across the two ticks: pass-start (enabled), the
	// ambiguous initial write; then pass-start (enabled), read-back, the
	// post-lookup re-check (disabled).
	resolver := flipResolver(t, enabledRepo(), enabledRepo(), config.Repo{Enabled: true})
	poller := &Poller{Store: db, GitHub: host, Resolve: resolver}
	if err := poller.Tick(ctx); err == nil {
		t.Fatal("the ambiguous initial write must surface as an error")
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != store.WaitNoticeGithubAttempted {
		t.Fatalf("delivery state = %q, want attempted", got)
	}

	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("gate-flip tick: %v", err)
	}
	if host.posts != 1 {
		t.Fatalf("posts = %d, want no replay past the flipped gate", host.posts)
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != store.WaitNoticeGithubAttempted {
		t.Fatalf("delivery state = %q, want attempted with the replay claim unspent", got)
	}

	// The gate holding again completes the cycle: proven absence, live
	// gates, one claimed replay, settled.
	host.postError = nil
	host.dropFailedPost = false
	poller.Resolve = repoResolver(true)
	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("re-enabled tick: %v", err)
	}
	if host.posts != 2 {
		t.Fatalf("posts = %d, want the single authorized replay", host.posts)
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != "10" {
		t.Fatalf("delivery state = %q, want the replayed comment id 10", got)
	}
}

// The replay write budget is one: a second ambiguous failure leaves the
// claimed replay unsettled, the next conclusive read-back parks the
// delivery without any further POST, and repeated empty or failed reads
// never authorize another write.
func TestGitHubWaitNoticeSecondAmbiguousWriteParks(t *testing.T) {
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	ctx, db, _, parked := waitNoticeFixture(t, failedAt)
	host := &fakeGitHub{dropFailedPost: true, postError: errors.New("gh: connection reset while posting")}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}

	// The initial write and the single authorized replay both end
	// ambiguously; the remote never accepted either.
	for i := 0; i < 2; i++ {
		if err := poller.Tick(ctx); err == nil {
			t.Fatalf("ambiguous write tick %d: want an error", i)
		}
	}
	if host.posts != 2 {
		t.Fatalf("posts = %d, want the initial write plus the one replay", host.posts)
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != store.WaitNoticeGithubReplaying {
		t.Fatalf("delivery state = %q, want replaying", got)
	}

	// The replay is reconciled by read-back only: conclusive absence parks
	// the delivery without issuing further POSTs, and later empty reads
	// never select the parked episode again.
	host.postError = nil
	if err := poller.Tick(ctx); err != nil {
		t.Fatalf("park tick: %v", err)
	}
	if host.posts != 2 {
		t.Fatalf("posts = %d, want the replay reconciliation to stay read-only", host.posts)
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != store.WaitNoticeGithubParked {
		t.Fatalf("delivery state = %q, want parked", got)
	}
	for i := 0; i < 2; i++ {
		if err := poller.Tick(ctx); err != nil {
			t.Fatalf("post-park tick %d: %v", i, err)
		}
	}
	if host.posts != 2 {
		t.Fatalf("post-park posts = %d, want the parked delivery to stay silent", host.posts)
	}

	// Failed reads after the unresolved replay keep the pure-read-only
	// pause: no POST is issued and the delivery stays open for a later
	// conclusive read.
	failedAt2 := time.Now().UTC().Add(-2 * time.Hour)
	ctx2, db2, _, parked2 := waitNoticeFixture(t, failedAt2)
	host2 := &fakeGitHub{dropFailedPost: true, postError: errors.New("gh: connection reset while posting")}
	poller2 := &Poller{Store: db2, GitHub: host2, Resolve: repoResolver(true)}
	for i := 0; i < 2; i++ {
		if err := poller2.Tick(ctx2); err == nil {
			t.Fatalf("ambiguous write tick %d: want an error", i)
		}
	}
	host2.postError = nil
	host2.commentsError = errors.New("gh: connection reset while listing comments")
	if err := poller2.Tick(ctx2); err == nil {
		t.Fatal("the inconclusive read must surface as an error")
	}
	if host2.posts != 2 {
		t.Fatalf("posts = %d, want no write past the inconclusive read", host2.posts)
	}
	if got := waitNoticeDeliveryState(t, db2, parked2.ID); got != store.WaitNoticeGithubReplaying {
		t.Fatalf("delivery state = %q, want the read-only replaying pause", got)
	}
	host2.commentsError = nil
	if err := poller2.Tick(ctx2); err != nil {
		t.Fatalf("park tick: %v", err)
	}
	if host2.posts != 2 {
		t.Fatalf("posts = %d, want the conclusive absence to park without a write", host2.posts)
	}
	if got := waitNoticeDeliveryState(t, db2, parked2.ID); got != store.WaitNoticeGithubParked {
		t.Fatalf("delivery state = %q, want parked", got)
	}
}

// A feedback response-poll failure does not suppress the informational
// pass: both errors are joined, and an eligible notice still publishes.
func TestGitHubWaitNoticeRunsDespiteResponsePollError(t *testing.T) {
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	ctx, db, _, parked := waitNoticeFixture(t, failedAt)
	// An active task on another issue makes the response poll fail against
	// the issue-guarded fake, independently of the notice delivery.
	now := time.Now().UTC()
	if err := db.CommitDiscovery(ctx, testRepo, now.Add(time.Minute), []store.Task{{
		IssueKey: testRepo + "#7", Repo: testRepo, IssueNumber: 7, Title: "active task",
		State: store.Queued, CreatedAt: now.Add(time.Minute),
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{Repo: testRepo})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.IssueNumber != 7 {
			continue
		}
		task.State = store.Running
		if err := db.Change(ctx, func(tx *store.Tx) error { return tx.SaveTask(&task) }); err != nil {
			t.Fatal(err)
		}
	}

	host := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: host, Resolve: repoResolver(true)}
	tickErr := poller.Tick(ctx)
	if tickErr == nil {
		t.Fatal("the response-poll failure must surface as an error")
	}
	if !strings.Contains(tickErr.Error(), "GitHub active task feedback") {
		t.Fatalf("joined error must keep the poll failure: %v", tickErr)
	}
	if host.posts != 1 {
		t.Fatalf("posts = %d, want the eligible notice despite the poll error", host.posts)
	}
	if got := waitNoticeDeliveryState(t, db, parked.ID); got != "10" {
		t.Fatalf("delivery state = %q, want the posted comment id 10", got)
	}
}
