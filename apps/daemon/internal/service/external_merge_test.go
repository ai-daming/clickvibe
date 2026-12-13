package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/scheduler"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type externalPRFixture struct {
	runner.GitHub // Any unrelated GitHub operation fails this fixture.
	closeIssue    func(context.Context, config.Repo, int) error
	read          func(context.Context, config.Repo, int) (merge.PullRequest, error)
}

func (f externalPRFixture) GetPRLifecycle(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return f.read(ctx, repo, number)
}

func (f externalPRFixture) CloseIssue(ctx context.Context, repo config.Repo, number int) error {
	return f.closeIssue(ctx, repo, number)
}

func TestExternalMergeReviewRecoveryRuntime(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo := config.Repo{Repo: "fixture/mamamate", Enabled: true, BaseBranch: "main"}
	cfg := configForTest()
	cfg.Repos = []config.Repo{repo}
	rt, db := newTestRuntime(t, cfg)
	rt.Interval = time.Millisecond
	task := commitTask(t, db, repo.Repo, 608, store.Reviewing)
	if _, err := db.BindBaseBranch(ctx, task.ID, "release"); err != nil {
		t.Fatal(err)
	}
	task, err := db.UpdateTask(ctx, task.ID, store.Reviewing, func(task *store.Task) error {
		task.PRNumber, task.PRURL, task.Branch = 616, "https://github.com/fixture/mamamate/pull/616", "cv/608"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetAttention(ctx, task.ID, store.Reviewing, store.Reconcile, store.AttentionReconcile, "Review recovery is waiting for human input."); err != nil {
		t.Fatal(err)
	}
	pr := merge.PullRequest{Number: 616, URL: task.PRURL, HeadBranch: task.Branch, BaseBranch: "release", SameRepositoryHead: true,
		HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", State: "open"}
	reads := 0
	host := externalPRFixture{read: func(_ context.Context, route config.Repo, number int) (merge.PullRequest, error) {
		reads++
		if route.Repo != repo.Repo || route.BaseBranch != "release" || number != 616 {
			t.Fatalf("lifecycle read route=%+v, PR=%d", route, number)
		}
		return pr, nil
	}}
	engine := runner.Engine{Store: db, ResolveRepo: rt.Repos.Resolve, GitHub: host}
	rt.ObserveExternalMerge = engine.ObserveExternalMerge
	ticks := 0
	rt.Feedback = func(context.Context) error {
		ticks++
		if ticks == 1 {
			pr.State, pr.MergeCommitOID = "merged", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		}
		if ticks == 3 {
			cancel()
		}
		return nil
	}
	rt.observe(ctx)
	got, err := db.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("feedback ticks=%d, lifecycle reads=%d, remote=%s, task=%s", ticks, reads, pr.State, got.State)
	if ticks != 3 || reads != 2 || got.State != store.Merged {
		t.Fatalf("after PR #616 merged: task state=%s, want %s", got.State, store.Merged)
	}
}

// A PR that merges outside the daemon settles a partial delivery like any
// other merged PR: the record survives, which is what keeps the Issue
// labelled as partially delivered, and the Issue is never written.
func TestExternalMergeKeepsPartialDeliveryRecord(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repo := config.Repo{Repo: "fixture/mamamate", Enabled: true, BaseBranch: "main"}
	cfg := configForTest()
	cfg.Repos = []config.Repo{repo}
	rt, db := newTestRuntime(t, cfg)
	rt.Interval = time.Millisecond
	task := commitTask(t, db, repo.Repo, 611, store.Reviewing)
	if _, err := db.BindBaseBranch(ctx, task.ID, "release"); err != nil {
		t.Fatal(err)
	}
	record := &store.TaskPartialDelivery{TurnID: 9, Deferred: []string{"真实机构验收"}, Remaining: "- [ ] 真实机构验收"}
	task, err := db.UpdateTask(ctx, task.ID, store.Reviewing, func(task *store.Task) error {
		task.PRNumber, task.PRURL, task.Branch = 626, "https://github.com/fixture/mamamate/pull/626", "cv/611"
		task.PartialDelivery = record
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetAttention(ctx, task.ID, store.Reviewing, store.Reconcile, store.AttentionReconcile, "Review recovery is waiting for human input."); err != nil {
		t.Fatal(err)
	}
	pr := merge.PullRequest{Number: 626, URL: task.PRURL, HeadBranch: task.Branch, BaseBranch: "release", SameRepositoryHead: true,
		HeadSHA: externalHead, State: "merged", MergeCommitOID: externalCommit}
	// The fixture has no Issue writer or reader: any Issue operation fails.
	host := externalPRFixture{read: func(_ context.Context, route config.Repo, number int) (merge.PullRequest, error) {
		if route.Repo != repo.Repo || number != 626 {
			t.Fatalf("lifecycle read route=%+v, PR=%d", route, number)
		}
		return pr, nil
	}}
	engine := runner.Engine{Store: db, ResolveRepo: rt.Repos.Resolve, GitHub: host}
	rt.ObserveExternalMerge = engine.ObserveExternalMerge
	ticks := 0
	rt.Feedback = func(context.Context) error {
		ticks++
		if ticks == 3 {
			cancel()
		}
		return nil
	}
	rt.observe(ctx)
	got, err := db.Task(t.Context(), task.ID)
	if err != nil || ticks != 3 || got.State != store.Merged {
		t.Fatalf("after PR #626 merged: task=%+v ticks=%d, error=%v", got, ticks, err)
	}
	if !reflect.DeepEqual(got.PartialDelivery, record) || got.ExternalMerge == nil ||
		got.ExternalMerge.Source != store.ExternalMergeSource {
		t.Fatalf("external merge lost the partial-delivery record or its own evidence: record=%+v external=%+v",
			got.PartialDelivery, got.ExternalMerge)
	}
	if target, _ := taskLifecycleTarget(got); target != partialDeliveryLabel.name {
		t.Fatalf("externally merged partial delivery projects label %q, want %q", target, partialDeliveryLabel.name)
	}
}

const (
	externalHead   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	externalCommit = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	previousHead   = "cccccccccccccccccccccccccccccccccccccccc"
)

func bindExternalFixturePR(t *testing.T, db *store.Store, task store.Task) store.Task {
	t.Helper()
	bound, err := db.UpdateTask(t.Context(), task.ID, task.State, func(row *store.Task) error {
		row.PRNumber = task.IssueNumber + 100
		row.PRURL = fmt.Sprintf("https://github.com/%s/pull/%d", task.Repo, row.PRNumber)
		row.Branch = fmt.Sprintf("cv/%d", task.IssueNumber)
		row.ReviewedSHA, row.ApprovedSHA = previousHead, previousHead
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return bound
}

func fixtureMergedPR(task store.Task) merge.PullRequest {
	return merge.PullRequest{
		Number: task.PRNumber, URL: task.PRURL, State: "merged", SameRepositoryHead: true,
		HeadBranch: task.Branch, BaseBranch: "main", HeadSHA: externalHead, MergeCommitOID: externalCommit,
	}
}

func TestExternalMergeTakeoverHistoryAndExclusiveLabels(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo := config.Repo{Repo: "fixture/history", Enabled: true, BaseBranch: "main"}
	task := bindExternalFixturePR(t, db, commitTask(t, db, repo.Repo, 1, store.NeedsInput))
	binding := store.ReviewBinding{PRNumber: task.PRNumber, CandidateSHA: previousHead, BaseSHA: externalCommit,
		BaseBranch: "main", IssueDigest: "frozen-issue-digest"}
	requirement := review.Requirement{Kind: review.NamedCI, Name: "integration"}
	takeover := store.ReviewTakeover{ReviewBinding: binding, RunID: 9, Reason: "Reviewer unavailable",
		Requirements: []review.RequirementStatus{{Requirement: requirement, Complete: true}}}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		task.ResumeState, task.ReviewedBaseSHA, task.ReviewedIssueDigest = store.Reviewing, binding.BaseSHA, binding.IssueDigest
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		if err := tx.NewReviewTakeover(task, takeover); err != nil {
			return err
		}
		first, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		if err := tx.RecordHumanReview(first, store.HumanReview{
			ReviewBinding: binding, AttentionID: first.ID, Revision: first.Revision, Verdict: "pass", Accepted: true,
			Requirements: takeover.Requirements,
		}); err != nil {
			return err
		}
		return tx.NewReviewTakeover(task, takeover)
	}); err != nil {
		t.Fatal(err)
	}
	oldAttention, err := db.OpenAttention(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, before, err := db.Tasks(ctx, store.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	issueOpen, closes := true, 0
	host := externalPRFixture{closeIssue: func(_ context.Context, _ config.Repo, _ int) error {
		issueOpen = false
		closes++
		return nil
	}, read: func(_ context.Context, route config.Repo, number int) (merge.PullRequest, error) {
		reads++
		if route.Repo != task.Repo || number != task.PRNumber {
			t.Fatalf("unexpected lifecycle request for %s#%d", route.Repo, number)
		}
		return fixtureMergedPR(task), nil
	}}
	client := newFakeLabelClient()
	for _, def := range bootstrapDefs {
		client.repoLabels[repo.Repo] = append(client.repoLabels[repo.Repo], def.name)
	}
	client.setIssueLabels(repo.Repo, 1, "bug", "clickvibe:blocked", "clickvibe:merged")
	poll := func(db *store.Store) {
		repos := Repos{Store: db, Config: config.Config{Repos: []config.Repo{repo}}}
		runtime := NewRuntime(repos)
		engine := runner.Engine{Store: db, GitHub: host, ResolveRepo: repos.Resolve}
		runtime.ObserveExternalMerge = engine.ObserveExternalMerge
		runtime.pollExternalMerges(ctx)
		runtime.pollExternalMerges(ctx)
		projector := &LabelProjector{Client: client, Repos: repos}
		projector.fallback(ctx)
		projector.fallback(ctx)
	}
	poll(db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	poll(db)

	got, _, openAttention, err := db.TaskDetails(ctx, task.ID)
	if err != nil || got.State != store.Merged || openAttention != nil {
		t.Fatalf("settled task=%+v, attention=%+v, error=%v", got, openAttention, err)
	}
	detail := got.ExternalMerge
	if detail == nil || detail.Source != store.ExternalMergeSource || detail.CandidateSHA != externalHead ||
		detail.MergeCommitSHA != externalCommit || detail.IndependentReview != store.MergeEvidenceMissing ||
		detail.AcceptanceEvidence != store.MergeEvidenceMissing || len(detail.Requirements) != 1 ||
		detail.Requirements[0].Complete || detail.Requirements[0].Deficit == "" {
		t.Fatalf("actual candidate evidence = %+v", detail)
	}
	if got.ReviewedSHA != previousHead || got.ApprovedSHA != previousHead || got.ReviewedIssueDigest != binding.IssueDigest {
		t.Fatalf("old approval was rebound: %+v", got)
	}
	human, err := db.LatestHumanReview(ctx, task.ID)
	if err != nil || human == nil || human.ReviewBinding != binding || !human.Accepted || !human.Requirements[0].Complete {
		t.Fatalf("old human review = %+v, error=%v", human, err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		historical, err := tx.LatestAttention(task.ID)
		if err != nil {
			return err
		}
		takeover := historical.ReviewTakeover()
		if historical.ID != oldAttention.ID || historical.ResolvedByChannel != store.ExternalMergeSource ||
			historical.Status != "resolved" || takeover == nil || takeover.ReviewBinding != binding ||
			!takeover.Requirements[0].Complete {
			t.Fatalf("obsolete attention history = %+v, takeover=%+v", historical, takeover)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	events, _, resync, err := db.Events(ctx, before)
	if err != nil || resync || len(events) != 2 || events[0].Type != "attention.changed" || events[1].Type != "task.updated" {
		t.Fatalf("settlement events=%+v, resync=%t, error=%v", events, resync, err)
	}
	audits, err := db.AuditEvents(ctx, 10)
	if err != nil || len(audits) != 1 || audits[0].Kind != store.AuditMerge || audits[0].HeadSHA != externalHead {
		t.Fatalf("merge outbox=%+v, error=%v", audits, err)
	}
	labels := client.currentIssueLabels(repo.Repo, 1)
	// Count exact operations from the isolated label fixture.
	labelReads := client.exactCount(labelCallID("list-issue", repo.Repo, "1"))
	adds := client.exactCount(labelCallID("add", repo.Repo, "1", "clickvibe:externally-merged"))
	removes := client.exactCount(labelCallID("remove", repo.Repo, "1", "clickvibe:blocked")) +
		client.exactCount(labelCallID("remove", repo.Repo, "1", "clickvibe:merged"))
	repoReads := client.exactCount(labelCallID("list-repo", repo.Repo))
	t.Logf("PR reads=%d, events=%d, audit rows=%d, repo label reads=%d, issue label reads=%d adds=%d removes=%d, close calls=%d, source Issue open=%t",
		reads, len(events), len(audits), repoReads, labelReads, adds, removes, closes, issueOpen)
	if reads != 1 || repoReads != 2 || labelReads != 2 || adds != 1 || removes != 2 || len(client.recordedCalls()) != 7 ||
		!slices.Equal(labels, []string{"bug", "clickvibe:externally-merged"}) || !issueOpen || closes != 0 {
		t.Fatalf("label operations=%v, labels=%v, PR reads=%d", client.recordedCalls(), labels, reads)
	}
}

func TestExternalMergePollSkipsUnsafeAndContinuesAfterFailure(t *testing.T) {
	ctx := t.Context()
	repo := config.Repo{Repo: "fixture/fences", Enabled: true, BaseBranch: "main"}
	rt, db := newTestRuntime(t, config.Config{Repos: []config.Repo{repo}})
	type scenario struct {
		name string
		pr   func(merge.PullRequest) (merge.PullRequest, error)
	}
	cases := []scenario{
		{"unbound", nil}, {"terminal", nil}, {"queued", nil}, {"live execution", nil},
		{"runtime hold", nil}, {"active run", nil}, {"pending write", nil}, {"merge queue", nil},
		{"closed unmerged", func(pr merge.PullRequest) (merge.PullRequest, error) {
			pr.State, pr.MergeCommitOID = "closed", ""
			return pr, nil
		}},
		{"read failure", func(pr merge.PullRequest) (merge.PullRequest, error) {
			return pr, errors.New("HTTP 503\npassword=fixture-secret")
		}},
		{"wrong repo", func(pr merge.PullRequest) (merge.PullRequest, error) {
			pr.URL = strings.Replace(pr.URL, "fixture/fences", "other/fences", 1)
			return pr, nil
		}},
		{"wrong number", func(pr merge.PullRequest) (merge.PullRequest, error) {
			pr.Number++
			return pr, nil
		}},
		{"wrong branch", func(pr merge.PullRequest) (merge.PullRequest, error) {
			pr.HeadBranch = "some-other-task"
			return pr, nil
		}},
		{"wrong base", func(pr merge.PullRequest) (merge.PullRequest, error) {
			pr.BaseBranch = "develop"
			return pr, nil
		}},
		{"unknown fork identity", func(pr merge.PullRequest) (merge.PullRequest, error) {
			pr.SameRepositoryHead = false
			return pr, nil
		}},
		{"invalid head", func(pr merge.PullRequest) (merge.PullRequest, error) {
			pr.HeadSHA = "a"
			return pr, nil
		}},
		{"invalid merge commit", func(pr merge.PullRequest) (merge.PullRequest, error) {
			pr.MergeCommitOID = strings.Repeat("0", 40)
			return pr, nil
		}},
		{"valid approval wait", func(pr merge.PullRequest) (merge.PullRequest, error) { return pr, nil }},
	}
	taskByPR := make(map[int]store.Task)
	taskByName := make(map[string]store.Task)
	caseByPR := make(map[int]scenario)
	calls := make(map[int]int)
	for i, candidate := range cases {
		state := store.ReadyToMerge
		switch candidate.name {
		case "terminal":
			state = store.Merged
		case "queued":
			state = store.Queued
		}
		task := commitTask(t, db, repo.Repo, i+1, state)
		if candidate.name != "unbound" {
			task = bindExternalFixturePR(t, db, task)
		}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			// Give the fixtures a deterministic polling order, independent of
			// their hashed task ID, so failures really precede settlement.
			if _, err := tx.Exec("UPDATE tasks SET created_at=? WHERE id=?", i+1, task.ID); err != nil {
				return err
			}
			switch candidate.name {
			case "pending write":
				task.PendingEffect = "merge:" + previousHead
			case "queued":
				task.ResumeState = store.Merging
			case "merge queue":
				_, err := tx.Exec(`INSERT INTO merge_queue(lane,task_id,ref,head,state,managed)
					VALUES('main',?,?,?,'publishing',1)`, task.ID, task.Branch, previousHead)
				if err != nil {
					return err
				}
			}
			if err := tx.SaveTask(&task); err != nil {
				return err
			}
			if task.State == store.ReadyToMerge {
				return tx.NewAttention(task, store.AttentionReadyToMerge, "Original approval prompt")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		switch candidate.name {
		case "live execution":
			rt.liveTasks.Store(task.ID, true)
		case "runtime hold":
			db.HoldTask(task.ID, "cleanup in progress")
		case "active run":
			if _, err := db.StartRun(ctx, store.Run{TaskID: task.ID, Stage: "review", Role: "reviewer"}); err != nil {
				t.Fatal(err)
			}
		}
		taskByPR[task.PRNumber], caseByPR[task.PRNumber], taskByName[candidate.name] = task, candidate, task
	}
	host := externalPRFixture{read: func(_ context.Context, _ config.Repo, number int) (merge.PullRequest, error) {
		calls[number]++
		candidate := caseByPR[number]
		if candidate.pr == nil {
			t.Fatalf("unexpected read for %q, PR #%d", candidate.name, number)
		}
		return candidate.pr(fixtureMergedPR(taskByPR[number]))
	}}
	engine := runner.Engine{Store: db, GitHub: host, ResolveRepo: rt.Repos.Resolve}
	rt.ObserveExternalMerge = engine.ObserveExternalMerge
	var diagnostics bytes.Buffer
	oldOutput := log.Writer()
	log.SetOutput(&diagnostics)
	defer log.SetOutput(oldOutput)
	rt.pollExternalMerges(ctx)
	logged := strings.TrimSpace(diagnostics.String())
	lines := strings.Split(logged, "\n")
	if len(lines) != 9 || strings.Contains(logged, "fixture-secret") ||
		!strings.Contains(logged, "HTTP 503") || !strings.Contains(logged, "closed without merging") ||
		!strings.Contains(logged, "repository identity could not be verified") {
		t.Fatalf("poll diagnostics = %q", logged)
	}
	for _, line := range lines {
		if !strings.Contains(line, "external merge polling") || len(line) > 600 {
			t.Errorf("unbounded or unscoped diagnostic: %q", line)
		}
	}
	for _, candidate := range cases {
		task := taskByName[candidate.name]
		got, err := db.Task(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if candidate.name == "valid approval wait" {
			if got.State != store.Merged || got.ExternalMerge == nil || got.ReviewedSHA != previousHead || calls[task.PRNumber] != 1 {
				t.Fatalf("later valid approval-wait candidate = %+v, calls=%v", got, calls)
			}
			continue
		}
		if got.State != task.State || got.Revision != task.Revision || got.ExternalMerge != nil {
			t.Errorf("%s mutated: %+v", candidate.name, got)
		}
		if got.State == store.ReadyToMerge {
			attention, err := db.OpenAttention(ctx, task.ID)
			if err != nil || attention.Prompt != "Original approval prompt" {
				t.Errorf("%s attention=%+v (%v)", candidate.name, attention, err)
			}
		}
		wantReads := 0
		if candidate.pr != nil {
			wantReads = 1
		}
		if got := calls[task.PRNumber]; got != wantReads {
			t.Errorf("%s lifecycle reads=%d, want %d", candidate.name, got, wantReads)
		}
	}
}

func TestExternalMergePollRacesHumanApproval(t *testing.T) {
	for _, humanFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("human-first=%t", humanFirst), func(t *testing.T) {
			ctx := t.Context()
			repo := config.Repo{Repo: "fixture/race", Enabled: true, BaseBranch: "main"}
			rt, db := newTestRuntime(t, config.Config{Repos: []config.Repo{repo}})
			task := bindExternalFixturePR(t, db, commitTask(t, db, repo.Repo, 1, store.ReadyToMerge))
			if err := db.Change(ctx, func(tx *store.Tx) error {
				return tx.NewAttention(task, store.AttentionReadyToMerge, "Approve?")
			}); err != nil {
				t.Fatal(err)
			}
			approve := func() error {
				return db.Change(ctx, func(tx *store.Tx) error {
					_, err := hitl.Apply(ctx, tx, task.ID, "approve_merge", "test", nil)
					return err
				})
			}
			readStarted := make(chan struct{})
			allowRead := make(chan struct{})
			var release sync.Once
			defer release.Do(func() { close(allowRead) })
			host := externalPRFixture{read: func(ctx context.Context, _ config.Repo, _ int) (merge.PullRequest, error) {
				close(readStarted)
				select {
				case <-ctx.Done():
					return merge.PullRequest{}, ctx.Err()
				case <-allowRead:
					return fixtureMergedPR(task), nil
				}
			}}
			engine := runner.Engine{Store: db, GitHub: host, ResolveRepo: rt.Repos.Resolve}
			rt.ObserveExternalMerge = engine.ObserveExternalMerge
			done := make(chan struct{})
			go func() {
				defer close(done)
				rt.pollExternalMerges(ctx)
			}()
			select {
			case <-readStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("lifecycle read did not start")
			}
			if humanFirst {
				if err := approve(); err != nil {
					t.Fatal(err)
				}
			}
			release.Do(func() { close(allowRead) })
			<-done
			if !humanFirst && !errors.Is(approve(), store.ErrConflict) {
				t.Fatal("approval after external settlement should conflict")
			}
			rt.pollExternalMerges(ctx)
			got, err := db.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			audits, err := db.AuditEvents(ctx, 10)
			if err != nil {
				t.Fatal(err)
			}
			if humanFirst && (got.State != store.Queued || got.ResumeState != store.Merging || got.ExternalMerge != nil || len(audits) != 0) {
				t.Fatalf("poll overwrote approval: %+v, audits=%v", got, audits)
			}
			if !humanFirst && (got.State != store.Merged || got.ExternalMerge == nil || len(audits) != 1) {
				t.Fatalf("approval overwrote external settlement: %+v, audits=%v", got, audits)
			}
		})
	}
}

func TestExternalMergeWaitsForAdoptedExecutionToExit(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	repo := config.Repo{Repo: "fixture/adopted", Enabled: true, BaseBranch: "main"}
	rt, db := newTestRuntime(t, config.Config{Repos: []config.Repo{repo}})
	rt.Interval = time.Millisecond
	task := bindExternalFixturePR(t, db, commitTask(t, db, repo.Repo, 1, store.ReadyToMerge))
	tick := make(chan struct{}, 1)
	rt.Feedback = func(context.Context) error {
		select {
		case tick <- struct{}{}:
		default:
		}
		return nil
	}
	rt.Discover = func(context.Context, config.Repo) error { return nil }
	var reads atomic.Int32
	host := externalPRFixture{read: func(_ context.Context, _ config.Repo, _ int) (merge.PullRequest, error) {
		reads.Add(1)
		return fixtureMergedPR(task), nil
	}}
	engine := runner.Engine{Store: db, GitHub: host, ResolveRepo: rt.Repos.Resolve}
	rt.ObserveExternalMerge = engine.ObserveExternalMerge
	adoptedDone := make(chan error)
	var exit sync.Once
	defer exit.Do(func() { close(adoptedDone) })
	runtimeDone := rt.StartOwned(ctx, ctx, []scheduler.Adopted{{Task: task, Done: adoptedDone}})
	select {
	case <-tick:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime did not poll")
	}
	if reads.Load() != 0 {
		t.Fatal("runtime read PR with a live adopted execution")
	}
	exit.Do(func() { close(adoptedDone) })
	waitFor(t, "external merge after adoption ends", func() bool {
		got, err := db.Task(ctx, task.ID)
		return err == nil && got.State == store.Merged
	})
	cancel()
	select {
	case <-runtimeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime did not stop")
	}
	if reads.Load() != 1 {
		t.Fatalf("lifecycle reads after adoption ends = %d, want 1", reads.Load())
	}
}

func TestExternalMergePollRechecksIntentAndContinues(t *testing.T) {
	ctx := t.Context()
	repo := config.Repo{Repo: "fixture/intent", Enabled: true, BaseBranch: "main"}
	rt, db := newTestRuntime(t, config.Config{Repos: []config.Repo{repo}})
	racing := bindExternalFixturePR(t, db, commitTask(t, db, repo.Repo, 1, store.ReadyToMerge))
	later := bindExternalFixturePR(t, db, commitTask(t, db, repo.Repo, 2, store.ReadyToMerge))
	reads := 0
	rt.externalMergeAfterID, rt.externalMergeAfterAt = later.ID, later.CreatedAt
	host := externalPRFixture{read: func(_ context.Context, _ config.Repo, pr int) (merge.PullRequest, error) {
		reads++
		if pr == racing.PRNumber {
			// Queue intents are independent rows and do not increment the
			// task revision. This must be caught by the terminal recheck.
			err := db.Change(ctx, func(tx *store.Tx) error {
				_, err := tx.Exec(`INSERT INTO merge_queue(lane,task_id,ref,head,state,managed)
					VALUES('main',?,?,?,'queued',1)`, racing.ID, racing.Branch, previousHead)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			return fixtureMergedPR(racing), nil
		}
		return fixtureMergedPR(later), nil
	}}
	engine := runner.Engine{Store: db, GitHub: host, ResolveRepo: rt.Repos.Resolve}
	rt.ObserveExternalMerge = engine.ObserveExternalMerge
	rt.pollExternalMerges(ctx)
	rt.pollExternalMerges(ctx)
	first, err1 := db.Task(ctx, racing.ID)
	second, err2 := db.Task(ctx, later.ID)
	if err1 != nil || err2 != nil || first.Revision != racing.Revision || first.State != store.ReadyToMerge ||
		first.ExternalMerge != nil || second.State != store.Merged || reads != 2 {
		t.Fatalf("first=%+v (%v), second=%+v (%v), lifecycle reads=%d", first, err1, second, err2, reads)
	}
}
