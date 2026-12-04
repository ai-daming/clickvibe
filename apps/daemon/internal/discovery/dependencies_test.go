package discovery

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestScanQueuesNewAndWaitingTasksAfterLocalMerge(t *testing.T) {
	ctx := t.Context()
	repo := testRepo()
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 50)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	sameRepo := issueKey(repo.Repo, 11)
	crossRepo := issueKey("other/service", 12)
	remoteOnly := issueKey("external/service", 13)
	const refs = "Depends-on: #11, Other/Service#12, external/service#13"
	src := &fakeSource{
		listed: []Issue{{Number: 20, State: "open", Body: refs, CreatedAt: now}},
		issues: map[string]Issue{
			sameRepo:   {Repo: repo.Repo, Number: 11, State: "open"},
			crossRepo:  {Repo: "other/service", Number: 12, State: "open"},
			remoteOnly: {Repo: "external/service", Number: 13, State: "open"},
		},
	}
	scanner := Scanner{Source: src, Store: db, Now: func() time.Time { return now }}
	if err := scanner.Scan(ctx, repo); err != nil {
		t.Fatal(err)
	}
	waiting, err := db.WaitingTasks(ctx, repo.Repo)
	if err != nil || len(waiting) != 1 {
		t.Fatalf("waiting tasks = %v, %v", waiting, err)
	}

	now = now.Add(time.Minute)
	for _, task := range []store.Task{
		{IssueKey: sameRepo, Repo: repo.Repo, IssueNumber: 11, State: store.Merged, CreatedAt: now},
		{IssueKey: crossRepo, Repo: "other/service", IssueNumber: 12, State: store.Merged, CreatedAt: now},
	} {
		if _, err := db.GetOrStartCursor(ctx, task.Repo, now); err != nil {
			t.Fatal(err)
		}
		if err := db.CommitDiscovery(ctx, task.Repo, now, []store.Task{task}, nil); err != nil {
			t.Fatal(err)
		}
	}
	src.baseCalls = nil
	if err := scanner.Scan(ctx, repo); err != nil {
		t.Fatal(err)
	}
	stillWaiting, err := db.WaitingTasks(ctx, repo.Repo)
	if err != nil || len(stillWaiting) != 1 || stillWaiting[0].ID != waiting[0].ID ||
		!slices.Equal(src.baseCalls, []string{remoteOnly}) {
		t.Fatalf("open third dependency must keep the original task waiting; waiting=%v calls=%v err=%v", stillWaiting, src.baseCalls, err)
	}

	now = now.Add(time.Minute)
	src.issues[remoteOnly] = Issue{Repo: "external/service", Number: 13, State: "closed"}
	src.listed = append(src.listed, Issue{Number: 21, State: "open", Body: refs, CreatedAt: now})
	src.baseCalls = nil
	if err := scanner.Scan(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(src.baseCalls, []string{remoteOnly}) || len(src.depsCalls) != 0 {
		t.Fatalf("expected only one GitHub read for the shared remote-only dependency; base=%v native=%v", src.baseCalls, src.depsCalls)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{Repo: repo.Repo, State: store.Queued})
	if err != nil || len(tasks) != 2 {
		t.Fatalf("queued tasks = %v, %v", tasks, err)
	}
	for _, task := range tasks {
		if task.IssueNumber == 20 && task.ID == waiting[0].ID {
			return
		}
	}
	t.Fatalf("original waiting task %s was not queued", waiting[0].ID)
}

func TestScanLeavesOpenUnmergedDependenciesWaiting(t *testing.T) {
	ctx := t.Context()
	repo := testRepo()
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 50)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	for i, state := range []string{store.Cancelled, store.ReadyToMerge, store.Reconcile, store.Running} {
		t.Run(state, func(t *testing.T) {
			depNumber, childNumber := i+1, i+100
			dep := issueKey(repo.Repo, depNumber)
			child := store.Task{
				IssueKey: issueKey(repo.Repo, childNumber), Repo: repo.Repo, IssueNumber: childNumber,
				State: store.WaitingDeps, CreatedAt: now, DependsOn: []string{dep},
			}
			if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{
				{IssueKey: dep, Repo: repo.Repo, IssueNumber: depNumber, State: state, CreatedAt: now},
				child,
			}, nil); err != nil {
				t.Fatal(err)
			}
			src := &fakeSource{issues: map[string]Issue{dep: {Number: depNumber, State: "open"}}}
			scanner := Scanner{Source: src, Store: db, Now: func() time.Time { return now }}
			if err := scanner.Scan(ctx, repo); err != nil {
				t.Fatal(err)
			}
			waiting, err := db.WaitingTasks(ctx, repo.Repo)
			if err != nil || !slices.ContainsFunc(waiting, func(task store.Task) bool { return task.IssueKey == child.IssueKey }) {
				t.Fatalf("child %s should remain waiting; tasks=%v err=%v", child.IssueKey, waiting, err)
			}
			if !slices.Contains(src.baseCalls, dep) {
				t.Fatalf("GitHub fallback not consulted for %s", dep)
			}
		})
	}
}

func TestScanReportsLocalDependencyErrorAndFallsBack(t *testing.T) {
	repo := testRepo()
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	dep := issueKey(repo.Repo, 11)
	dbErr := errors.New("database is locked")
	for _, tt := range []struct {
		name, remoteState string
		remoteErr         error
		wantQueued        bool
	}{
		{name: "open", remoteState: "open"},
		{name: "unavailable", remoteErr: errors.New("GitHub unavailable")},
		{name: "closed", remoteState: "closed", wantQueued: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var lookups []string
			st := &fakeStore{
				waiting: []store.Task{{ID: "waiting", IssueKey: issueKey(repo.Repo, 20), DependsOn: []string{dep}}},
				mergedRead: func(key string) (bool, error) {
					lookups = append(lookups, key)
					return true, dbErr // An errored read must never be trusted.
				},
			}
			src := &fakeSource{
				listed: []Issue{
					{Number: 21, State: "open", Body: "Depends-on: #11", CreatedAt: now},
					{Number: 22, State: "open", CreatedAt: now},
				},
				issues: map[string]Issue{dep: {Number: 11, State: tt.remoteState}},
			}
			if tt.remoteErr != nil {
				src.getErrs = map[string]error{dep: tt.remoteErr}
			}
			err := newScanner(src, st, now).Scan(t.Context(), repo)
			if !errors.Is(err, dbErr) || !strings.Contains(err.Error(), dep) {
				t.Fatalf("scan lost the local dependency diagnostic: %v", err)
			}
			if tt.remoteErr != nil && !errors.Is(err, tt.remoteErr) {
				t.Fatalf("scan lost the fallback failure: %v", err)
			}
			if !slices.Equal(lookups, []string{dep}) || !slices.Equal(src.baseCalls, []string{dep}) {
				t.Fatalf("expected one local and one remote lookup; local=%v remote=%v", lookups, src.baseCalls)
			}
			want := store.WaitingDeps
			if tt.wantQueued {
				want = store.Queued
			}
			states := make(map[int]string)
			for _, task := range st.lastTasks {
				states[task.IssueNumber] = task.State
			}
			if states[21] != want || states[22] != store.Queued ||
				slices.Contains(st.unblocked, "waiting") != tt.wantQueued {
				t.Fatalf("unexpected scan effects: states=%v unblocked=%v", states, st.unblocked)
			}
		})
	}
}

func TestScanCancellationDuringLocalLookupDoesNotReadGitHubOrCommit(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	src := &fakeSource{listed: []Issue{{Number: 20, State: "open", Body: "Depends-on: #11", CreatedAt: now}}}
	st := &fakeStore{mergedRead: func(string) (bool, error) {
		cancel()
		return false, ctx.Err()
	}}
	err := newScanner(src, st, now).Scan(ctx, testRepo())
	if !errors.Is(err, context.Canceled) || len(src.baseCalls) != 0 || st.commitCall != 0 {
		t.Fatalf("cancelled scan: err=%v GitHub calls=%v commits=%d", err, src.baseCalls, st.commitCall)
	}
}
