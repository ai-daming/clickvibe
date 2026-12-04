package runner

import (
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// setReplyText records a persisted human answer on the task, simulating a
// resolved needs_input reply that the no_changes authorization gate reads
// from the store.
func (h *controllerHarness) setReplyText(t *testing.T, text string) {
	t.Helper()
	task, err := h.db.UpdateTask(h.ctx, h.task.ID, h.task.State, func(current *store.Task) error {
		current.ReplyText = text
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	h.task = task
}

func TestParseLeadResultNoChanges(t *testing.T) {
	res, err := parseLeadResult(`{"status":"no_changes","summary":"Human authorized closure"}`)
	if err != nil || res.Status != "no_changes" || res.Summary != "Human authorized closure" {
		t.Fatalf("valid no_changes rejected: %+v (%v)", res, err)
	}
	if _, err := parseLeadResult("```json\n" + `{"status":"no_changes","summary":"fenced"}` + "\n```"); err != nil {
		t.Errorf("fenced no_changes rejected: %v", err)
	}
	for _, raw := range []string{
		`{"status":"no_changes"}`,
		`{"status":"no_changes","summary":"   "}`,
		`{"status":"no_changes","summary":"closed","question":"still open?"}`,
		`{"status":"no_changes","summary":"closed","options":["a"]}`,
		`{"status":"no_changes","summary":"closed","pr_body":"# PR"}`,
	} {
		if _, err := parseLeadResult(raw); err == nil {
			t.Errorf("invalid no_changes accepted: %q", raw)
		}
	}
}

func TestTaskControllerAcceptsAuthorizedNoChanges(t *testing.T) {
	h := newControllerHarness(t, 0)
	h.setReplyText(t, "No further code changes are needed; close this out.")
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.finish(t, `{"status":"no_changes","summary":"Human authorized a no-code closure"}`)
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err != nil || exit.outcome.Verdict.Status != "no_changes" ||
		exit.outcome.Verdict.Summary != "Human authorized a no-code closure" {
		t.Fatalf("no_changes completion: %+v", exit)
	}
	task, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The controller hands the verdict to the Lead engine: the terminal CAS
	// (merged if verified, otherwise cancelled) stays with controlLead.
	if task.State != store.Running {
		t.Fatalf("controller must leave the terminal transition to controlLead, task state: %s", task.State)
	}
	if task.PRBody != "" {
		t.Fatalf("no_changes must not persist a PR body: %q", task.PRBody)
	}
	turns, err := h.db.ActorTurns(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil || len(turns) != 1 || turns[0].Status != store.TurnDone {
		t.Fatalf("lead turn history: %+v (%v)", turns, err)
	}
}

func TestTaskControllerRejectsUnauthorizedNoChanges(t *testing.T) {
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.finish(t, `{"status":"no_changes","summary":"No human answer exists"}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "system_nudge") ||
		!strings.Contains(prompt, "no_changes verdict was rejected") {
		t.Fatalf("unauthorized no_changes was not nudged back: %s", prompt)
	}
	select {
	case exit := <-h.exit:
		t.Fatalf("unauthorized no_changes must not end the controller: %+v", exit)
	case <-time.After(25 * time.Millisecond):
	}
	task, err := h.db.Task(h.ctx, h.task.ID)
	if err != nil || task.State != store.Running {
		t.Fatalf("unauthorized no_changes must keep the task running: %+v (%v)", task, err)
	}
	if task.PRBody != "" {
		t.Fatalf("rejected no_changes must not persist a PR body: %q", task.PRBody)
	}
	// The Lead recovers with a normal done verdict afterwards.
	lead.finish(t, `{"status":"done","summary":"Continued and finished"}`)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("recovery after rejection: %+v", exit)
	}
}

func TestTaskControllerRejectsNoChangesWhileWorkersRun(t *testing.T) {
	h := newControllerHarness(t, 0)
	h.setReplyText(t, "Human authorized closure.")
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	w1, d1 := h.startWorker(t, "worker", "a")
	lead.finish(t, `{"status":"no_changes","summary":"Closing with a running worker"}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "running_workers") ||
		!strings.Contains(prompt, w1.WorkerID) {
		t.Fatalf("no_changes was not rejected for running workers: %s", prompt)
	}
	select {
	case exit := <-h.exit:
		t.Fatalf("no_changes with running workers must not end the controller: %+v", exit)
	case <-time.After(25 * time.Millisecond):
	}
	d1.finish(t, "worker result")
	h.awaitActor(t, w1.WorkerID, store.ActorIdle)
	// The worker result is steered into the still-running nudge turn, which
	// also settles the Lead mailbox for the final no_changes verdict.
	h.awaitLeadMailboxEmpty(t)
	lead.finish(t, `{"status":"no_changes","summary":"Human authorized closure"}`)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "no_changes" {
		t.Fatalf("no_changes after workers drained: %+v", exit)
	}
}

func TestTaskControllerDefersNoChangesForUndeliveredInput(t *testing.T) {
	h := newControllerHarness(t, 0)
	h.setReplyText(t, "Human authorized closure.")
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.mu.Lock()
	lead.blockSteer = true
	lead.mu.Unlock()
	_, d := h.startWorker(t, "last", "artifact.txt")
	d.finish(t, "late worker result")
	nextValue(t, h.ctx, lead.rejected)
	lead.finish(t, `{"status":"no_changes","summary":"Raced the last worker"}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, "late worker result") {
		t.Fatalf("undelivered worker result was lost before no_changes: %s", prompt)
	}
	select {
	case exit := <-h.exit:
		t.Fatalf("no_changes was accepted while mailbox input was pending: %+v", exit)
	case <-time.After(25 * time.Millisecond):
	}
	lead.finish(t, `{"status":"no_changes","summary":"Human authorized closure"}`)
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || exit.outcome.Verdict.Status != "no_changes" {
		t.Fatalf("no_changes after mail settled: %+v", exit)
	}
}
