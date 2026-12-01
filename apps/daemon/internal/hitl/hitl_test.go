package hitl

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const testRepo = "example/project"

func fixture(t *testing.T, state string) (context.Context, *store.Store, store.Task) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, testRepo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, testRepo, now, []store.Task{{
		IssueKey: testRepo + "#6", Repo: testRepo, IssueNumber: 6, Title: "test task",
		State: state, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("fixture: %v, %v", tasks, err)
	}
	return ctx, db, tasks[0]
}

type fakeGitHub struct {
	posts     int
	comments  []github.Comment
	postError error
}

func (f *fakeGitHub) Actor(context.Context, config.Repo) (string, error) {
	return "daemon-bot", nil
}

func (f *fakeGitHub) Comments(_ context.Context, _ config.Repo, issue int) ([]github.Comment, error) {
	if issue != 6 {
		return nil, errors.New("comments requested against the wrong issue")
	}
	return append([]github.Comment(nil), f.comments...), nil
}

func (f *fakeGitHub) PostComment(_ context.Context, _ config.Repo, issue int, body string) (github.Comment, error) {
	if issue != 6 {
		return github.Comment{}, errors.New("comment posted against the wrong issue")
	}
	f.posts++
	comment := github.Comment{
		ID: 10, Author: "daemon-bot", Body: body, CreatedAt: time.Unix(1, 0).UTC(),
	}
	f.comments = append(f.comments, comment)
	return comment, f.postError
}

func repoResolver(channels ...string) func(context.Context, string) (config.Repo, error) {
	return func(_ context.Context, ref string) (config.Repo, error) {
		return config.Repo{
			Repo: ref, Enabled: true, FeedbackChannels: channels,
			AuthorizedResponders: []string{"maintainer", "daemon-bot"},
		}, nil
	}
}

func TestGitHubFallbackRecoversUnknownCommentAndConsumesWhitelistedReply(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	control := ControlAPI{Store: db}
	if err := control.Notify(ctx, store.Attention{Kind: KindNeedsInput, Prompt: "What behavior is desired?"}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{postError: context.DeadlineExceeded}
	poller := &Poller{
		Store: db, GitHub: fake, Resolve: repoResolver(ChannelControlAPI, ChannelGitHubComment),
	}
	if err := poller.Tick(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first tick error = %v", err)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || attention.ExternalRefs[commentRef] != "attempted" {
		t.Fatalf("pending comment not recorded: %+v, err = %v", attention, err)
	}

	sameSecond := fake.comments[0].CreatedAt
	fake.comments = append(fake.comments,
		github.Comment{ID: 15, Author: "Maintainer", Body: "accepted answer", CreatedAt: sameSecond},
		github.Comment{ID: 12, Author: "intruder", Body: "wrong reply", CreatedAt: sameSecond},
		github.Comment{ID: 9, Author: "Maintainer", Body: "old reply", CreatedAt: sameSecond},
		github.Comment{ID: 13, Author: "DAEMON-BOT", Body: "self-loop attempt", CreatedAt: sameSecond},
		github.Comment{ID: 14, Author: "Maintainer", Body: "stale reply\n<!-- clickvibe:attention id=999 rev=1 kind=needs_input -->", CreatedAt: sameSecond},
	)
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.posts != 1 || len(fake.comments) != 6 {
		t.Fatalf("unexpected number of comment writes: %d", fake.posts)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Queued || got.ReplyText != "accepted answer" {
		t.Fatalf("unexpected response: %+v, %v", got, err)
	}
	var channel, ref string
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.QueryRow(`SELECT resolved_by_channel,json_extract(external_refs_json,'$.github_comment')
			FROM attentions WHERE id=? AND status='resolved'`, attention.ID).Scan(&channel, &ref)
	}); err != nil || channel != ChannelGitHubComment || ref != "10" {
		t.Fatalf("missing settlement facts: channel=%q ref=%q error=%v", channel, ref, err)
	}
}

func TestFeedbackChannelsRaceThroughSingleAttention(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindNeedsInput, Prompt: "Which option?"}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{}
	poller := &Poller{
		Store: db, GitHub: fake, APIEnabled: true,
		Resolve: repoResolver(ChannelControlAPI, ChannelGitHubComment),
	}
	if err := poller.Tick(ctx); err != nil || fake.posts != 0 {
		t.Fatalf("control API preference: posts %d, err %v", fake.posts, err)
	}
	poller.Resolve = repoResolver(ChannelGitHubComment, ChannelControlAPI)
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("GitHub preference: posts %d, err %v", fake.posts, err)
	}
	fake.comments = append(fake.comments, github.Comment{
		ID: 11, Author: "maintainer", Body: "github answer", CreatedAt: fake.comments[0].CreatedAt,
	})
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	var apiErr, ghErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-barrier
		apiErr = db.Change(ctx, func(tx *store.Tx) error {
			_, err := Apply(ctx, tx, task.ID, "reply", ChannelControlAPI, []byte(`{"text":"api answer"}`))
			return err
		})
	}()
	go func() {
		defer wg.Done()
		<-barrier
		ghErr = poller.Tick(ctx)
	}()
	close(barrier)
	wg.Wait()
	if (apiErr != nil && !errors.Is(apiErr, store.ErrConflict)) || ghErr != nil {
		t.Fatalf("unexpected race errors: api=%v github=%v", apiErr, ghErr)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Queued || got.Revision != 3 {
		t.Fatalf("expected one advancement: %+v, %v", got, err)
	}
	if (apiErr == nil && got.ReplyText != "api answer") || (apiErr != nil && got.ReplyText != "github answer") {
		t.Fatalf("task reply does not match first transaction: answer=%q api=%v", got.ReplyText, apiErr)
	}
}

func TestGitHubFeedbackRetiresApprovalAndRequeuesTheOriginalLead(t *testing.T) {
	ctx, db, task := fixture(t, store.Reviewing)
	task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PRNumber, task.Branch = 17, "clickvibe/issue-6"
		task.LeadSessionID, task.ReviewedSHA, task.ApprovedSHA = "lead-previous", "old-head", "old-head"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReadyToMerge, Prompt: "Approve?"}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(ChannelGitHubComment)}
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("ask for approval: %v posts=%d", err, fake.posts)
	}
	fake.comments = append(fake.comments,
		github.Comment{ID: 11, Author: "maintainer", Body: "Update the wording.", CreatedAt: fake.comments[0].CreatedAt},
		github.Comment{ID: 12, Author: "maintainer", Body: "/approve", CreatedAt: fake.comments[0].CreatedAt})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Queued || got.ResumeState != store.Running ||
		got.LeadSessionID != task.LeadSessionID || got.PRNumber != task.PRNumber ||
		got.Branch != task.Branch || got.ReviewedSHA != "" || got.ApprovedSHA != "" ||
		len(got.Steering) != 1 || got.Steering[0] != "Update the wording." {
		t.Fatalf("unexpected rework: %+v err=%v", got, err)
	}
	if _, err := db.OpenAttention(ctx, got.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("old approval attention is still active: %v", err)
	}
}

func TestRecoveryRetainsIndeterminateWriteForReconciliation(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PendingEffect = "merge:expected-head"
		task.ApprovedSHA = "expected-head"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired, Prompt: "Check the remote result."}, task); err != nil {
		t.Fatal(err)
	}
	var updated store.Task
	if err := db.Change(ctx, func(tx *store.Tx) error {
		var err error
		updated, err = Apply(ctx, tx, task.ID, "resolve_unmerged", ChannelControlAPI, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if updated.State != store.Queued || updated.ResumeState != store.Merging ||
		updated.PendingEffect != "merge:expected-head" || updated.ReconcileAction != "resolve_unmerged" ||
		updated.ApprovedSHA != "expected-head" {
		t.Fatalf("lost recovery evidence: %+v", updated)
	}
}
