package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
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

type closureComments struct {
	bodies []string
}

func (f *closureComments) Actor(context.Context, config.Repo) (string, error) { return "bot", nil }

func (f *closureComments) Comments(context.Context, config.Repo, int) ([]github.Comment, error) {
	return nil, nil
}

func (f *closureComments) PostComment(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
	f.bodies = append(f.bodies, body)
	return github.Comment{ID: 1, Author: "bot", Body: body}, nil
}

func TestIssueClosureTimeoutPersistsReconciliationReason(t *testing.T) {
	const head = "cafebabecafebabecafebabecafebabecafebabe"
	const frozenBase = "beefbac0beefbac0beefbac0beefbac0beefbac0"
	const mergeOID = "d1ce5edcd1ce5edcd1ce5edcd1ce5edcd1ce5edc"
	ctx := t.Context()
	dir := t.TempDir()
	callsPath := filepath.Join(dir, "calls")
	readyPath := filepath.Join(dir, "ready")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_CALLS_PATH", callsPath)
	t.Setenv("GH_READY_PATH", readyPath)
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$GH_CALLS_PATH"
printf 'gh: connection reset after sending PATCH\nAuthorization: Bearer ghp_FIXTURE_TIMEOUT\n' >&2
: > "$GH_READY_PATH"
exec sleep 30
`), 0700); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(filepath.Join(dir, "state.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := config.Repo{Repo: "testorg/project", BaseBranch: "main"}
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{
		IssueKey: repo.Repo + "#9", Repo: repo.Repo, IssueNumber: 9,
		Title: "Source issue", State: store.Merging, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	seeded, _, err := db.Tasks(ctx, store.Filter{Repo: repo.Repo, State: store.Merging})
	if err != nil || len(seeded) != 1 {
		t.Fatalf("seeded merging tasks = %d, error = %v", len(seeded), err)
	}
	task, err := db.UpdateTask(ctx, seeded[0].ID, store.Merging, func(task *store.Task) error {
		task.Branch, task.PRNumber, task.ReviewedSHA = "cv/issue-9", 17, head
		task.ReviewedBaseSHA = frozenBase
		task.PendingEffect, task.ReconcileAction = "merge:"+head, "resume"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	client := github.New(nil)
	issueReads := 0
	host := finalizationHost{
		getPR: func(context.Context, config.Repo, int) (merge.PullRequest, error) {
			return merge.PullRequest{Number: task.PRNumber, URL: "https://example.test/pull/17", MergeCommitOID: mergeOID,
				State: "merged", HeadSHA: head, HeadBranch: task.Branch, BaseBranch: repo.BaseBranch}, nil
		},
		getCommit: func(_ context.Context, gotRepo config.Repo, oid string) (merge.Commit, error) {
			if gotRepo.Repo != repo.Repo || oid != mergeOID {
				t.Fatalf("read wrong merged commit %s %s", gotRepo.Repo, oid)
			}
			return merge.Commit{SHA: mergeOID, Parents: []string{frozenBase, head}}, nil
		},
		getIssue: func(context.Context, config.Repo, string) (discovery.Issue, error) {
			issueReads++
			return discovery.Issue{Repo: repo.Repo, Number: task.IssueNumber, State: "open"}, nil
		},
		closeIssue: func(effectCtx context.Context, repo config.Repo, number int) error {
			// Land the deadline only after the fake gh has written the call
			// record and its stderr and is parked in exec sleep: a fixed
			// 500ms budget raced process spawn latency, which on macOS
			// regularly won and left the test without any call record.
			patchCtx := newTriggerDeadline(effectCtx)
			fireDeadlineWhenFileAppears(t, patchCtx, readyPath)
			err := client.CloseIssue(patchCtx, repo, number)
			if !errors.Is(err, context.DeadlineExceeded) || effectCtx.Err() != nil {
				t.Fatalf("PATCH error = %v, engine context error = %v", err, effectCtx.Err())
			}
			return err
		},
	}
	engine := &Engine{Store: db, GitHub: host,
		ResolveRepo: func(context.Context, string) (config.Repo, error) { return repo, nil }}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(callsPath)
	const wantCall = "api --hostname github.com repos/testorg/project/issues/9 --method PATCH -f state=closed -f state_reason=completed\n"
	if err != nil || string(calls) != wantCall || issueReads != 1 {
		t.Fatalf("gh calls = %q, read error = %v, issue inspections = %d", calls, err, issueReads)
	}

	stored, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.Reconcile || stored.ResumeState != store.Merging ||
		stored.PendingEffect != "close_issue:"+head || stored.ReconcileAction != "" {
		t.Fatalf("wrong closure reconciliation state: %+v", stored)
	}
	// The persisted reason keeps the closure phase and the folded, redacted
	// timeout diagnostic on one durable line: the actionable deadline and
	// connection-reset facts stay, the credential capture never crosses.
	for _, want := range []string{"close source issue after PR merge", "context deadline exceeded",
		"connection reset after sending PATCH"} {
		if !strings.Contains(stored.ReconcileReason, want) {
			t.Fatalf("persisted reason lost %q: %q", want, stored.ReconcileReason)
		}
	}
	if strings.ContainsAny(stored.ReconcileReason, "\r\n") ||
		strings.Contains(stored.ReconcileReason, "Bearer") ||
		strings.Contains(stored.ReconcileReason, "ghp_") {
		t.Fatal("persisted reason lost the closure phase or sanitized timeout diagnostic")
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || attention.Kind != hitl.KindReconcileRequired || attention.Prompt != stored.ReconcileReason {
		t.Fatalf("persisted reason did not reach the reconciliation prompt (error = %v)", err)
	}
	// The pause evidence is bound to the attention's exact (current) task
	// revision, and the rendered comment retains the safe typed cause plus
	// the valid instructions for the pending issue-closure operation.
	if attention.Revision != stored.Revision {
		t.Fatalf("reconcile evidence revision %d does not match the current task revision %d",
			attention.Revision, stored.Revision)
	}
	// The reserved versioned ref on the current attention revision carries
	// the merging phase and the safe typed timeout cause.
	phase, bound, ok := audit.PauseEvidence(attention)
	if !ok || phase != store.Merging {
		t.Fatalf("PauseEvidence ok=%v phase=%q, want the merging phase bound to the current ref", ok, phase)
	}
	if !strings.Contains(bound.String(), "cancel=deadline") ||
		!strings.Contains(bound.String(), "connection reset after sending PATCH") ||
		strings.Contains(bound.String(), "ghp_") {
		t.Fatalf("current-ref cause lost the safe timeout diagnostic: %q", bound.String())
	}
	comments := &closureComments{}
	poller := &hitl.Poller{Store: db, GitHub: comments,
		Resolve: func(context.Context, string) (config.Repo, error) {
			return config.Repo{Repo: repo.Repo, Enabled: true, GitHubCommentFeedback: true,
				AuthorizedResponders: []string{"maintainer"}}, nil
		}}
	if err := poller.Tick(ctx); err != nil || len(comments.bodies) != 1 {
		t.Fatalf("reconcile comment: %v, %d", err, len(comments.bodies))
	}
	body := comments.bodies[0]
	for _, want := range []string{"Phase: Merge", "cancel=deadline", "connection reset after sending PATCH",
		"recover the source issue closure", "`/resume`", "`/cancel`",
		fmt.Sprintf("<!-- clickvibe:attention id=%d rev=%d kind=reconcile_required -->", attention.ID, attention.Revision)} {
		if !strings.Contains(body, want) {
			t.Fatalf("rendered comment lost %q: %q", want, body)
		}
	}
	for _, banned := range []string{"ghp_", "[withheld:", "`/resolve-unmerged`", "/retry-merge", "close_issue:"} {
		if strings.Contains(body, banned) {
			t.Fatalf("rendered comment leaked or misprojected %q: %q", banned, body)
		}
	}
}
