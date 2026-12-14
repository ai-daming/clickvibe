package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// triggerDeadline is a test context whose Err flips only when fire runs, so a
// deadline can be landed deterministically after a fake process signal
// instead of racing a fixed timeout against process spawn latency. Before
// firing it delegates to the wrapped parent.
type triggerDeadline struct {
	context.Context
	mu    sync.Mutex
	done  chan struct{}
	cause error
}

func newTriggerDeadline(parent context.Context) *triggerDeadline {
	c := &triggerDeadline{Context: parent, done: make(chan struct{})}
	if parentDone := parent.Done(); parentDone != nil {
		go func() {
			select {
			case <-parentDone:
				c.fire(parent.Err())
			case <-c.done:
			}
		}()
	}
	return c
}

func (c *triggerDeadline) Done() <-chan struct{} { return c.done }

func (c *triggerDeadline) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cause != nil {
		return c.cause
	}
	return c.Context.Err()
}

// fire lands the deadline with the given cause exactly once.
func (c *triggerDeadline) fire(cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cause == nil {
		c.cause = cause
		close(c.done)
	}
}

// fireDeadlineWhenFileAppears lands trigger's deadline deterministically once
// the fake gh process signals it is in place (its ready marker file exists),
// then holds a short settle margin so the daemon has reaped the attempt and
// entered its next phase before the deadline lands. A fixed sub-second
// timeout instead races process spawn latency, which on macOS regularly
// outlasts the budget and leaves the fake process killed before it recorded
// the invocation or wrote its stderr. The wait is bounded and names the
// missing signal when it expires.
func fireDeadlineWhenFileAppears(t *testing.T, trigger *triggerDeadline, signal string) {
	t.Helper()
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		signaled := false
		for {
			if _, err := os.Stat(signal); err == nil {
				signaled = true
				break
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if !signaled {
			t.Errorf("fake gh never signaled readiness at %s; landing the deadline anyway", signal)
		}
		time.Sleep(50 * time.Millisecond)
		trigger.fire(context.DeadlineExceeded)
	}()
}

func requireReconcileOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func openReconcile(t *testing.T, ctx context.Context, db *store.Store, task store.Task, prompt string) (store.Attention, store.Task) {
	t.Helper()
	requireReconcileOK(t, (ControlAPI{Store: db}).Notify(ctx, store.Attention{Kind: KindReconcileRequired, Prompt: prompt}, task))
	attention, err := db.OpenAttention(ctx, task.ID)
	requireReconcileOK(t, err)
	task, err = db.Task(ctx, task.ID)
	requireReconcileOK(t, err)
	return attention, task
}

func addReconcileReplyHistory(t *testing.T, ctx context.Context, db *store.Store, task store.Task, reply string, count int) {
	t.Helper()
	requireReconcileOK(t, db.Change(ctx, func(tx *store.Tx) error {
		for range count {
			if err := tx.NewAttention(task, KindNeedsInput, "fixture question"); err != nil {
				return err
			}
			attention, err := tx.OpenAttention(task.ID)
			if err != nil {
				return err
			}
			if err := tx.ResolveAttention(attention, ChannelControlAPI, reply); err != nil {
				return err
			}
		}
		return nil
	}))
}

func TestReconcileGitHubPostWarningUsesAuditPrivacy(t *testing.T) {
	const historicalReply = "legacy reply with confidential release instructions"
	const currentReply = "current reply with private validation instructions"
	for _, tc := range []struct {
		name, reply, source, wantClass string
		history                        int
		timeout, wantStatus            bool
	}{
		{"legacy", historicalReply, "complete", "transient", 1, false, true},
		{"current", currentReply, "complete", "transient", 1, false, true},
		// A truncated capture proves nothing about the failure: the warning
		// keeps the permanent label, never infers a safe retry class, and
		// never evaluates the incomplete stderr.
		{"clipped", currentReply, "truncated", "permanent", 1, false, false},
		// Issue #406: reply history past the old envelope cap no longer fails
		// the cause closed, so the diagnosis renders unchanged.
		{"overcap", "transient backend outage", "complete", "transient", 65, false, true},
		// The single POST is killed while awaiting the response: the comment
		// may or may not have landed, so the write outcome stays uncertain
		// and the durable attempted-ref claim must keep every later poll
		// single-shot.
		{"timeout", currentReply, "complete", "", 1, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db, task := fixture(t, store.Reviewing)
			task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
				task.ReplyText = currentReply
				task.PendingEffect = "push:expected-head"
				task.PRNumber = 19
				task.PRURL = "https://private.example/unsafe-pr-url"
				return nil
			})
			requireReconcileOK(t, err)
			addReconcileReplyHistory(t, ctx, db, task, historicalReply, tc.history)
			attention, task := openReconcile(t, ctx, db, task, "untrusted phase Merging: "+tc.reply+" (HTTP 502)")

			dir := t.TempDir()
			bodyPath := filepath.Join(dir, "bodies")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("TEST_GH_COMMENT_BODIES", bodyPath)
			t.Setenv("TEST_GH_PRIVATE_REPLY", tc.reply)
			t.Setenv("TEST_GH_STDERR_SOURCE", tc.source)
			t.Setenv("TEST_GH_POST_TIMEOUT", strconv.FormatBool(tc.timeout))
			t.Setenv("TEST_GH_READY", filepath.Join(dir, "ready"))
			requireReconcileOK(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
case "$4:$5:$6" in
	user:*) printf '%s\n' daemon-bot ;;
	*/comments:--method:GET) printf '%s\n' '[[]]' ;;
	*/comments:-X:POST)
		printf 'POST\n%s\n' "$8" >> "$TEST_GH_COMMENT_BODIES"
		printf 'gh: denied (HTTP 503): %s' "$TEST_GH_PRIVATE_REPLY" >&2
		if [ "$TEST_GH_STDERR_SOURCE" = truncated ]; then printf ' %09000d' 0 >&2; fi
		printf '\n' >&2
		: > "$TEST_GH_READY"
		if [ "$TEST_GH_POST_TIMEOUT" = true ]; then exec sleep 30; fi
		exit 1 ;;
	*) exit 2 ;;
esac
`), 0700))
			poller := &Poller{Store: db, GitHub: github.New(repoResolver(true)), Resolve: repoResolver(true)}
			notifyCtx := ctx
			if tc.timeout {
				// Land the deadline only once the fake gh has written the POST body
				// and its complete stderr and is parked in exec sleep: a fixed 500ms
				// budget raced process spawn latency, which on macOS regularly
				// outlasted it and killed the POST without any captured evidence.
				trigger := newTriggerDeadline(ctx)
				fireDeadlineWhenFileAppears(t, trigger, filepath.Join(dir, "ready"))
				notifyCtx = trigger
			}
			err = poller.Notify(notifyCtx, attention, task)
			var raw github.Diagnostic
			if err == nil || errors.As(err, &raw) {
				t.Fatal("missing safe warning or raw diagnostic escaped the warning boundary")
			}
			if tc.timeout {
				if !errors.Is(err, context.DeadlineExceeded) ||
					!strings.Contains(err.Error(), "post reconciliation comment") ||
					!strings.Contains(err.Error(), "gh mode=single-shot attempt=1 cancel=deadline exit=none stderr=complete") {
					t.Fatalf("uncertain POST timeout lost its typed single-shot classification: %v", err)
				}
				fresh, refErr := db.OpenAttention(ctx, task.ID)
				requireReconcileOK(t, refErr)
				if fresh.ExternalRefs[store.AttentionCommentRef] != store.AttentionRefAttempted {
					t.Fatal("uncertain POST left no durable single-attempt claim")
				}
			} else if !strings.Contains(err.Error(), "exit=1 stderr="+tc.source+" class="+tc.wantClass) {
				t.Fatal("warning lacks the safe CLI classification")
			}
			if strings.Contains(err.Error(), "HTTP 503") != tc.wantStatus {
				t.Fatal("unexpected status attribution")
			}
			// Issue #406: a complete, evaluated stderr quoting the human reply
			// renders it (secret-redacted, bounded); a truncated capture is
			// still never evaluated.
			if tc.source == "complete" && !strings.Contains(err.Error(), tc.reply) {
				t.Fatalf("warning withheld the quoted human reply from the complete capture: %v", err)
			}
			if tc.source == "truncated" && strings.Contains(err.Error(), tc.reply) {
				t.Fatalf("warning evaluated a truncated capture: %v", err)
			}
			for range 2 {
				requireReconcileOK(t, poller.Tick(ctx))
			}
			bodies, err := os.ReadFile(bodyPath)
			requireReconcileOK(t, err)
			body := string(bodies)
			if strings.Count(body, "POST\n") != 1 {
				t.Fatalf("uncertain direct POST repeated: %s", body)
			}
			for _, want := range []string{"Phase: Code review", "/resume", "https://github.com/example/project/pull/19"} {
				if !strings.Contains(body, want) {
					t.Errorf("prompt missing %q: %s", want, body)
				}
			}
			// The attention was stored as an older legacy prompt (no reserved
			// cause ref): its prose never renders — exactly like the withheld
			// stderr — while the centralized legacy fallback retains the
			// established safe numeric status metadata.
			for _, want := range []string{"http=502", "[withheld:"} {
				if !strings.Contains(body, want) {
					t.Errorf("prompt missing %q: %s", want, body)
				}
			}
			for _, unwanted := range []string{"untrusted phase", "(HTTP 502)", task.PRURL, "/resolve-unmerged"} {
				if strings.Contains(body, unwanted) {
					t.Errorf("prompt contains %q: %s", unwanted, body)
				}
			}
			poller.Publisher = audit.NewPublisher(db, nil, nil, nil)
			poller.Resolve = repoResolver(false)
			requireReconcileOK(t, poller.Tick(ctx))
			events, err := db.AuditEvents(ctx, 10)
			requireReconcileOK(t, err)
			if len(events) != 0 {
				t.Fatalf("failed direct POST became an audit event after mode flip: %+v", events)
			}
		})
	}
}

type auditTestGitHub struct {
	fakeGitHub
	reads  int
	posted chan struct{}
}

func (f *auditTestGitHub) Actor(ctx context.Context, repo config.Repo) (string, error) {
	f.reads++
	return f.fakeGitHub.Actor(ctx, repo)
}

func (f *auditTestGitHub) Comments(ctx context.Context, repo config.Repo, issue int) ([]github.Comment, error) {
	f.reads++
	return f.fakeGitHub.Comments(ctx, repo, issue)
}

func (f *auditTestGitHub) PostComment(ctx context.Context, repo config.Repo, issue int, body string) (github.Comment, error) {
	comment, err := f.fakeGitHub.PostComment(ctx, repo, issue, body)
	select {
	case f.posted <- struct{}{}:
	default:
	}
	return comment, err
}

func TestReconcileGitHubPollBindsOnlyBotAuditAnchorAcrossModeFlip(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PendingEffect = "push:expected-head"
		return nil
	})
	requireReconcileOK(t, err)
	// Recovery opens the attention via ControlAPI, without invoking Poller.Notify.
	attention, task := openReconcile(t, ctx, db, task, "recovery detail with private path /home/someone/private")
	gh := &auditTestGitHub{posted: make(chan struct{}, 1)}
	publisher := audit.NewPublisher(db, gh, repoResolver(false), nil)
	poller := &Poller{Store: db, GitHub: gh, Publisher: publisher, Resolve: repoResolver(false)}
	for range 2 {
		requireReconcileOK(t, poller.Tick(ctx))
	}
	events, err := db.AuditEvents(ctx, 10)
	requireReconcileOK(t, err)
	if gh.reads != 0 || gh.posts != 0 || len(events) != 1 || events[0].Round != attention.Revision {
		t.Fatalf("disabled poll: reads=%d posts=%d events=%+v", gh.reads, gh.posts, events)
	}

	poller.Resolve = repoResolver(true)
	requireReconcileOK(t, poller.Tick(ctx))
	if gh.posts != 0 {
		t.Fatalf("HITL posted before the pending audit event was delivered: %d", gh.posts)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		publisher.Run(runCtx)
	}()
	select {
	case <-gh.posted:
	case <-time.After(3 * time.Second):
		t.Error("publisher never posted the queued pause")
	}
	cancel()
	<-done
	if gh.posts != 1 {
		t.Fatalf("audit POST count = %d", gh.posts)
	}
	botComment := gh.comments[0]
	if !strings.Contains(botComment.Body, "Phase: Development") ||
		strings.Contains(botComment.Body, "/home/someone/private") ||
		!hasMarkerLine(botComment.Body, audit.ReconcileMarkerLine(task.ID, attention.Revision)) {
		t.Fatalf("invalid audit body: %s", botComment.Body)
	}
	reply := func(id int64, author, body string) github.Comment {
		return github.Comment{ID: id, Author: author, Body: body, CreatedAt: botComment.CreatedAt}
	}
	gh.comments = []github.Comment{
		reply(7, "maintainer", botComment.Body),
		reply(8, "maintainer", "/resume"),
		reply(9, "daemon-bot", botComment.Body+"\nnot the last line"),
	}
	requireReconcileOK(t, poller.Tick(ctx))
	stillOpen, err := db.OpenAttention(ctx, task.ID)
	requireReconcileOK(t, err)
	if gh.posts != 1 || stillOpen.ExternalRefs[commentRef] != "" {
		t.Fatalf("spoofed or partial marker was trusted: posts=%d ref=%q", gh.posts, stillOpen.ExternalRefs[commentRef])
	}

	gh.comments = append(gh.comments, botComment,
		reply(11, "maintainer", "/resolve-unmerged"))
	requireReconcileOK(t, poller.Tick(ctx))
	stillOpen, err = db.OpenAttention(ctx, task.ID)
	requireReconcileOK(t, err)
	if stillOpen.ExternalRefs[commentRef] != "10" {
		t.Fatalf("audit anchor not bound: %+v", stillOpen)
	}

	// A foreign attention anchor or the audit anchor is never a reply: only
	// the exact live attention suffix is stripped before the shared allowlist.
	gh.comments = append(gh.comments,
		reply(12, "maintainer", "/resume\n<!-- clickvibe:attention id=999 rev=1 kind=reconcile_required -->"),
		reply(13, "maintainer", "/resume\n"+audit.ReconcileMarkerLine(task.ID, attention.Revision)),
		reply(14, "daemon-bot", "/resume --confirm\n"+attentionMarker(attention)))
	requireReconcileOK(t, poller.Tick(ctx))
	stillOpen, err = db.OpenAttention(ctx, task.ID)
	requireReconcileOK(t, err)
	if gh.posts != 1 || stillOpen.ExternalRefs[commentRef] != "10" {
		t.Fatalf("foreign or audit suffix was trusted: posts=%d ref=%q", gh.posts, stillOpen.ExternalRefs[commentRef])
	}

	// The exact live attention suffix on /resume --confirm is a quoted
	// anchor: it strips to the exact command and persists the record-bound
	// confirmation without any new POST.
	gh.comments = append(gh.comments,
		reply(15, "maintainer", "/resume --confirm\n  "+attentionMarker(attention)))
	requireReconcileOK(t, poller.Tick(ctx))
	got, err := db.Task(ctx, task.ID)
	requireReconcileOK(t, err)
	if gh.posts != 1 || got.State != store.Queued || got.ResumeState != store.Running ||
		got.PendingEffect != "push:expected-head" || got.ReconcileAction != "resume_confirm:push:expected-head" {
		t.Fatalf("exact-suffix confirm did not persist the record-bound authorization: posts=%d task=%+v", gh.posts, got)
	}
}

func TestReconcileGitHubHistoryFallbackPreservesMergePhaseAndActions(t *testing.T) {
	ctx, db, task := fixture(t, store.Merging)
	task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PendingEffect = "merge:expected-head"
		return nil
	})
	requireReconcileOK(t, err)
	addReconcileReplyHistory(t, ctx, db, task, "confidential replay evidence", 65)
	attention, task := openReconcile(t, ctx, db, task, "confidential replay evidence")
	gh := &fakeGitHub{postError: fmt.Errorf("private error: %w", context.Canceled)}
	poller := &Poller{Store: db, GitHub: gh, Resolve: repoResolver(true)}
	if err := poller.Notify(ctx, attention, task); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "private error") {
		t.Fatalf("sanitized cancellation lost its identity or leaked: %v", err)
	}
	if gh.posts != 1 {
		t.Fatalf("POST count = %d", gh.posts)
	}
	body := gh.comments[0].Body
	// The shared policy advertises the merge phase's own recovery commands
	// (/resume to read back the recorded result, /retry-merge as the explicit
	// merge-recovery command, /cancel) and never the withheld stored cause.
	if !strings.Contains(body, "Phase: Merge") || !strings.Contains(body, "/resume") ||
		!strings.Contains(body, "/retry-merge") || !strings.Contains(body, "/cancel") ||
		strings.Contains(body, "/resolve-unmerged") || strings.Contains(body, "confidential replay evidence") {
		t.Fatalf("unsafe merge pause: %s", body)
	}
	gh.comments = append(gh.comments, github.Comment{
		ID: 11, Author: "maintainer", Body: "/retry-merge", CreatedAt: gh.comments[0].CreatedAt,
	})
	requireReconcileOK(t, poller.Tick(ctx))
	got, err := db.Task(ctx, task.ID)
	requireReconcileOK(t, err)
	if gh.posts != 1 || got.ReconcileAction != "resolve_unmerged" {
		t.Fatalf("could not use merge recovery via uncertain anchor: posts=%d task=%+v", gh.posts, got)
	}
}

func TestGitHubReplyReservedMarkersDoNotSuppressOrdinaryProse(t *testing.T) {
	attention := store.Attention{ID: 2, TaskID: "test-task", Revision: 1, Kind: KindNeedsInput}
	repo, _ := repoResolver(true)(t.Context(), testRepo)
	marker := attentionMarker(attention)
	prose := "The literal " + audit.MarkerPrefix + "prefix appears in the docs."
	// The exact live marker trailing line is a quoted anchor: it strips for
	// ordinary and reconcile replies alike, and the reply keeps its identity
	// (task, attention id and revision) and its remaining annotations.
	got := firstResponse(attention, repo, "daemon-bot", marker, []github.Comment{
		{ID: 1, Author: "daemon-bot", Body: "a bot comment"},
		{ID: 2, Author: "maintainer", Body: "old prompt\n" + marker},
	}, "")
	if got == nil || got.Action != "reply" || got.Text != "old prompt" ||
		got.TaskID != attention.TaskID || got.AttentionID != attention.ID || got.Revision != attention.Revision {
		t.Fatalf("exact live marker did not strip to the annotated reply: %+v", got)
	}
	// Any other reserved trailing marker — an audit anchor or a foreign
	// attention anchor — is rejected wholesale, never treated as reply prose.
	for _, trailer := range []string{
		audit.ReconcileMarkerLine(attention.TaskID, attention.Revision),
		"<!-- clickvibe:attention id=999 rev=1 kind=needs_input -->",
	} {
		if got := firstResponse(attention, repo, "daemon-bot", marker, []github.Comment{
			{Author: "maintainer", Body: "reply\n" + trailer},
		}, ""); got != nil {
			t.Fatalf("reserved trailing marker was trusted: %+v", got)
		}
	}
	// Ordinary prose that merely mentions a marker prefix mid-text is never
	// suppressed.
	got = firstResponse(attention, repo, "daemon-bot", marker, []github.Comment{
		{Author: "maintainer", Body: prose},
	}, "")
	if got == nil || got.Action != "reply" || got.Text != prose {
		t.Fatalf("unexpected accepted reply: %+v", got)
	}
}

// bindReconcilePause mirrors the fresh-pause producers: it pauses the task
// inside one transaction and binds the sanitized cause to the reserved
// versioned immutable ref, the way runner.Engine.fail and the handoff pause
// do. The producer process is then gone — any later rendering must come
// from SQLite alone.
func bindReconcilePause(t *testing.T, ctx context.Context, db *store.Store, task store.Task, prompt string, cause error) (store.Attention, store.Task) {
	t.Helper()
	requireReconcileOK(t, db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		current.State, current.ResumeState, current.ReconcileReason = store.Reconcile, task.State, prompt
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		refs := map[string]string{store.AttentionCauseRef: audit.BindPauseCause(current, cause)}
		return tx.NewReconcileAttention(current, prompt, refs)
	}))
	attention, err := db.OpenAttention(ctx, task.ID)
	requireReconcileOK(t, err)
	fresh, err := db.Task(ctx, task.ID)
	requireReconcileOK(t, err)
	return attention, fresh
}

// freshPauseFixture installs a fake gh whose failure keeps the actionable
// DNS diagnosis and returns the typed CLI cause for the pause.
func freshPauseFixture(t *testing.T) error {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	requireReconcileOK(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
printf 'gh: could not resolve host github.com (HTTP 502)\n' >&2
exit 1
`), 0700))
	_, err := github.New(nil).Command(context.Background(), config.Repo{Repo: testRepo}, "gh", "fixture")
	if err == nil || !strings.Contains(err.Error(), "could not resolve host") {
		t.Fatalf("CLI control: %v", err)
	}
	return err
}

// TestReconcileGitHubFreshPauseCauseAcrossRestartAndModeFlip covers the
// fresh pause evidence in both HITL routes: the GitHub-comment channel —
// here driven by a poller that never saw the producer process, i.e. a
// restart — renders the durable ref evidence without any prompt parsing; a
// second restarted poller reuses the same evidence without a second POST;
// and the disabled fallback publishes the same evidence through the audit
// outbox. The untrusted prompt text never renders in either route.
func TestReconcileGitHubFreshPauseCauseAcrossRestartAndModeFlip(t *testing.T) {
	const prompt = "untrusted legacy pause prose about confidential matters"
	t.Run("live restart", func(t *testing.T) {
		ctx, db, task := fixture(t, store.Reviewing)
		task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.PendingEffect = "push:expected-head"
			task.PRNumber = 19
			return nil
		})
		requireReconcileOK(t, err)
		attention, task := bindReconcilePause(t, ctx, db, task, prompt, freshPauseFixture(t))

		// First contact after the producer is gone: a fresh poller renders
		// from SQLite only, keeping the actionable diagnosis.
		gh := &fakeGitHub{}
		first := &Poller{Store: db, GitHub: gh, Resolve: repoResolver(true)}
		requireReconcileOK(t, first.Notify(ctx, attention, task))
		if gh.posts != 1 {
			t.Fatalf("POST count = %d", gh.posts)
		}
		body := gh.comments[0].Body
		for _, want := range []string{"Phase: Code review", "could not resolve host github.com (HTTP 502)",
			"https://github.com/example/project/pull/19"} {
			if !strings.Contains(body, want) {
				t.Fatalf("pause body missing %q: %s", want, body)
			}
		}
		for _, unwanted := range []string{prompt, "confidential", "[withheld:"} {
			if strings.Contains(body, unwanted) {
				t.Fatalf("pause body contains %q: %s", unwanted, body)
			}
		}

		// A restarted poller on the same SQLite state: no second POST, the
		// reply anchor binds to the one delivered comment.
		second := &Poller{Store: db, GitHub: &fakeGitHub{comments: gh.comments}, Resolve: repoResolver(true)}
		requireReconcileOK(t, second.Tick(ctx))
		if gh.posts != 1 {
			t.Fatalf("restart reposted: %d", gh.posts)
		}
	})
	t.Run("fallback mode flip", func(t *testing.T) {
		ctx, db, task := fixture(t, store.Reviewing)
		task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.PendingEffect = "push:expected-head"
			return nil
		})
		requireReconcileOK(t, err)
		attention, _ := bindReconcilePause(t, ctx, db, task, prompt, freshPauseFixture(t))
		disabled := &Poller{Store: db, Publisher: audit.NewPublisher(db, nil, repoResolver(false), nil), Resolve: repoResolver(false)}
		requireReconcileOK(t, disabled.Tick(ctx))
		events, err := db.AuditEvents(ctx, 10)
		requireReconcileOK(t, err)
		if len(events) != 1 || events[0].Round != attention.Revision {
			t.Fatalf("fallback events: %+v, %v", events, err)
		}
		if !strings.Contains(events[0].Evidence, "could not resolve host github.com (HTTP 502)") ||
			strings.Contains(events[0].Evidence, "confidential") {
			t.Fatalf("fallback evidence lost the shared reader's evidence: %s", events[0].Evidence)
		}
	})
}

func TestReconcileGitHubGETBackoffWarningUsesAuditPrivacy(t *testing.T) {
	for _, endpoint := range []string{"actor", "comments"} {
		t.Run(endpoint, func(t *testing.T) {
			ctx, db, task := fixture(t, store.Reviewing)
			const historical = "synthetic previously resolved operator evidence"
			addReconcileReplyHistory(t, ctx, db, task, historical, 1)
			_, task = openReconcile(t, ctx, db, task, "review paused")
			dir := t.TempDir()
			counter := filepath.Join(dir, "calls")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CLICKVIBE_224_COUNTER", counter)
			t.Setenv("CLICKVIBE_224_HISTORY", historical)
			t.Setenv("CLICKVIBE_224_ENDPOINT", endpoint)
			requireReconcileOK(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
case "$4:$5:$6" in
	user:--method:GET)
		echo actor >> "$CLICKVIBE_224_COUNTER"
		if [ "$CLICKVIBE_224_ENDPOINT" = comments ]; then printf '%s\n' daemon-bot; exit 0; fi ;;
	*/comments:--method:GET)
		echo comments >> "$CLICKVIBE_224_COUNTER" ;;
	*) echo unexpected >> "$CLICKVIBE_224_COUNTER"; exit 80 ;;
esac
printf 'gh: temporary response (HTTP 503), %s\n' "$CLICKVIBE_224_HISTORY" >&2
: > "$CLICKVIBE_224_READY"
exit 1
`), 0700))
			poller := &Poller{Store: db, GitHub: github.New(nil), Resolve: repoResolver(true)}
			// Land the deadline only after the failing read has written its
			// complete stderr and the loop is inside the read-only backoff:
			// a fixed 350ms budget raced process spawn latency, which on
			// macOS regularly outlasted it and left the warning without any
			// attempt evidence behind.
			t.Setenv("CLICKVIBE_224_READY", filepath.Join(dir, "ready"))
			readCtx := newTriggerDeadline(ctx)
			fireDeadlineWhenFileAppears(t, readCtx, filepath.Join(dir, "ready"))
			err := poller.Tick(readCtx)
			var diagnostic github.Diagnostic
			operation := "resolve GitHub comment actor"
			if endpoint == "comments" {
				operation = "read GitHub issue comments"
			}
			if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &diagnostic) || !strings.Contains(err.Error(), operation) ||
				!strings.Contains(err.Error(), "HTTP 503") || !strings.Contains(err.Error(), "cancel=deadline") ||
				!strings.Contains(err.Error(), historical) {
				t.Fatal("GET backoff warning lost the safe deadline and evaluated evidence or withheld the quoted reply")
			}
			got, err := os.ReadFile(counter)
			requireReconcileOK(t, err)
			want := "actor\n"
			if endpoint == "comments" {
				want += "comments\n"
			}
			if string(got) != want {
				t.Fatal("GET failure triggered a retry or POST")
			}
			stillPaused, err := db.Task(ctx, task.ID)
			requireReconcileOK(t, err)
			if stillPaused.State != store.Reconcile {
				t.Fatal("failed read changed the pause state")
			}
		})
	}
}

// TestReconcileGitHubLegacyPromptIsMetadataOnly pins the stored-prompt
// contract: an attention persisted without the reserved cause ref (older
// stored prompts, static and recovery-only producers) renders through the
// centralized legacy fallback in both the live channel and the audit
// fallback — phase, the established safe numeric HTTP/exit metadata, the
// validated PR link and the shared policy's own instructions only. Its
// prose and its legacy command suffixes never render, and prose trust is
// never inferred from the prompt or its labels.
func TestReconcileGitHubLegacyPromptIsMetadataOnly(t *testing.T) {
	const prompt = "untrusted stage context: confidential evidence (HTTP 502). If the remote write did not happen, use resume."
	t.Run("live", func(t *testing.T) {
		ctx, db, task := fixture(t, store.Running)
		task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.PendingEffect = "push:abc123"
			task.PRNumber = 19
			task.PRURL = "https://private.example/unsafe-pr-url"
			return nil
		})
		requireReconcileOK(t, err)
		attention, task := openReconcile(t, ctx, db, task, prompt)
		gh := &fakeGitHub{}
		poller := &Poller{Store: db, GitHub: gh, Resolve: repoResolver(true)}
		requireReconcileOK(t, poller.Notify(ctx, attention, task))
		if gh.posts != 1 {
			t.Fatalf("POST count = %d", gh.posts)
		}
		body := gh.comments[0].Body
		for _, want := range []string{"Phase: Development",
			"https://github.com/example/project/pull/19", "`/resume`", "`/cancel`"} {
			if !strings.Contains(body, want) {
				t.Fatalf("pause body missing %q: %s", want, body)
			}
		}
		// The centralized legacy fallback retains the safe numeric status.
		for _, want := range []string{"http=502", "[withheld: stored failure detail]"} {
			if !strings.Contains(body, want) {
				t.Fatalf("pause body missing %q: %s", want, body)
			}
		}
		for _, unwanted := range []string{"confidential", "untrusted", "(HTTP 502)", task.PRURL,
			"use resume", "If the remote write", "`/retry-merge`", "`/resume --confirm`"} {
			if strings.Contains(body, unwanted) {
				t.Fatalf("pause body contains %q: %s", unwanted, body)
			}
		}
	})
	t.Run("fallback", func(t *testing.T) {
		ctx, db, task := fixture(t, store.Running)
		task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
			task.PendingEffect = "push:abc123"
			return nil
		})
		requireReconcileOK(t, err)
		attention, _ := openReconcile(t, ctx, db, task, prompt)
		disabled := &Poller{Store: db, Publisher: audit.NewPublisher(db, nil, repoResolver(false), nil), Resolve: repoResolver(false)}
		requireReconcileOK(t, disabled.Tick(ctx))
		events, err := db.AuditEvents(ctx, 10)
		requireReconcileOK(t, err)
		if len(events) != 1 || events[0].Kind != store.AuditReconcile || events[0].Round != attention.Revision {
			t.Fatalf("fallback milestone: %+v, %v", events, err)
		}
		var evidence struct {
			Phase string `json:"phase"`
			Cause string `json:"cause"`
		}
		if !json.Valid([]byte(events[0].Evidence)) || strings.Contains(events[0].Evidence, "confidential") ||
			strings.Contains(events[0].Evidence, "(HTTP 502)") {
			t.Fatalf("fallback evidence leaked prompt prose: %s", events[0].Evidence)
		}
		if err := json.Unmarshal([]byte(events[0].Evidence), &evidence); err != nil {
			t.Fatal(err)
		}
		// The centralized legacy fallback retains the safe numeric metadata
		// only; the prompt's prose never crosses.
		if evidence.Phase != store.Running || evidence.Cause != "[withheld: stored failure detail] (http=502)" {
			t.Fatalf("fallback evidence = %+v, want legacy numeric metadata only", evidence)
		}
	})
}

// TestReconcileGitHubPostWarningRetainsProxyCause pins the F21 proxy echo
// through the actual HITL POST warning: a real gh POST killed by an
// authenticated proxy's DNS failure keeps the typed single-shot
// classification and the source-provable proxy diagnosis in the safe
// warning, with the configured credentials redacted by the shared union
// sweep and the intact source confined to memory — no raw diagnostic and no
// credential escapes the warning boundary in any formatting, and the POST
// stays single-shot.
func TestReconcileGitHubPostWarningRetainsProxyCause(t *testing.T) {
	ctx, db, task := fixture(t, store.Reviewing)
	task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PendingEffect = "push:expected-head"
		task.PRNumber = 19
		task.PRURL = "https://private.example/unsafe-pr-url"
		return nil
	})
	requireReconcileOK(t, err)
	attention, task := openReconcile(t, ctx, db, task, "untrusted stored prompt")

	dir := t.TempDir()
	bodyPath := filepath.Join(dir, "bodies")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_GH_POST_BODIES", bodyPath)
	requireReconcileOK(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
case "$4:$5:$6" in
	user:*) printf '%s\n' daemon-bot ;;
	*/comments:--method:GET) printf '%s\n' '[[]]' ;;
	*/comments:-X:POST)
		printf '%s\n' "$8" >> "$TEST_GH_POST_BODIES"
		printf 'gh: could not resolve proxy using %s\n' "$HTTPS_PROXY" >&2
		exit 1 ;;
	*) exit 2 ;;
esac
`), 0700))
	c := github.New(repoResolver(true))
	c.Proxy = config.Proxy{URL: "http://fixture-user:fixture-pass@proxy.invalid:8080"}
	poller := &Poller{Store: db, GitHub: c, Resolve: repoResolver(true)}
	err = poller.Notify(ctx, attention, task)
	var raw github.Diagnostic
	if err == nil || errors.As(err, &raw) {
		t.Fatal("missing safe warning or raw diagnostic escaped the warning boundary")
	}
	for _, want := range []string{
		"post reconciliation comment",
		"gh mode=single-shot attempt=1 exit=1 stderr=complete class=permanent",
		"could not resolve proxy",
		"http://[REDACTED]@proxy.invalid:8080",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("warning lost %q: %v", want, err)
		}
	}
	for _, leaked := range []string{"fixture-pass", "fixture-user"} {
		for verb, formatted := range map[string]string{
			"%v": fmt.Sprintf("%v", err), "%+v": fmt.Sprintf("%+v", err), "%#v": fmt.Sprintf("%#v", err),
		} {
			if strings.Contains(formatted, leaked) {
				t.Errorf("%s formatting leaked %q: %q", verb, leaked, formatted)
			}
		}
	}
	body, err := os.ReadFile(bodyPath)
	requireReconcileOK(t, err)
	if got := strings.Count(string(body), "Phase:"); got != 1 {
		t.Fatalf("POST attempts = %d, want exactly one: %q", got, string(body))
	}
	for _, want := range []string{"Phase: Code review", "/resume", "/cancel"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("prompt missing %q: %s", want, string(body))
		}
	}
	if strings.Contains(string(body), "/resolve-unmerged") {
		t.Errorf("push pause offered the merge-only action: %s", string(body))
	}
	// The attempted-ref claim is durable: a second Notify never replays the
	// uncertain POST.
	requireReconcileOK(t, poller.Notify(ctx, attention, task))
	body, err = os.ReadFile(bodyPath)
	requireReconcileOK(t, err)
	if got := strings.Count(string(body), "Phase:"); got != 1 {
		t.Fatalf("second Notify replayed the POST: %q", string(body))
	}
}
