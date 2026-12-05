package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestRunnerAvailabilitySeparatesCompletedDeadAndUnverified(t *testing.T) {
	now := time.Now().UTC()
	identity, err := sysproc.ProcessMarker(t.Context(), os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name          string
		childMarker   string
		started       time.Time
		exit          *shim.Exit
		wantAvailable bool
		wantError     bool
	}{
		{name: "valid offline exit", childMarker: "previous", started: now, exit: &shim.Exit{ExitCode: 0, FinishedAt: now}, wantAvailable: true},
		{name: "both identities gone", childMarker: "previous", started: now},
		{name: "orphan live child", childMarker: identity, started: now, wantError: true},
		{name: "missing marker", started: now, wantError: true},
		{name: "incomplete startup", wantError: true},
		{name: "incomplete exit record", childMarker: "previous", started: now, exit: &shim.Exit{}, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if test.exit != nil {
				data, err := json.Marshal(test.exit)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "exit.json"), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			meta := shim.Meta{Dir: dir, StartedAt: test.started, ProtocolVersion: shim.ProtocolVersion,
				ShimPID: os.Getpid(), ShimStartTime: "previous",
				ChildPID: os.Getpid(), ChildStartTime: test.childMarker}
			if have, err := runnerAvailable(t.Context(), meta); have != test.wantAvailable || (err != nil) != test.wantError {
				t.Fatalf("availability = %v, err = %v", have, err)
			}
		})
	}
}

func TestUnattachedActorsReserveOneSlotUntilTheyExit(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	identity, err := sysproc.ProcessMarker(ctx, os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	meta := shim.Meta{Dir: root, ChildPID: os.Getpid(), ChildStartTime: identity}
	runners := unattachedRunners{"task": {meta, meta}}
	runners.refresh(ctx, db)
	if used, err := db.ActiveCount(ctx); err != nil || used != 1 {
		t.Fatalf("held slots = %d, err = %v", used, err)
	}
	runners["task"] = []shim.Meta{{Dir: root, ShimPID: os.Getpid(), ShimStartTime: identity,
		ChildPID: os.Getpid(), ChildStartTime: "previous"}}
	runners.refresh(ctx, db)
	if used, err := db.ActiveCount(ctx); err != nil || used != 1 {
		t.Fatalf("held slots while the Shim is still live = %d, err = %v", used, err)
	}
	exit, err := json.Marshal(shim.Exit{FinishedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "exit.json"), exit, 0600); err != nil {
		t.Fatal(err)
	}
	runners.refresh(ctx, db)
	if used, err := db.ActiveCount(ctx); err != nil || used != 0 {
		t.Fatalf("held slots after exit = %d, err = %v", used, err)
	}
}

func TestUnboundCancelledReviewerKeepsClaimsPaused(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	const repo = "fixture/unbound"
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{IssueKey: repo + "#1", Repo: repo, IssueNumber: 1, State: store.Cancelled},
		{IssueKey: repo + "#2", Repo: repo, IssueNumber: 2, State: store.Queued},
	}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{State: store.Cancelled})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("load cancelled task: tasks=%v err=%v", tasks, err)
	}
	marker, err := sysproc.ProcessMarker(ctx, os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "shims", "unbound-reviewer")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	meta := shim.Meta{ProtocolVersion: shim.ProtocolVersion, Dir: dir, ShimID: filepath.Base(dir),
		TaskID: tasks[0].ID, Role: "reviewer", Kind: shim.KindDuplex, RunID: "1",
		ChildPID: os.Getpid(), ChildStartTime: marker, ShimPID: os.Getpid(), ShimStartTime: marker,
		StartedAt: now}
	body, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
	adopted, unresolved, err := adoptRunners(ctx, ctx, service.NewRuntime(service.Repos{Store: db}),
		&runner.Engine{}, root)
	if err != nil || len(adopted) != 0 || len(unresolved[tasks[0].ID]) != 1 {
		t.Fatalf("startup claimed an unverified live process: adopted=%d unresolved=%d err=%v", len(adopted), len(unresolved), err)
	}
	if _, claimed, err := db.Claim(ctx, 4, []string{repo}); err != nil || claimed {
		t.Fatalf("claimed while an unverified process was live: claimed=%t err=%v", claimed, err)
	}
}

// TestMarkAttachFailureBindsFreshPauseCause covers the fresh pause in the
// handoff route: a runner attach failure moves the task to Reconcile inside
// one transaction that also binds the sanitized cause to the reserved
// versioned attention ref — the actionable typed CLI diagnosis survives,
// the credential is withheld, and the untrusted prompt prose never renders.
// The pause evidence stays readable from SQLite alone, so a restarted
// daemon's HITL channel renders exactly what the producer bound.
func TestMarkAttachFailureBindsFreshPauseCause(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	const repo = "fixture/handoff"
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{IssueKey: repo + "#1", Repo: repo, IssueNumber: 1, Title: "fixture", State: store.Reviewing},
	}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{State: store.Reviewing})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("seed reviewing task: %v (%d)", err, len(tasks))
	}
	task := tasks[0]

	// A real gh failure keeps the actionable DNS diagnosis and drops the
	// credential into the typed redaction path.
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(`#!/bin/sh
printf 'gh: could not resolve host github.com (HTTP 502), Authorization: SynthAttachCredential\n' >&2
exit 1
`), 0700); err != nil {
		t.Fatal(err)
	}
	_, cause := github.New(nil).Command(ctx, config.Repo{Repo: repo}, "gh", "fixture")
	if cause == nil || !strings.Contains(cause.Error(), "could not resolve host") ||
		strings.Contains(cause.Error(), "SynthAttachCredential") {
		t.Fatalf("CLI control: %v", cause)
	}

	if err := markAttachFailure(ctx, db, task, cause); err != nil {
		t.Fatalf("markAttachFailure: %v", err)
	}
	fresh, err := db.Task(ctx, task.ID)
	if err != nil || fresh.State != store.Reconcile || fresh.ResumeState != store.Reviewing {
		t.Fatalf("state=%s resume=%s err=%v", fresh.State, fresh.ResumeState, err)
	}
	attention, err := db.OpenAttention(ctx, task.ID)
	if err != nil || attention.Kind != hitl.KindReconcileRequired {
		t.Fatalf("attention = %+v, %v", attention, err)
	}
	phase, bound, ok := audit.PauseEvidence(attention)
	if !ok || phase != store.Reviewing {
		t.Fatalf("PauseEvidence ok=%v phase=%q: handoff cause did not cross SQLite atomically", ok, phase)
	}
	if !strings.Contains(bound.String(), "could not resolve host github.com (HTTP 502)") ||
		strings.Contains(bound.String(), "SynthAttachCredential") {
		t.Fatalf("bound evidence = %q, want the actionable redacted diagnosis", bound.String())
	}
	// The rendered pause carries the durable evidence, never the prompt.
	body := audit.RenderReconcile(phase, bound)
	if !strings.Contains(body, "Cause: ") || strings.Contains(body, runner.HandoffFailure(store.Reviewing, cause)) {
		t.Fatalf("rendered pause = %q", body)
	}
}
