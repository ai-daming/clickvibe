package store

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestSpecDiscoveryAndReceipt(t *testing.T) {
	for _, order := range []string{"scan-first", "receipt-first", "simultaneous"} {
		t.Run(order, func(t *testing.T) {
			db := openTestStore(t, 25)
			ctx := t.Context()
			const repo = "team/board"
			const key = repo + "#1"
			const marker = "<!-- clickvibe-intake-create:0123456789abcdef0123456789abcdef -->"
			now := time.Now().UTC()
			if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
				t.Fatal(err)
			}
			if err := db.Change(ctx, func(tx *Tx) error {
				return tx.InsertIntake(IntakeRow{ID: "source", Repo: repo, Data: []byte(`{"create_marker":"` + marker + `","create_dispatched_at":12}`)})
			}); err != nil {
				t.Fatal(err)
			}
			scan := func() {
				if err := db.CommitDiscovery(ctx, repo, now, []Task{{Repo: repo, IssueNumber: 1, IssueKey: key, State: Queued, CreatedAt: now, SpecInput: &DiscoverySpec{Body: "details\n" + marker}}}, nil); err != nil {
					t.Error(err)
				}
			}
			bind := func() {
				if err := db.Change(ctx, func(tx *Tx) error { return tx.BindSpec(key, "source", 3) }); err != nil {
					t.Error(err)
				}
			}
			switch order {
			case "receipt-first":
				bind()
				scan()
			case "scan-first":
				scan()
				if _, ok, err := db.ClaimSpec(ctx, repo); ok || err != nil {
					t.Fatalf("unresolved origin claimed: %v %v", ok, err)
				}
				bind()
			case "simultaneous":
				var group sync.WaitGroup
				group.Go(scan)
				group.Go(bind)
				group.Wait()
			}
			scan()
			if _, ok, err := db.Claim(ctx, 1, []string{repo}); err != nil || ok {
				t.Fatalf("ran before spec: %v %v", ok, err)
			}
			job, ok, err := db.ClaimSpec(ctx, repo)
			if err != nil || !ok || job.IntakeID != "source" || job.InputRevision != 3 {
				t.Fatalf("job: %+v %v", job, err)
			}
			if _, ok, err := db.ClaimSpec(ctx, repo); ok || err != nil {
				t.Fatalf("claimed twice: %v %v", ok, err)
			}
			if err := db.Change(ctx, func(tx *Tx) error { return tx.BindSpec(key, "other", 4) }); !errors.Is(err, ErrConflict) {
				t.Fatalf("foreign origin: %v", err)
			}
			if err := db.Change(ctx, func(tx *Tx) error { return tx.BindSpec(key, "source", 4) }); err != nil {
				t.Fatal(err)
			}
			result := SpecResult{Status: SpecReady, BaseSHA: "abc", IssueDigest: "digest", Specification: "verify the original screen"}
			if err := db.Change(ctx, func(tx *Tx) error { return tx.FinishSpec(job, result) }); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale result: %v", err)
			}
			job, ok, err = db.ClaimSpec(ctx, repo)
			if err != nil || !ok || job.InputRevision != 4 {
				t.Fatalf("new input: %+v %v", job, err)
			}
			if err := db.Change(ctx, func(tx *Tx) error { return tx.FinishSpec(job, result) }); err != nil {
				t.Fatal(err)
			}
			if task, ok, err := db.Claim(ctx, 1, []string{repo}); !ok || err != nil || task.IssueKey != key {
				t.Fatalf("approved issue: %+v %v", task, err)
			}
			scan()
			if _, ok, err := db.ClaimSpec(ctx, repo); ok || err != nil {
				t.Fatalf("reopened: %v %v", ok, err)
			}
		})
	}
}

func TestSpecWaitingAndDeferralSurviveRestart(t *testing.T) {
	ctx := t.Context()
	path := t.TempDir() + "/spec.sqlite"
	db, err := Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	const repo = "team/board"
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	tasks := []Task{
		{Repo: repo, IssueNumber: 1, IssueKey: repo + "#1", State: WaitingDeps, CreatedAt: now, SpecInput: &DiscoverySpec{}},
		{Repo: repo, IssueNumber: 2, IssueKey: repo + "#2", State: Queued, CreatedAt: now, SpecInput: &DiscoverySpec{}},
		{Repo: repo, IssueNumber: 3, IssueKey: repo + "#3", State: Queued, CreatedAt: now},
	}
	if err := db.CommitDiscovery(ctx, repo, now, tasks, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error { return tx.BindSpec(repo+"#2", "source", 1) }); err != nil {
		t.Fatal(err)
	}
	old, ok, err := db.ClaimSpec(ctx, repo)
	if err != nil || !ok || old.Task.IssueNumber != 2 {
		t.Fatalf("eligible spec: %+v %v", old, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	job, ok, err := db.ClaimSpec(ctx, repo)
	if err != nil || !ok || job.Generation <= old.Generation {
		t.Fatalf("recovered: %+v %v", job, err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.FinishSpec(job, SpecResult{Status: SpecReady, BaseSHA: "abc", IssueDigest: "digest", Specification: "done"})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, nil, []string{repo + "#2"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	if task, ok, err := db.Claim(ctx, 1, []string{repo}); !ok || err != nil || task.IssueNumber != 3 {
		t.Fatalf("deferral bypassed or waiting occupied slot: %+v %v", task, err)
	}
	if _, ok, err := db.Claim(ctx, 2, []string{repo}); err != nil || ok {
		t.Fatalf("deferred task started: %v %v", ok, err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, tasks[1:2], nil); err != nil {
		t.Fatal(err)
	}
	if task, ok, err := db.Claim(ctx, 2, []string{repo}); err != nil || !ok || task.IssueNumber != 2 {
		t.Fatalf("re-admit ready spec: %+v %v %v", task, ok, err)
	}
}

func TestSpecReAdmissionAndLateExclusion(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := t.Context()
	const repo = "team/board"
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	task := Task{IssueKey: repo + "#8", IssueNumber: 8, Repo: repo, Title: "layout", State: Queued, CreatedAt: now}
	scan := func() {
		t.Helper()
		if err := db.CommitDiscovery(ctx, repo, now, []Task{task}, nil); err != nil {
			t.Fatal(err)
		}
	}
	scan()
	task.SpecInput = &DiscoverySpec{Body: "before"}
	scan()
	job, claimed, err := db.ClaimSpec(ctx, repo)
	if !claimed || err != nil {
		t.Fatalf("existing unstarted task bypassed pilot %v %v", claimed, err)
	}
	result := SpecResult{Status: SpecReady, BaseSHA: "abc", IssueDigest: SpecIssueDigest(task.Title, task.SpecInput.Body), Specification: "left"}
	if err := db.Change(ctx, func(tx *Tx) error { return tx.FinishSpec(job, result) }); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, nil, []string{task.IssueKey}); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := db.Claim(ctx, 1, []string{repo}); claimed || err != nil {
		t.Fatalf("excluded task dispatched: %v %v", claimed, err)
	}
	task.State, task.DependsOn = WaitingDeps, []string{repo + "#7"}
	task.SpecInput.Body = "after"
	scan()
	if _, claimed, err := db.ClaimSpec(ctx, repo); claimed || err != nil {
		t.Fatalf("new dependencies not respected: %v %v", claimed, err)
	}
}
