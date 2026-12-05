package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestNodeInfoCountsUnattachedRunnerRecords(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	startChild := func() *exec.Cmd {
		child := exec.CommandContext(ctx, "sleep", "60")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if child.ProcessState == nil {
				_ = child.Process.Kill()
				_ = child.Wait()
			}
		})
		return child
	}
	lead, worker := startChild(), startChild()
	leadMarker, err := sysproc.ProcessMarker(ctx, lead.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	workerMarker, err := sysproc.ProcessMarker(ctx, worker.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	shims := filepath.Join(root, "shims")
	leadDir := filepath.Join(shims, "lead")
	for _, meta := range []shim.Meta{
		{Dir: leadDir, ShimID: "lead", TaskID: "task", ChildPID: lead.Process.Pid, ChildStartTime: leadMarker},
		{Dir: filepath.Join(shims, "worker"), ShimID: "worker", TaskID: "task", ChildPID: worker.Process.Pid, ChildStartTime: workerMarker},
	} {
		if err := os.MkdirAll(meta.Dir, 0700); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(meta.Dir, "meta.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	repos := service.Repos{Store: db}
	rt := &service.Runtime{Repos: repos}
	_, runners, err := adoptRunners(ctx, ctx, rt, nil, root)
	if err != nil {
		t.Fatal(err)
	}
	handler := newControlHandler(config.Config{ControlToken: "test-token"}, repos, rt, func() {})

	check := func(wantRunners, wantSlots int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/node/info", nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("node info returned %d: %s", rec.Code, rec.Body)
		}
		var info struct {
			UnattachedRunners *int `json:"unattached_runners"`
			ActiveRunners     int  `json:"active_runners"`
			Slots             struct {
				Used *int `json:"used"`
			} `json:"slots"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
			t.Fatal(err)
		}
		if info.UnattachedRunners == nil || *info.UnattachedRunners != wantRunners ||
			info.Slots.Used == nil || *info.Slots.Used != wantSlots || info.ActiveRunners != wantSlots {
			t.Fatalf("want %d unattached runners, %d slots used and %d active runners, got %s",
				wantRunners, wantSlots, wantSlots, rec.Body)
		}
	}

	check(2, 1)
	if err := worker.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = worker.Wait() // Expected to return the signal that terminated the worker.
	runners.refresh(ctx, db)
	check(1, 1)

	exit, err := json.Marshal(shim.Exit{FinishedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leadDir, "exit.json"), exit, 0600); err != nil {
		t.Fatal(err)
	}
	runners.refresh(ctx, db)
	check(1, 1) // An exit record alone cannot clear a matching live child.
	if err := lead.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = lead.Wait()
	runners.refresh(ctx, db)
	check(0, 0)
}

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
	unresolvedDir := t.TempDir()
	metadata := filepath.Join(unresolvedDir, "meta.json")
	if err := os.WriteFile(metadata, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	runners["task"] = []shim.Meta{{Dir: root, ShimPID: os.Getpid(), ShimStartTime: identity,
		ChildPID: os.Getpid(), ChildStartTime: "previous"}, {Dir: unresolvedDir, ShimID: "unresolved"}}
	runners.refresh(ctx, db)
	if used, err := db.ActiveCount(ctx); err != nil || used != 1 {
		t.Fatalf("held slots while the Shim is still live = %d, err = %v", used, err)
	}
	if count := db.UnattachedRunners(); count != 2 {
		t.Fatalf("live Shim and unresolved runner count = %d, want 2", count)
	}
	if err := os.Remove(metadata); err != nil {
		t.Fatal(err)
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
