package hitl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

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
		name, reply string
		history     int
		source      string
		wantStatus  bool
	}{
		{"legacy", historicalReply, 1, "complete", true},
		{"current", currentReply, 1, "complete", true},
		{"clipped", currentReply, 1, "truncated", false},
		// History over cap fails the one pre-write snapshot closed, so even
		// benign stderr prose is withheld from the post warning.
		{"overcap", "transient backend outage", 65, "complete", false},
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
			requireReconcileOK(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
case "$4:$5:$6" in
	user:*) printf '%s\n' daemon-bot ;;
	*/comments:--method:GET) printf '%s\n' '[[]]' ;;
	*/comments:-X:POST)
		printf 'POST\n%s\n' "$8" >> "$TEST_GH_COMMENT_BODIES"
		printf 'gh: denied (HTTP 503): %s' "$TEST_GH_PRIVATE_REPLY" >&2
		if [ "$TEST_GH_STDERR_SOURCE" = truncated ]; then printf ' %09000d' 0 >&2; fi
		printf '\n' >&2
		exit 1 ;;
	*) exit 2 ;;
esac
`), 0700))
			poller := &Poller{Store: db, GitHub: github.New(repoResolver(true)), Resolve: repoResolver(true)}
			err = poller.Notify(ctx, attention, task)
			var raw github.Diagnostic
			if err == nil || !strings.Contains(err.Error(), "exit=1 stderr="+tc.source+" class=transient") || errors.As(err, &raw) {
				t.Fatalf("warning lacks the safe CLI classification or exposes the underlying diagnostic: %v", err)
			}
			if strings.Contains(err.Error(), "HTTP 503") != tc.wantStatus {
				t.Fatalf("unexpected status attribution: %v", err)
			}
			for _, formatted := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err)} {
				if strings.Contains(formatted, tc.reply) || strings.Contains(formatted, "gh: denied") {
					t.Fatalf("private stderr in warning: %s", formatted)
				}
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
			for _, want := range []string{"Phase: Code review", "http=502", "/resume", "https://github.com/example/project/pull/19"} {
				if !strings.Contains(body, want) {
					t.Errorf("prompt missing %q: %s", want, body)
				}
			}
			for _, unwanted := range []string{tc.reply, "untrusted phase", task.PRURL, "/resolve-unmerged"} {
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
	if !strings.Contains(body, "Phase: Merge") || !strings.Contains(body, "/resume") ||
		!strings.Contains(body, "/resolve-unmerged") || strings.Contains(body, "confidential replay evidence") {
		t.Fatalf("unsafe merge pause: %s", body)
	}
	gh.comments = append(gh.comments, github.Comment{
		ID: 11, Author: "maintainer", Body: "/resolve-unmerged", CreatedAt: gh.comments[0].CreatedAt,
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
	prose := "The literal " + audit.MarkerPrefix + "prefix appears in the docs."
	comments := []github.Comment{
		{Author: "daemon-bot", Body: "a bot comment"},
		{Author: "maintainer", Body: "old prompt\n" + attentionMarker(attention)},
		{Author: "maintainer", Body: "old audit\n" + audit.ReconcileMarkerLine(attention.TaskID, attention.Revision)},
		{Author: "maintainer", Body: prose},
	}
	got := firstResponse(attention, repo, "daemon-bot", attentionMarker(attention), comments, "")
	if got == nil || got.Action != "reply" || got.Text != prose {
		t.Fatalf("unexpected accepted reply: %+v", got)
	}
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
exit 1
`), 0700))
			poller := &Poller{Store: db, GitHub: github.New(nil), Resolve: repoResolver(true)}
			readCtx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
			defer cancel()
			err := poller.Tick(readCtx)
			var diagnostic github.Diagnostic
			operation := "resolve GitHub comment actor"
			if endpoint == "comments" {
				operation = "read GitHub issue comments"
			}
			if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &diagnostic) || !strings.Contains(err.Error(), operation) ||
				!strings.Contains(err.Error(), "HTTP 503") || !strings.Contains(err.Error(), "cancel=deadline") ||
				strings.Contains(err.Error(), historical) {
				t.Fatal("GET backoff warning did not preserve safe evidence and deadline or exposed task-private evidence")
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

// TestReconcileGitHubPauseStripsLegacySuffixOnce pins the one distinct
// integrated pause assertion: a legacy persisted prompt still advertising a
// command suffix is stripped exactly once before the #224 privacy render,
// so the posted pause carries the safe cause, the validated PR link and the
// shared policy's own instructions — never the raw prompt or its suffix.
func TestReconcileGitHubPauseStripsLegacySuffixOnce(t *testing.T) {
	ctx, db, task := fixture(t, store.Running)
	task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.PendingEffect = "push:abc123"
		task.PRNumber = 19
		task.PRURL = "https://private.example/unsafe-pr-url"
		return nil
	})
	requireReconcileOK(t, err)
	const prompt = "untrusted stage context: confidential evidence (HTTP 502). If the remote write did not happen, use resume."
	attention, task := openReconcile(t, ctx, db, task, prompt)
	gh := &fakeGitHub{}
	poller := &Poller{Store: db, GitHub: gh, Resolve: repoResolver(true)}
	requireReconcileOK(t, poller.Notify(ctx, attention, task))
	if gh.posts != 1 {
		t.Fatalf("POST count = %d", gh.posts)
	}
	body := gh.comments[0].Body
	for _, want := range []string{"Phase: Development", "http=502",
		"https://github.com/example/project/pull/19", "`/resume --confirm`"} {
		if !strings.Contains(body, want) {
			t.Fatalf("pause body missing %q: %s", want, body)
		}
	}
	for _, unwanted := range []string{"confidential", "untrusted", "(HTTP 502)", task.PRURL,
		"use resume", "If the remote write"} {
		if strings.Contains(body, unwanted) {
			t.Fatalf("pause body contains %q: %s", unwanted, body)
		}
	}
}
