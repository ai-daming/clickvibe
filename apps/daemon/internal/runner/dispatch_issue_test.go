package runner

import (
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestDispatchIssueSharedWithWorkers(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		name := "single"
		if parallel {
			name = "parallel"
		}
		t.Run(name, func(t *testing.T) {
			h := newControllerHarness(t, 0, func(h *controllerHarness) {
				cfg := &h.c.config
				item := issue.Issue{Number: 1, Title: "Board name", Body: "Use label then ID.\nKeep existing names.", Repo: cfg.Repo.Repo, State: "open"}
				cfg.LeadPrompt = "full recovery prompt"
				cfg.DispatchPrompt = leadDispatchPrompt(cfg.Repo, item, nil) + "\nPrivate design note"
				cfg.VerificationIssueDigest = issueReviewDigest(item.Body)
				cfg.WorkerIssueText = workerIssueText(item)
			})
			lead := nextValue(t, h.ctx, h.lead)
			initial := nextValue(t, h.ctx, lead.initial)
			for _, want := range []string{"Board name", "Keep existing names.", "Private design note", "--label", "--task", "full Issue", "own worktree", "cv-worker talk", "parallel", "needs_input"} {
				if !strings.Contains(initial, want) {
					t.Fatalf("dispatch missing %q: %s", want, initial)
				}
			}
			for _, stale := range []string{"full recovery prompt", "--pr-body-file", "ci_checks_failed", "base_branch_stale", "cherry-pick", "--files", "disjoint paths", "out_of_scope_files"} {
				if strings.Contains(initial, stale) {
					t.Fatalf("unrelated guideline %q during dispatch", stale)
				}
			}
			specs := []WorkerSpec{{Label: "board"}}
			if parallel {
				specs = []WorkerSpec{{Label: "ui", Prompt: "Implement UI"}, {Label: "api", Prompt: "Implement API"}}
			}
			var workers []*mockSession
			for _, spec := range specs {
				if _, err := h.c.Spawn(h.ctx, spec); err != nil {
					t.Fatal(err)
				}
				w := nextValue(t, h.ctx, h.worker)
				workers = append(workers, w)
				prompt := nextValue(t, h.ctx, w.initial)
				if !strings.Contains(prompt, "Issue #1: Board name") || strings.Count(prompt, "Use label then ID.\nKeep existing names.") != 1 || strings.Contains(prompt, "Private design note") || strings.Contains(prompt, "full recovery prompt") {
					t.Fatalf("wrong worker context: %s", prompt)
				}
				if !strings.Contains(strings.Join(strings.Fields(prompt), " "), "cover at least one failure path in tests") {
					t.Fatal("Workers need the relevant failure-path guidance before they implement the change")
				}
				if strings.Contains(prompt, "Assigned file boundaries") || strings.Contains(prompt, "--files") {
					t.Fatalf("worker prompt kept obsolete file assignment: %s", prompt)
				}
				if !strings.Contains(prompt, "edit any file") {
					t.Fatal("Workers should be told they can change any files their task needs")
				}
				if parallel {
					if !strings.Contains(prompt, spec.Prompt) || strings.Contains(prompt, "Implement UI") && strings.Contains(prompt, "Implement API") {
						t.Fatalf("wrong assignment: %s", prompt)
					}
				} else if !strings.Contains(prompt, "entire Issue") {
					t.Fatalf("missing whole issue delegation: %s", prompt)
				}
			}
			lead.finish(t, "delegated")
			h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
			workers[0].finish(t, "completed work")
			wake := nextValue(t, h.ctx, lead.initial)
			for _, want := range []string{"worker_finished", "Check worker evidence", "actual changed files", "Cherry-pick", "--pr-body-file", "lead-base"} {
				if !strings.Contains(wake, want) {
					t.Fatalf("integration missing %q: %s", want, wake)
				}
			}
			if strings.Contains(wake, "out_of_scope_files") {
				t.Fatalf("integration kept obsolete out_of_scope_files guidance: %s", wake)
			}
		})
	}
}

func TestDispatchIssueUnavailable(t *testing.T) {
	h := newControllerHarness(t, 0)
	nextValue(t, h.ctx, nextValue(t, h.ctx, h.lead).initial)
	if _, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "unknown"}); err == nil || !strings.Contains(err.Error(), "--task") {
		t.Fatalf("label-only without a snapshot: %v", err)
	}
	h.startWorker(t, "legacy", "test")
}

func TestDispatchIssueChangesOnlyAfterAcknowledgement(t *testing.T) {
	old := workerIssueSnapshot{digest: "same", text: "original"}
	newer := workerIssueSnapshot{digest: "same", text: "changed"}
	for _, test := range []struct {
		name string
		err  error
		want workerIssueSnapshot
	}{
		{"delivered", nil, newer}, {"deferred", ErrSteerUnsupported, old}, {"uncertain", errors.New("disconnected"), workerIssueSnapshot{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := &TaskController{leadID: "lead", workerIssue: old, actors: map[string]*controllerActor{"lead": {operation: &actorOperation{issue: &newer}}}}
			if got := c.issueForSpawn(); got.text != "" {
				t.Fatalf("pending snapshot leaked: %+v", got)
			}
			c.settleWorkerIssue(&newer, test.err)
			c.actors[c.leadID].operation = nil
			if got := c.issueForSpawn(); got != test.want {
				t.Fatalf("snapshot=%+v want %+v", got, test.want)
			}
		})
	}
}

func TestDispatchIssueEarlyWorkerResult(t *testing.T) {
	h := newControllerHarness(t, 0, func(h *controllerHarness) {
		h.c.config.DispatchPrompt = "compact first turn"
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	_, worker := h.startWorker(t, "quick", "docs")
	worker.finish(t, "already finished")
	early := nextValue(t, h.ctx, lead.steers)
	if !strings.Contains(early, "worker_finished") || !strings.Contains(early, "--pr-body-file") {
		t.Fatal("Worker finished before the Lead ended its first turn, but integration guidance was lost")
	}
}

func TestDispatchIssueReplyProof(t *testing.T) {
	engine, host, task, repo, _ := metadataFixture(t, "内容已调整")
	defer clearLeadSnapshotProofs(task.ID)
	host.issue.Title = "Updated title"
	host.issue.Body = "New public requirements"
	lead, got := engine.refreshLeadGitHubReplyContext(t.Context(), task.ID, repo)
	if !strings.Contains(lead, host.issue.Title) || !strings.Contains(lead, host.issue.Body) {
		t.Error("the Lead did not receive the updated title and body")
	}
	if got == nil || got.digest != issueReviewDigest(host.issue.Body) || got.text != workerIssueText(host.issue) {
		t.Fatalf("missing current snapshot: %+v", got)
	}
	host.issue.IsPullRequest = true
	_, got = engine.refreshLeadGitHubReplyContext(t.Context(), task.ID, repo)
	if got == nil || *got != (workerIssueSnapshot{}) {
		t.Fatal("unverified body should invalidate the previous snapshot")
	}
	host.issue.IsPullRequest = false
	host.issueReadFailureAt = host.issueReads + 1
	lead, got = engine.refreshLeadGitHubReplyContext(t.Context(), task.ID, repo)
	if got == nil || *got != (workerIssueSnapshot{}) || !strings.Contains(lead, "read timeout") {
		t.Fatal("read failure must clear the old assignment context and explain why")
	}
	lead, got = engine.refreshLeadGitHubReplyContext(t.Context(), "missing", repo)
	if got == nil || *got != (workerIssueSnapshot{}) || !strings.Contains(lead, "Could not read the current task") {
		t.Fatal("local refresh failures must invalidate stale context too")
	}
}
