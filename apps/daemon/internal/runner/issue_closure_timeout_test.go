package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestIssueClosureTimeoutPersistsReconciliationReason(t *testing.T) {
	const head = "cafebabecafebabecafebabecafebabecafebabe"
	const frozenBase = "beefbac0beefbac0beefbac0beefbac0beefbac0"
	const mergeOID = "d1ce5edcd1ce5edcd1ce5edcd1ce5edcd1ce5edc"
	ctx := t.Context()
	dir := t.TempDir()
	callsPath := filepath.Join(dir, "calls")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_CALLS_PATH", callsPath)
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$GH_CALLS_PATH"
printf 'gh: connection reset after sending PATCH\nAuthorization: Bearer ghp_FIXTURE_TIMEOUT\n' >&2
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
			patchCtx, cancel := context.WithTimeout(effectCtx, 500*time.Millisecond)
			defer cancel()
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
	// The upstream final pass folds the client's intermediate [REDACTED]
	// into its placeholder while retaining the underlying phase and cause.
	const wantReason = "close source issue after PR merge: close issue testorg/project#9: context deadline exceeded: gh: connection reset after sending PATCH [凭据已省略]"
	if !strings.HasSuffix(stored.ReconcileReason, wantReason) || strings.ContainsAny(stored.ReconcileReason, "\r\n") ||
		strings.Contains(stored.ReconcileReason, "[REDACTED]") || strings.Contains(stored.ReconcileReason, "Bearer") {
		t.Fatal("persisted reason lost the closure phase or sanitized timeout diagnostic")
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || attention.Kind != hitl.KindReconcileRequired || attention.Prompt != stored.ReconcileReason {
		t.Fatalf("persisted reason did not reach the reconciliation prompt (error = %v)", err)
	}
}
