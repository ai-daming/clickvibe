package audit

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type commentFunc func(context.Context, config.Repo, int, string) (github.Comment, error)

func (f commentFunc) PostComment(ctx context.Context, repo config.Repo, issue int, body string) (github.Comment, error) {
	return f(ctx, repo, issue, body)
}

const (
	publisherHead  = "abcdef0123456789abcdef0123456789abcdef01"
	publisherReply = "private reply from the operator"
)

func openPublisherStore(t *testing.T, path string) *store.Store {
	t.Helper()
	db, err := store.Open(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedPublisherTask(t *testing.T, db *store.Store) store.Task {
	t.Helper()
	err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO tasks
			(id,issue_key,repo,issue_number,title,state,created_at,updated_at,reply_text,review_report,pr_body)
			VALUES ('task-1','org/repo#8','org/repo',8,'unrelated title','reviewing',0,0,?,
			        'unrelated review report','unrelated PR body')`, publisherReply)
		return err
	})
	requirePublisherOK(t, err)
	task, err := db.Task(t.Context(), "task-1")
	requirePublisherOK(t, err)
	return task
}

func requirePublisherOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func waitPublisher[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for publisher")
		var zero T
		return zero
	}
}

func startPublisher(ctx context.Context, p *Publisher) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()
	return done
}

func TestPublisherLegacyOnceAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.db")
	db := openPublisherStore(t, path)
	task := seedPublisherTask(t, db)
	legacy := store.AuditEvent{TaskID: task.ID, Kind: store.AuditReview, Key: "review/run=42", Round: 42, Decision: store.AuditApprove}
	requirePublisherOK(t, db.EnqueueAuditEvent(t.Context(), legacy))

	postErr := diagnosticFixture(t, "printf '%s\\n' '"+publisherReply+"' >&2\nexit 1\n", config.Proxy{})
	posts := make(chan string, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var warnings bytes.Buffer
	poster := commentFunc(func(_ context.Context, repo config.Repo, issue int, body string) (github.Comment, error) {
		posts <- body
		cancel()
		if issue != 8 || repo.Repo != "org/repo" || repo.GHConfigDir != "local-config" {
			t.Errorf("unexpected route: %q #%d", repo.Repo, issue)
		}
		return github.Comment{}, postErr
	})
	p := NewPublisher(db, poster, func(_ context.Context, slug string) (config.Repo, error) {
		return config.Repo{Repo: slug, GHConfigDir: "local-config"}, nil
	}, slog.New(slog.NewTextHandler(&warnings, nil)))
	waitPublisher(t, startPublisher(ctx, p))
	body := waitPublisher(t, posts)
	want := "🤖 ClickVibe — independent review\n\nDecision: APPROVE\nReviewer run: 42\n\n" +
		"<!-- clickvibe:audit task=task-1 kind=review key=review/run=42 -->\n"
	if body != want {
		t.Fatalf("legacy body = %q, want %q", body, want)
	}
	logs := warnings.String()
	if strings.Contains(logs, publisherReply) || !strings.Contains(logs, "exit=1") ||
		!strings.Contains(logs, reasonPrivate) || !strings.Contains(logs, "post comment") {
		t.Fatalf("unsafe or incomplete shutdown diagnostic: %q", logs)
	}

	requirePublisherOK(t, db.Close())
	db = openPublisherStore(t, path)
	requirePublisherOK(t, db.EnqueueAuditEvent(t.Context(), legacy))
	pending, err := db.AuditEvents(t.Context(), 10)
	requirePublisherOK(t, err)
	if len(pending) != 0 {
		t.Fatalf("previously attempted event returned after reopen: %+v", pending)
	}
	ctx, cancelRestart := context.WithCancel(t.Context())
	defer cancelRestart()
	p = NewPublisher(db, commentFunc(func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
		posts <- body
		cancelRestart()
		return github.Comment{}, nil
	}), nil, nil)
	requirePublisherOK(t, p.EnqueueMerge(ctx, task, 7, publisherHead))
	waitPublisher(t, startPublisher(ctx, p))
	body = waitPublisher(t, posts)
	if !strings.Contains(body, "before closing it") || !strings.HasSuffix(body,
		"<!-- clickvibe:audit task=task-1 kind=merged key=merge/pr=7:head="+publisherHead+" -->\n") {
		t.Fatalf("expected the next milestone after reopen, got %q", body)
	}
}

func TestPublisherReviewRedactionAndNonblockingEnqueue(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	posts := make(chan string, 3)
	first := true
	p := NewPublisher(db, commentFunc(func(ctx context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
		posts <- body
		if first {
			first = false
			<-ctx.Done()
		}
		return github.Comment{}, nil
	}), nil, nil)
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 42, 2, 7, publisherHead, review.Verdict{
		Decision: review.ChangesRequired,
		Summary:  "Verify token ghp_FixturePassword at <tag> and @maintainer",
		Findings: []string{"source repeated " + publisherReply, "Fix docs/issue-contract.md"},
	}))
	pending, err := db.AuditEvents(ctx, 10)
	requirePublisherOK(t, err)
	if len(pending) != 1 || pending[0].Version != store.AuditEventVersion ||
		pending[0].Round != 42 || strings.Contains(pending[0].Evidence, publisherReply) ||
		strings.Contains(pending[0].Evidence, "ghp_FixturePassword") {
		t.Fatalf("expected one sanitized v1 review event: %+v", pending)
	}
	done := startPublisher(ctx, p)
	defer func() {
		cancel()
		waitPublisher(t, done)
	}()
	body := waitPublisher(t, posts)
	for _, want := range []string{
		"REQUEST_CHANGES (round 2)", "https://github.com/org/repo/pull/7",
		"Reviewed HEAD: " + publisherHead, "Reviewer run: 42",
		"token [REDACTED]", "&lt;tag&gt;", "&#64;maintainer",
		labelPrivate, "Fix docs/issue-contract.md", "key=review/run=42 -->",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q: %s", want, body)
		}
	}
	for _, secret := range []string{publisherReply, "ghp_FixturePassword", "@maintainer", "unrelated"} {
		if strings.Contains(body, secret) {
			t.Errorf("outbound body leaked %q", secret)
		}
	}

	enqueueCtx, stopEnqueue := context.WithTimeout(ctx, time.Second)
	defer stopEnqueue()
	requirePublisherOK(t, p.EnqueueReview(enqueueCtx, task, 43, 2, 7, publisherHead, review.Verdict{Decision: review.Wait}))
	pending, err = db.AuditEvents(enqueueCtx, 10)
	requirePublisherOK(t, err)
	if len(pending) != 1 || pending[0].Round != 43 || pending[0].Decision != store.AuditWait {
		t.Fatalf("expected WAIT enqueued while first POST is blocked: %+v", pending)
	}
}

func TestPublisherReconcileGatesRevisionAndWithholdsLegacyCause(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	requirePublisherOK(t, db.SetAttention(t.Context(), task.ID, store.Reviewing, store.Reconcile, store.AttentionReconcile, "private legacy prompt"))
	task, err := db.Task(t.Context(), task.ID)
	requirePublisherOK(t, err)
	attention, err := db.OpenAttention(t.Context(), task.ID)
	requirePublisherOK(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	posts := make(chan string, 1)
	p := NewPublisher(db, commentFunc(func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
		posts <- body
		cancel()
		return github.Comment{}, nil
	}), nil, nil)
	cause := errors.New("HTTP 503 " + publisherReply)
	requirePublisherOK(t, p.EnqueueReconcile(ctx, task, attention.Revision+1, cause))
	requirePublisherOK(t, p.EnqueueReconcile(ctx, task, attention.Revision, cause))
	waitPublisher(t, startPublisher(ctx, p))
	body := waitPublisher(t, posts)
	for _, want := range []string{"Phase: Code review", "http=503", ReconcileMarkerLine(task.ID, attention.Revision)} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q: %s", want, body)
		}
	}
	for _, forbidden := range []string{publisherReply, "private legacy prompt", "/resolve-unmerged"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("reconcile body contains %q", forbidden)
		}
	}
}

func TestPublisherUntrustedEvidenceFallsBackToMetadata(t *testing.T) {
	task := store.Task{ID: "task-1"}
	for _, event := range []store.AuditEvent{
		{Version: 0, Evidence: `{"round":1,"pr":7,"head":"` + publisherHead + `","summary":"old body"}`},
		{Version: 28, Evidence: `{"round":1,"pr":7,"head":"` + publisherHead + `","summary":"old body"}`},
		{Version: 1, Evidence: `{"round":1,"pr":7,"head":"` + publisherHead + `","summary":"old body","body":"legacy data"}`},
		{Version: 1, Evidence: `{"round":1,"summary":"old body"`},
	} {
		event.TaskID, event.Kind, event.Key, event.Round = task.ID, store.AuditReview, "review/run=9", 9
		body := renderEvent(event, task, "org/repo")
		if !strings.Contains(body, "Reviewer run: 9") || strings.Contains(body, "old body") || strings.Contains(body, "/pull/") {
			t.Errorf("version %d rendered non-static body: %q", event.Version, body)
		}
	}
}
