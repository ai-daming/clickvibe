package hitl

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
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
	mu             sync.Mutex
	posts          int
	commentFetches int
	comments       []github.Comment
	postError      error
	// dropOnError models an uncertain POST that GitHub never accepted: the
	// call fails and no comment shows up in the issue thread.
	dropOnError bool
}

func (f *fakeGitHub) Actor(context.Context, config.Repo) (string, error) {
	return "daemon-bot", nil
}

func (f *fakeGitHub) Comments(_ context.Context, _ config.Repo, issue int) ([]github.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commentFetches++
	if issue != 6 {
		return nil, errors.New("comments requested against the wrong issue")
	}
	return append([]github.Comment(nil), f.comments...), nil
}

func (f *fakeGitHub) PostComment(_ context.Context, _ config.Repo, issue int, body string) (github.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if issue != 6 {
		return github.Comment{}, errors.New("comment posted against the wrong issue")
	}
	f.posts++
	comment := github.Comment{
		ID: 10, Author: "daemon-bot", Body: body, CreatedAt: time.Unix(1, 0).UTC(),
	}
	if f.postError != nil && f.dropOnError {
		// Uncertain outcome with the write not accepted: the claim stays, no
		// comment ever appears.
		return github.Comment{}, f.postError
	}
	f.comments = append(f.comments, comment)
	return comment, f.postError
}

func repoResolver(commentFeedback bool) func(context.Context, string) (config.Repo, error) {
	return func(_ context.Context, ref string) (config.Repo, error) {
		return config.Repo{
			Repo: ref, Enabled: true, GitHubCommentFeedback: commentFeedback,
			AuthorizedResponders: []string{"maintainer", "daemon-bot"},
		}, nil
	}
}

func openReconcileAttention(t *testing.T, pendingEffect string) (context.Context, *store.Store, store.Task, *fakeGitHub, *Poller) {
	t.Helper()
	ctx, db, task := fixture(t, store.Merging)
	task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PendingEffect = pendingEffect
		task.ReviewedSHA = "abc123"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired, Prompt: "Check the remote result before resuming."}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
	return ctx, db, task, fake, poller
}

func TestGitHubReconcilePromptOffersResolveUnmergedOnlyForPendingMerge(t *testing.T) {
	for _, tc := range []struct {
		name          string
		pendingEffect string
		wantUnmerged  bool
	}{
		{name: "pending merge effect offers both commands", pendingEffect: "merge:abc123", wantUnmerged: true},
		{name: "pending push effect offers resume only", pendingEffect: "push:abc123"},
		{name: "no pending effect offers resume only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db, task, fake, poller := openReconcileAttention(t, tc.pendingEffect)
			if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
				t.Fatalf("reconcile prompt not posted: err=%v posts=%d", err, fake.posts)
			}
			body := fake.comments[0].Body
			if !strings.Contains(body, "`/resume`") {
				t.Fatalf("reconcile prompt must always offer /resume: %q", body)
			}
			if got := strings.Contains(body, "`/resolve-unmerged`"); got != tc.wantUnmerged {
				t.Fatalf("prompt offers /resolve-unmerged = %v, want %v: %q", got, tc.wantUnmerged, body)
			}
			if got, err := db.Task(ctx, task.ID); err != nil || got.State != store.Reconcile {
				t.Fatalf("prompting must not advance a reconciling task: %+v err=%v", got, err)
			}
		})
	}
}

func TestGitHubReconcileCommandsStillParse(t *testing.T) {
	t.Run("resolve-unmerged with pending merge effect", func(t *testing.T) {
		ctx, db, task, fake, poller := openReconcileAttention(t, "merge:abc123")
		if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
			t.Fatalf("reconcile prompt not posted: err=%v posts=%d", err, fake.posts)
		}
		fake.comments = append(fake.comments, github.Comment{
			ID: 11, Author: "maintainer", Body: "/resolve-unmerged", CreatedAt: fake.comments[0].CreatedAt,
		})
		if err := poller.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := db.Task(ctx, task.ID)
		if err != nil || got.State != store.Queued || got.ResumeState != store.Merging ||
			got.ReconcileAction != "resolve_unmerged" || got.PendingEffect != "merge:abc123" ||
			got.ReconcileReason != "" {
			t.Fatalf("/resolve-unmerged did not parse: %+v err=%v", got, err)
		}
		if _, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("reconcile attention is still open: %v", err)
		}
	})
	t.Run("resume with pending push effect", func(t *testing.T) {
		ctx, db, task, fake, poller := openReconcileAttention(t, "push:abc123")
		if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
			t.Fatalf("reconcile prompt not posted: err=%v posts=%d", err, fake.posts)
		}
		fake.comments = append(fake.comments, github.Comment{
			ID: 11, Author: "maintainer", Body: "/resume", CreatedAt: fake.comments[0].CreatedAt,
		})
		if err := poller.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := db.Task(ctx, task.ID)
		if err != nil || got.State != store.Queued || got.ResumeState != store.Running ||
			got.ReconcileAction != "resume" || got.PendingEffect != "push:abc123" {
			t.Fatalf("/resume did not parse: %+v err=%v", got, err)
		}
	})
}

// Startup recovery and scheduler fallback open reconcile attentions through
// the ControlAPI (openReconcileAttention below), so the poller is their only
// GitHub audit surface when comment feedback is disabled.
func TestGitHubObserverPublishesReconcileAuditWhenFeedbackDisabled(t *testing.T) {
	ctx, db, task, fake, poller := openReconcileAttention(t, "merge:abc123")
	poller.Resolve = repoResolver(false)
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("reconcile audit note not posted: err=%v posts=%d", err, fake.posts)
	}
	if fake.commentFetches != 0 {
		t.Fatalf("disabled feedback must not poll comments: fetches=%d", fake.commentFetches)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	body := fake.comments[0].Body
	if !generatedAuditComment(body) {
		t.Fatalf("audit note must end with the shared audit marker line: %q", body)
	}
	for _, want := range []string{
		"paused for reconciliation",
		"Phase: merge delivery",
		"Cause: Check the remote result before resuming.",
		fmt.Sprintf("key=reconcile/rev=%d", attention.Revision),
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("audit note missing %q:\n%s", want, body)
		}
	}
	for _, banned := range []string{"/resume", "/resolve-unmerged", markerPrefix} {
		if strings.Contains(body, banned) {
			t.Fatalf("audit note leaked recovery commands or an attention marker %q:\n%s", banned, body)
		}
	}
	// The observer pass mutates no task or attention state.
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Reconcile || got.ResumeState != store.Merging ||
		got.ReconcileAction != "" || got.PendingEffect != "merge:abc123" {
		t.Fatalf("audit pass advanced the task: %+v err=%v", got, err)
	}
	if attention.ExternalRefs[commentRef] != "" {
		t.Fatalf("audit pass bound a HITL comment ref: %+v", attention.ExternalRefs)
	}
	// Repeated observer passes dedupe on the attention-revision key.
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("second tick must not repost: err=%v posts=%d", err, fake.posts)
	}
}

func TestGitHubReconcileAuditFailureDegradesAndKeepsClaim(t *testing.T) {
	ctx, db, task, fake, poller := openReconcileAttention(t, "merge:abc123")
	poller.Resolve = repoResolver(false)
	var logs strings.Builder
	old := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(old) })

	fake.postError = errors.New("gh: comment post refused")
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("audit failure must not fail the poll: err=%v posts=%d", err, fake.posts)
	}
	if !strings.Contains(logs.String(), "post failed, claim kept") {
		t.Fatalf("expected one redacted warning line: %q", logs.String())
	}
	if _, err := db.OpenAttention(ctx, task.ID); err != nil {
		t.Fatalf("attention must stay open behind the failed audit note: %v", err)
	}
	// The claim is kept on purpose: neither this nor a later tick retries
	// the uncertain write.
	fake.postError = nil
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("failed POST must keep the claim: err=%v posts=%d", err, fake.posts)
	}
}

func TestGitHubReconcileFeedbackEnabledKeepsHITLPromptAsOnlyComment(t *testing.T) {
	ctx, db, task, fake, poller := openReconcileAttention(t, "merge:abc123")
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("HITL prompt not posted: err=%v posts=%d", err, fake.posts)
	}
	body := fake.comments[0].Body
	if generatedAuditComment(body) || strings.Contains(body, auditMarkerPrefix) {
		t.Fatalf("feedback-enabled reconcile must post the HITL prompt, not an audit note: %q", body)
	}
	if !strings.Contains(body, "`/resume`") {
		t.Fatalf("HITL prompt missing /resume: %q", body)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || attention.ExternalRefs[commentRef] == "" {
		t.Fatalf("HITL prompt not bound to the attention: %+v err=%v", attention, err)
	}
	// The bound comment suppresses both the HITL repost and the audit note
	// when a later tick observes the config switched to disabled feedback.
	poller.Resolve = repoResolver(false)
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("bound comment must suppress further comments across the config switch: err=%v posts=%d", err, fake.posts)
	}
}

func TestGitHubAuditNoteAnchorsFeedbackEnabledMidPause(t *testing.T) {
	ctx, db, task, fake, poller := openReconcileAttention(t, "merge:abc123")
	poller.Resolve = repoResolver(false)
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("initial reconcile audit: err=%v posts=%d", err, fake.posts)
	}
	note := fake.comments[0]
	if !generatedAuditComment(note.Body) {
		t.Fatalf("first POST must be the audit note: %q", note.Body)
	}

	// Feedback hot-enabled over the same open attention: the audit note owns
	// the notification, so no second POST ever happens.
	poller.Resolve = repoResolver(true)
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("same pause triggered %d POSTs after enabling feedback (audit then HITL)", fake.posts)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := attention.ExternalRefs[commentRef]; got != fmt.Sprintf("%d", note.ID) {
		t.Fatalf("audit note not bound as the comment anchor: ref=%q want %d", got, note.ID)
	}
	// The shared journal key is claimed exactly once for this pause.
	if claimed, err := db.ClaimAuditMarker(ctx, task.ID, audit.ReconcileMarkerKey(attention.Revision)); err != nil || claimed {
		t.Fatalf("audit journal must hold exactly one claim: claimed=%v err=%v", claimed, err)
	}

	// Repeated ticks on either config side stay at one POST: the bound note
	// anchors response parsing, and toggling back to disabled follows the
	// existing bound-ref behavior (no fresh audit note either).
	for _, feedback := range []bool{true, false, true} {
		poller.Resolve = repoResolver(feedback)
		if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
			t.Fatalf("feedback=%v tick reposted: err=%v posts=%d", feedback, err, fake.posts)
		}
	}
}

func TestGitHubHumanCommandsAfterAuditAnchorSwitch(t *testing.T) {
	for _, tc := range []struct {
		name          string
		pendingEffect string
		command       string
		wantAction    string
		wantStage     string
	}{
		{name: "resume after audit note", pendingEffect: "push:abc123", command: "/resume",
			wantAction: "resume", wantStage: store.Running},
		{name: "resolve-unmerged after audit note", pendingEffect: "merge:abc123", command: "/resolve-unmerged",
			wantAction: "resolve_unmerged", wantStage: store.Merging},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db, task, fake, poller := openReconcileAttention(t, tc.pendingEffect)
			poller.Resolve = repoResolver(false)
			if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
				t.Fatalf("audit note not posted: err=%v posts=%d", err, fake.posts)
			}
			// Feedback flips on, and an authorized responder answers the
			// audit note directly — no HITL prompt was ever posted.
			poller.Resolve = repoResolver(true)
			if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
				t.Fatalf("anchor tick reposted: err=%v posts=%d", err, fake.posts)
			}
			fake.comments = append(fake.comments, github.Comment{
				ID: 11, Author: "maintainer", Body: tc.command, CreatedAt: fake.comments[0].CreatedAt,
			})
			if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
				t.Fatalf("command tick reposted: err=%v posts=%d", err, fake.posts)
			}
			got, err := db.Task(ctx, task.ID)
			if err != nil || got.State != store.Queued || got.ResumeState != tc.wantStage ||
				got.ReconcileAction != tc.wantAction || got.PendingEffect != tc.pendingEffect {
				t.Fatalf("%s after the audit note did not parse: %+v err=%v", tc.command, got, err)
			}
			if _, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("reconcile attention is still open: %v", err)
			}
		})
	}
	t.Run("unauthorized responder is skipped, later authorized one still lands", func(t *testing.T) {
		ctx, db, task, fake, poller := openReconcileAttention(t, "merge:abc123")
		poller.Resolve = repoResolver(false)
		if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
			t.Fatalf("audit note not posted: err=%v posts=%d", err, fake.posts)
		}
		poller.Resolve = repoResolver(true)
		if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
			t.Fatalf("anchor tick reposted: err=%v posts=%d", err, fake.posts)
		}
		at := fake.comments[0].CreatedAt
		fake.comments = append(fake.comments,
			github.Comment{ID: 11, Author: "passerby", Body: "/resume", CreatedAt: at},
			github.Comment{ID: 12, Author: "maintainer", Body: "/resume", CreatedAt: at})
		if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
			t.Fatalf("command tick reposted: err=%v posts=%d", err, fake.posts)
		}
		got, err := db.Task(ctx, task.ID)
		if err != nil || got.State != store.Queued || got.ReconcileAction != "resume" {
			t.Fatalf("authorized /resume after an intruder was lost: %+v err=%v", got, err)
		}
	})
}

func TestGitHubAuditAcceptedBeforeTimeoutAnchorsRecovery(t *testing.T) {
	ctx, db, task, fake, poller := openReconcileAttention(t, "merge:abc123")
	poller.Resolve = repoResolver(false)
	var logs strings.Builder
	old := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(old) })

	// The audit POST times out after GitHub accepted the comment: the fake
	// records the note and then fails, leaving an uncertain outcome.
	fake.postError = context.DeadlineExceeded
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("uncertain audit attempt: err=%v posts=%d", err, fake.posts)
	}
	if !strings.Contains(logs.String(), "post failed, claim kept") {
		t.Fatalf("expected the redacted uncertainty warning: %q", logs.String())
	}

	// Feedback enables before the next poll: the accepted-but-unconfirmed
	// note is recognized as the anchor — no second POST — and the human
	// answer that followed it on GitHub is still consumed.
	fake.postError = nil
	poller.Resolve = repoResolver(true)
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("uncertain outcome must not repost: err=%v posts=%d", err, fake.posts)
	}
	fake.comments = append(fake.comments, github.Comment{
		ID: 11, Author: "maintainer", Body: "/resume", CreatedAt: fake.comments[0].CreatedAt,
	})
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("recovery tick reposted: err=%v posts=%d", err, fake.posts)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Queued || got.ReconcileAction != "resume" ||
		got.ResumeState != store.Merging || got.PendingEffect != "merge:abc123" {
		t.Fatalf("/resume after the accepted-before-timeout note was lost: %+v err=%v", got, err)
	}
}

func TestGitHubAuditPostMissingKeepsOtherRecoveryChannels(t *testing.T) {
	ctx, db, task, fake, poller := openReconcileAttention(t, "merge:abc123")
	poller.Resolve = repoResolver(false)
	var logs strings.Builder
	old := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(old) })

	// The audit POST fails outright: the note never reached GitHub.
	fake.postError = errors.New("gh: comment post refused")
	fake.dropOnError = true
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 || len(fake.comments) != 0 {
		t.Fatalf("failed audit attempt: err=%v posts=%d comments=%d", err, fake.posts, len(fake.comments))
	}

	// Feedback enables with no note on the issue: the missing comment cannot
	// be assumed to exist, so nothing is reposted and no comment is consumed
	// as a response to a prompt nobody ever saw.
	fake.postError = nil
	poller.Resolve = repoResolver(true)
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("missing note must not repost: err=%v posts=%d", err, fake.posts)
	}
	fake.comments = append(fake.comments, github.Comment{
		ID: 11, Author: "maintainer", Body: "/resume", CreatedAt: time.Unix(2, 0).UTC(),
	})
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("tick without an anchor must stay silent: err=%v posts=%d", err, fake.posts)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Reconcile || got.ReconcileAction != "" {
		t.Fatalf("unanchored /resume was consumed: %+v err=%v", got, err)
	}
	if _, err := db.OpenAttention(ctx, task.ID); err != nil {
		t.Fatalf("attention must stay open behind the missing note: %v", err)
	}

	// The Control API recovery channel remains fully available.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := Apply(ctx, tx, task.ID, "resume", ChannelControlAPI, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	got, err = db.Task(ctx, task.ID)
	if err != nil || got.State != store.Queued || got.ReconcileAction != "resume" ||
		got.ResumeState != store.Merging {
		t.Fatalf("Control API recovery broke: %+v err=%v", got, err)
	}
}

func TestGitHubAuditAndHITLClaimsRaceToOnePost(t *testing.T) {
	for round := 0; round < 20; round++ {
		ctx, db, task, fake, poller := openReconcileAttention(t, "merge:abc123")
		attention, err := db.OpenAttention(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		poller.Resolve = repoResolver(true)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			// The audit path as the disabled-config observer runs it.
			repo, err := repoResolver(false)(ctx, task.Repo)
			if err != nil {
				t.Error(err)
				return
			}
			publisher := audit.Publisher{Store: db, GitHub: fake}
			publisher.Reconcile(ctx, repo, task, attention.Revision, task.ResumeState, errors.New(attention.Prompt))
		}()
		go func() {
			defer wg.Done()
			// The poller tick with feedback enabled, racing the same pause.
			if err := poller.Tick(ctx); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		if fake.posts != 1 {
			t.Fatalf("round %d: competing claims produced %d POSTs, want exactly one", round, fake.posts)
		}
		// Whichever path won, later ticks never add a second POST.
		if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
			t.Fatalf("round %d: follow-up tick reposted: err=%v posts=%d", round, err, fake.posts)
		}
		open, err := db.OpenAttention(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		// The winning path left its notification evidence on the attention:
		// a bound comment (either side) or the attempted sentinel (HITL).
		if open.ExternalRefs[commentRef] == "" {
			t.Fatalf("round %d: no notification evidence on the attention: %+v", round, open.ExternalRefs)
		}
	}
}

func TestGitHubFirstResponseIgnoresGeneratedAuditComments(t *testing.T) {
	ctx, db, task := fixture(t, store.NeedsInput)
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindNeedsInput, Prompt: "What behavior is desired?"}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("ask for input: err=%v posts=%d", err, fake.posts)
	}
	at := fake.comments[0].CreatedAt
	// A generated comment carries the audit marker as its standalone trailing
	// line. Its author is an authorized responder other than the bot, yet it
	// must never be mistaken for a human answer.
	fake.comments = append(fake.comments, github.Comment{
		ID: 11, Author: "Maintainer",
		Body:      "Progress update: build is green, waiting for a human answer.\n<!-- clickvibe:audit task=example/project#6 run=abc123 -->",
		CreatedAt: at,
	})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.NeedsInput || got.ReplyText != "" {
		t.Fatalf("generated comment was consumed as a reply: %+v err=%v", got, err)
	}
	if _, err := db.OpenAttention(ctx, task.ID); err != nil {
		t.Fatalf("attention must stay open behind a generated comment: %v", err)
	}
	if fake.posts != 1 {
		t.Fatalf("skipped generated comment must not repost the prompt: posts=%d", fake.posts)
	}

	// The next genuine comment from the same responder is still consumed.
	fake.comments = append(fake.comments, github.Comment{
		ID: 12, Author: "maintainer", Body: "accepted answer", CreatedAt: at,
	})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = db.Task(ctx, task.ID)
	if err != nil || got.State != store.Queued || got.ReplyText != "accepted answer" {
		t.Fatalf("real reply after a generated comment was lost: %+v err=%v", got, err)
	}
}

func TestGitHubFirstResponseKeepsInlineAuditMarkerDiscussion(t *testing.T) {
	ctx, db, task := fixture(t, store.NeedsInput)
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindNeedsInput, Prompt: "What behavior is desired?"}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("ask for input: err=%v posts=%d", err, fake.posts)
	}
	// Discussing the marker syntax inline does not disqualify a human reply:
	// only a standalone trailing audit marker line marks a generated comment.
	fake.comments = append(fake.comments, github.Comment{
		ID: 11, Author: "maintainer",
		Body:      "What does <!-- clickvibe:audit id=9 --> mean? Meanwhile: use retries",
		CreatedAt: fake.comments[0].CreatedAt,
	})
	if err := poller.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Queued || got.ReplyText != "What does <!-- clickvibe:audit id=9 --> mean? Meanwhile: use retries" {
		t.Fatalf("inline marker discussion was dropped: %+v err=%v", got, err)
	}
}

func TestGeneratedAuditCommentDetection(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{name: "trailing marker line", body: "Progress update.\n<!-- clickvibe:audit id=7 run=abc -->", want: true},
		{name: "marker is the whole body", body: "<!-- clickvibe:audit id=7 -->", want: true},
		{name: "trailing marker with surrounding spaces", body: "Progress.\n   <!-- clickvibe:audit id=7 -->  ", want: true},
		{name: "inline marker keeps the comment human", body: "What does <!-- clickvibe:audit id=7 --> mean?", want: false},
		{name: "marker before later human text", body: "<!-- clickvibe:audit id=7 -->\nWhat does this marker do?", want: false},
		{name: "unclosed marker line stays human", body: "Is the syntax <!-- clickvibe:audit id=7 valid?", want: false},
		{name: "attention marker is not an audit marker", body: "Stale reply\n<!-- clickvibe:attention id=1 rev=1 kind=needs_input -->", want: false},
		{name: "empty body", body: "   ", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := generatedAuditComment(tc.body); got != tc.want {
				t.Fatalf("generatedAuditComment(%q) = %v, want %v", tc.body, got, tc.want)
			}
		})
	}
}

func TestGitHubFeedbackRecoversUnknownCommentAndConsumesWhitelistedReply(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	control := ControlAPI{Store: db}
	if err := control.Notify(ctx, store.Attention{Kind: KindNeedsInput, Prompt: "What behavior is desired?"}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{postError: context.DeadlineExceeded}
	poller := &Poller{
		Store: db, GitHub: fake, Resolve: repoResolver(true),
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
	poller.Resolve = repoResolver(false)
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

func TestGitHubAndControlAPIRaceThroughSingleAttention(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindNeedsInput, Prompt: "Which option?"}, task); err != nil {
		t.Fatal(err)
	}
	fake := &fakeGitHub{}
	poller := &Poller{
		Store: db, GitHub: fake, Resolve: repoResolver(false),
	}
	if err := poller.Tick(ctx); err != nil || fake.posts != 0 {
		t.Fatalf("GitHub feedback disabled: posts %d, err %v", fake.posts, err)
	}
	poller.Resolve = repoResolver(true)
	if err := poller.Tick(ctx); err != nil || fake.posts != 1 {
		t.Fatalf("GitHub feedback enabled: posts %d, err %v", fake.posts, err)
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
	poller := &Poller{Store: db, GitHub: fake, Resolve: repoResolver(true)}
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
	const prompt = "合并阶段暂停，需要核对：GitHub merge failed: connection reset"
	for _, action := range []string{"resume", "resolve_unmerged"} {
		ctx, db, task := fixture(t, store.Merging)
		task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.PendingEffect = "merge:expected-head"
			task.ReviewedSHA, task.ApprovedSHA = "expected-head", "expected-head"
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired, Prompt: prompt}, task); err != nil {
			t.Fatal(err)
		}
		// The production entry path seeds the paused reason on the task row.
		if seeded, err := db.Task(ctx, task.ID); err != nil || seeded.ReconcileReason != prompt {
			t.Fatalf("reconcile reason was not seeded: %+v err=%v", seeded, err)
		}
		attention, err := db.OpenAttention(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		var updated store.Task
		if err := db.Change(ctx, func(tx *store.Tx) error {
			var err error
			updated, err = Apply(ctx, tx, task.ID, action, ChannelControlAPI, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if updated.State != store.Queued || updated.ResumeState != store.Merging ||
			updated.PendingEffect != "merge:expected-head" || updated.ReconcileAction != action ||
			updated.ApprovedSHA != "expected-head" {
			t.Fatalf("lost recovery evidence: %+v", updated)
		}
		if updated.ReconcileReason != "" {
			t.Fatalf("%s left a stale reconcile reason: %q", action, updated.ReconcileReason)
		}
		// SQLite read-back: the tasks row must not surface the stale reason
		// while the pending merge and the chosen reconcile action survive.
		got, err := db.Task(ctx, task.ID)
		if err != nil || got.State != store.Queued || got.ReconcileReason != "" ||
			got.ReconcileAction != action || got.ResumeState != store.Merging ||
			got.PendingEffect != "merge:expected-head" {
			t.Fatalf("unexpected read-back after %s: %+v err=%v", action, got, err)
		}
		// The historical attention keeps the original prompt for audit.
		if _, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("reconcile attention is still open: %v", err)
		}
		var status, attentionPrompt, response, channel string
		if err := db.Change(ctx, func(tx *store.Tx) error {
			return tx.QueryRow(`SELECT status,prompt_text,response_text,resolved_by_channel
				FROM attentions WHERE id=?`, attention.ID).Scan(&status, &attentionPrompt, &response, &channel)
		}); err != nil {
			t.Fatal(err)
		}
		if status != "resolved" || attentionPrompt != prompt || response != action || channel != ChannelControlAPI {
			t.Fatalf("attention audit trail after %s: status=%q prompt=%q response=%q channel=%q",
				action, status, attentionPrompt, response, channel)
		}
	}
}

func TestManualCancelClearsReconcileBookkeepingAndKeepsGuards(t *testing.T) {
	const prompt = "The daemon stopped during push:abc123. Check the remote result before resolving this task."
	seed := func(t *testing.T) (context.Context, *store.Store, store.Task, store.Attention) {
		t.Helper()
		ctx, db, task := fixture(t, store.Running)
		// Residue from an interrupted recovery: a prior resolve_unmerged left
		// the durable push effect and its selected action on the task.
		task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.PendingEffect = "push:abc123"
			task.ReconcileAction = "resolve_unmerged"
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired, Prompt: prompt}, task); err != nil {
			t.Fatal(err)
		}
		if seeded, err := db.Task(ctx, task.ID); err != nil || seeded.State != store.Reconcile ||
			seeded.ReconcileReason != prompt || seeded.ReconcileAction != "resolve_unmerged" ||
			seeded.PendingEffect != "push:abc123" {
			t.Fatalf("reconcile evidence was not seeded: %+v err=%v", seeded, err)
		}
		attention, err := db.OpenAttention(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return ctx, db, task, attention
	}
	applyCancel := func(ctx context.Context, db *store.Store, id string) error {
		return db.Change(ctx, func(tx *store.Tx) error {
			_, err := Apply(ctx, tx, id, "cancel", ChannelControlAPI, nil)
			return err
		})
	}

	ctx, db, task, attention := seed(t)
	// A rejected transition (unreconciled prior run) must leave the task row
	// and the open attention untouched, keeping the current pause reason.
	run, err := db.StartLoggedRun(ctx, store.Run{TaskID: task.ID, Stage: "running", Role: "worker"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := applyCancel(ctx, db, task.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("cancel with an unreconciled run should conflict: %v", err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != store.Reconcile || got.ReconcileReason != prompt ||
		got.ReconcileAction != "resolve_unmerged" || got.PendingEffect != "push:abc123" {
		t.Fatalf("rejected cancel must preserve the reason: %+v err=%v", got, err)
	}
	if open, err := db.OpenAttention(ctx, task.ID); err != nil || open.ID != attention.ID || open.Prompt != prompt {
		t.Fatalf("rejected cancel must keep the attention open: %+v err=%v", open, err)
	}

	// Once the run is reconciled, cancellation clears both fields in the same
	// transaction while the durable effect evidence stays untouched.
	run.Status = "interrupted"
	run.Summary = "Previous execution process is no longer running"
	if err := db.FinishRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := applyCancel(ctx, db, task.ID); err != nil {
		t.Fatal(err)
	}
	got, err = db.Task(ctx, task.ID)
	if err != nil || got.State != store.Cancelled || got.ReconcileReason != "" ||
		got.ReconcileAction != "" || got.PendingEffect != "push:abc123" {
		t.Fatalf("cancel did not clear reconciliation bookkeeping: %+v err=%v", got, err)
	}
	if _, err := db.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("reconcile attention is still open: %v", err)
	}
	var status, attentionPrompt string
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.QueryRow(`SELECT status,prompt_text FROM attentions WHERE id=?`, attention.ID).
			Scan(&status, &attentionPrompt)
	}); err != nil {
		t.Fatal(err)
	}
	if status != "resolved" || attentionPrompt != prompt {
		t.Fatalf("attention audit trail after cancel: status=%q prompt=%q", status, attentionPrompt)
	}
}

func TestHumanRecoveryResetsBaseDriftRounds(t *testing.T) {
	var got store.Task
	apply := func(t *testing.T, db *store.Store, ctx context.Context, id, action, raw string) store.Task {
		t.Helper()
		var got store.Task
		if err := db.Change(ctx, func(tx *store.Tx) error {
			var err error
			got, err = Apply(ctx, tx, id, action, ChannelControlAPI, []byte(raw))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	bumpDrift := func(t *testing.T, db *store.Store, ctx context.Context, task store.Task, rounds int) store.Task {
		t.Helper()
		updated, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.BaseDriftRounds = rounds
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}

	// reply on needs_input (drift-limit pause, WAIT, review limits) is human
	// recovery: the consecutive-drift streak starts over (daemon.md §6.3).
	ctx, db, task := fixture(t, store.NeedsInput)
	task = bumpDrift(t, db, ctx, task, 3)
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindNeedsInput, Prompt: "Drift limit reached."}, task); err != nil {
		t.Fatal(err)
	}
	got = apply(t, db, ctx, task.ID, "reply", `{"text":"resync on dev and continue"}`)
	if got.BaseDriftRounds != 0 || got.State != store.Queued || got.ResumeState != store.Running ||
		got.ReplyText != "resync on dev and continue" {
		t.Fatalf("needs_input reply did not clear the drift streak: %+v", got)
	}

	// approve_merge keeps the counter: it is not recovery from drift, clearing
	// happens only on the actual merge.
	ctx, db, task = fixture(t, store.ReadyToMerge)
	task = bumpDrift(t, db, ctx, task, 2)
	if _, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PRNumber, task.ReviewedSHA = 6, "approved-head"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReadyToMerge, Prompt: "Approve merge?"}, task); err != nil {
		t.Fatal(err)
	}
	got = apply(t, db, ctx, task.ID, "approve_merge", "")
	if got.BaseDriftRounds != 2 || got.State != store.Queued || got.ResumeState != store.Merging ||
		got.ApprovedSHA != "approved-head" {
		t.Fatalf("approve_merge must not reset the drift streak: %+v", got)
	}

	// A human rework reply from the merge queue restarts the delivery loop:
	// that is human intervention, so the streak clears.
	ctx, db, task = fixture(t, store.ReadyToMerge)
	task = bumpDrift(t, db, ctx, task, 2)
	if _, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PRNumber, task.ReviewedSHA = 6, "approved-head"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReadyToMerge, Prompt: "Approve merge?"}, task); err != nil {
		t.Fatal(err)
	}
	got = apply(t, db, ctx, task.ID, "reply", `{"text":"split the change in two"}`)
	if got.BaseDriftRounds != 0 || got.State != store.Queued || got.ResumeState != store.Running ||
		len(got.Steering) != 1 || got.ReviewedSHA != "" {
		t.Fatalf("ready_to_merge rework did not clear the drift streak: %+v", got)
	}

	// Reconcile resume/resolve_unmerged is human recovery as well: the task
	// replays its stage with the drift streak cleared.
	for _, action := range []string{"resume", "resolve_unmerged"} {
		ctx, db, task = fixture(t, store.Reconcile)
		task = bumpDrift(t, db, ctx, task, 4)
		if _, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.PendingEffect = "merge:abc123"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired, Prompt: "Check the remote result."}, task); err != nil {
			t.Fatal(err)
		}
		got = apply(t, db, ctx, task.ID, action, "")
		if got.BaseDriftRounds != 0 || got.State != store.Queued ||
			got.ReconcileAction != action || got.ResumeState != store.Merging {
			t.Fatalf("%s did not clear the drift streak: %+v", action, got)
		}
	}
}
