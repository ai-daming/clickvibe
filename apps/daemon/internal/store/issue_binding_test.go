package store

import (
	"errors"
	"testing"
	"time"
)

func TestIssueBindingClaimHandoff(t *testing.T) {
	path := t.TempDir() + "/state.db"
	db, err := Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	now := time.Now().UTC()
	repo := "team/board"
	key := repo + "#1"

	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.InsertIntake(IntakeRow{
			ID:   "s",
			Repo: repo,
			Data: []byte(`{"create_marker":"<!-- clickvibe-intake-create:0123456789abcdef0123456789abcdef -->","create_dispatched_at":12}`),
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []Task{{
		Repo:          repo,
		IssueNumber:   1,
		IssueKey:      key,
		State:         Queued,
		CreatedAt:     now,
		DiscoveryBody: "<!-- clickvibe-intake-create:0123456789abcdef0123456789abcdef -->",
	}}, nil); err != nil {
		t.Fatal(err)
	}

	task, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatalf("Claim before binding: ok=true, want ok=false waiting for binding")
	}

	if err := db.Change(ctx, func(tx *Tx) error {
		if err := tx.BindIssue(key, "s", 1, false); err != nil {
			return err
		}
		if err := tx.QueueSupplement(key, "s", "m1", "hello"); err != nil {
			return err
		}
		return tx.QueueSupplement(key, "s", "m1", "hello")
	}); err != nil {
		t.Fatal(err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	task, ok, err = db.Claim(ctx, 1, []string{repo})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("Claim after binding: ok=false, want ok=true")
	}
	if len(task.Steering) != 1 || task.Steering[0] != "hello" {
		t.Fatalf("task.Steering = %q, want [hello]", task.Steering)
	}
	binding, err := db.ReadIssueBinding(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if !binding.Admitted {
		t.Fatalf("binding.Admitted = false, want true")
	}
	if _, err := db.ReadSpec(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadSpec = %v, want no spec", err)
	}
}

func TestIssueBindingUpgrade(t *testing.T) {
	path := t.TempDir() + "/db"
	db, err := Open(path, 25)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	if _, err := db.db.Exec(`DROP TABLE issue_supplements;
DROP TABLE issue_bindings;
ALTER TABLE task_specs ADD COLUMN create_only INTEGER NOT NULL DEFAULT 0;
INSERT INTO task_specs(issue_key,intake_id,create_only,status) VALUES('acme/repo#1','old-spec',1,'analyzing');
INSERT INTO intake_sessions(id,owner,connector,conversation,repo,status,next_at,data) VALUES('old-topic','','feishu:bot','thread','acme/repo','completed',0,'{"issue_key":"acme/repo#2","create_only":true}');
PRAGMA user_version=40;`); err != nil {
		t.Fatalf("prepare v40 legacy state: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	ctx := t.Context()
	for round := 1; round <= 2; round++ {
		db, err = Open(path, 25)
		if err != nil {
			t.Fatalf("round %d: Open upgraded db: %v", round, err)
		}
		for key, wantIntakeID := range map[string]string{
			"acme/repo#1": "old-spec",
			"acme/repo#2": "old-topic",
		} {
			binding, err := db.ReadIssueBinding(ctx, key)
			if err != nil {
				t.Fatalf("round %d: ReadIssueBinding(%q): %v", round, key, err)
			}
			if binding.IntakeID != wantIntakeID || binding.Admitted || binding.RequireSpec != (key == "acme/repo#1") {
				t.Errorf("round %d: ReadIssueBinding(%q) = %+v, want IntakeID %q not admitted and correct spec policy", round, key, binding, wantIntakeID)
			}
		}
		spec, err := db.ReadSpec(ctx, "acme/repo#1")
		if err != nil {
			t.Fatalf("round %d: ReadSpec: %v", round, err)
		}
		if spec.Status != SpecAnalyzing {
			t.Errorf("round %d: spec job status = %v, want %v", round, spec.Status, SpecAnalyzing)
		}
		if round == 2 {
			if _, err := db.PendingSpecRepos(ctx); err != nil {
				t.Fatalf("PendingSpecRepos: %v", err)
			}
			spec, err := db.ReadSpec(ctx, "acme/repo#1")
			if err != nil {
				t.Fatalf("ReadSpec after recovery: %v", err)
			}
			if spec.Status != SpecPending {
				t.Errorf("spec job status after recovery = %v, want %v", spec.Status, SpecPending)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatalf("round %d: Close: %v", round, err)
		}
	}
}

func TestIssueBindingDeferredUntilRediscovery(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 25)
	now := time.Now().UTC()
	repo := "team/board"
	key := repo + "#1"

	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatalf("GetOrStartCursor: %v", err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []Task{{Repo: repo, IssueNumber: 1, IssueKey: key, State: Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatalf("CommitDiscovery: %v", err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.BindIssue(key, "source", 1, false)
	}); err != nil {
		t.Fatalf("Change: %v", err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, nil, []string{key}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ReadSpec(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadSpec: want ErrNotFound, got %v", err)
	}
	_, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if ok {
		t.Fatalf("Claim: want ok=false, got true")
	}
	if err := db.CommitDiscovery(ctx, repo, now, []Task{{Repo: repo, IssueNumber: 1, IssueKey: key, State: Queued, CreatedAt: now}}, nil); err != nil {
		t.Fatal(err)
	}
	if task, ok, err := db.Claim(ctx, 2, []string{repo}); err != nil || !ok || task.IssueKey != key {
		t.Fatalf("claim after removal: %+v %v %v", task, ok, err)
	}
	if _, ok, err := db.Claim(ctx, 2, []string{repo}); err != nil || ok {
		t.Fatalf("duplicate claim: %v %v", ok, err)
	}
}

func TestDeferredReAdmissionRechecksDependencies(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := t.Context()
	const repo = "team/board"
	task := discoverTask(t, db, repo, repo+"#1", 1, Task{BaseBranch: "dev"})
	now := task.CreatedAt.Add(time.Second)
	if err := db.CommitDiscovery(ctx, repo, now, nil, []string{task.IssueKey}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := db.Claim(ctx, 1, []string{repo}); err != nil || ok {
		t.Fatalf("excluded unbound task: %v %v", ok, err)
	}
	task.State, task.DependsOn, task.BaseBranch = WaitingDeps, []string{repo + "#2"}, "other"
	if err := db.CommitDiscovery(ctx, repo, now, []Task{task}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := db.Task(ctx, task.ID)
	if err != nil || got.State != WaitingDeps || len(got.DependsOn) != 1 || got.DependsOn[0] != repo+"#2" || got.BaseBranch != "dev" {
		t.Fatalf("re-admission: %+v %v", got, err)
	}
	if _, ok, err := db.Claim(ctx, 1, []string{repo}); err != nil || ok {
		t.Fatalf("claimed before dependency: %v %v", ok, err)
	}
	if ok, err := db.Unblock(ctx, task.ID); err != nil || !ok {
		t.Fatalf("unblock: %v %v", ok, err)
	}
	if got, ok, err := db.Claim(ctx, 1, []string{repo}); err != nil || !ok || got.ID != task.ID {
		t.Fatalf("resume: %+v %v %v", got, ok, err)
	}
}

func TestDeferredDoesNotBlockParkedTasks(t *testing.T) {
	for _, phase := range []string{Running, Merging} {
		t.Run(phase, func(t *testing.T) {
			db := openTestStore(t, 25)
			ctx := t.Context()
			const repo = "team/board"
			task := discoverTask(t, db, repo, repo+"#1", 1, Task{})
			parkResume(t, db, task.IssueKey, phase)
			if err := db.CommitDiscovery(ctx, repo, task.CreatedAt.Add(time.Second), nil, []string{task.IssueKey}); err != nil {
				t.Fatal(err)
			}
			if got, ok, err := db.Claim(ctx, 1, []string{repo}); err != nil || !ok || got.ID != task.ID || got.State != phase {
				t.Fatalf("resume: %+v %v %v", got, ok, err)
			}
		})
	}
}
