package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shimtest"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/verification"
)

func TestWorkerPersonalSpaceSurvivesCloseAndRecall(t *testing.T) {
	harness := newControllerHarness(t, time.Minute)
	lead := nextValue(t, harness.ctx, harness.lead)
	nextValue(t, harness.ctx, lead.initial)
	if nextValue(t, harness.ctx, lead.starts).Env["CLICKVIBE_WORKER_HOME"] != "" {
		t.Fatal("Lead received a personal directory")
	}
	first, driver := harness.startWorker(t, "first", "first.go")
	home := nextValue(t, harness.ctx, driver.starts).Env["CLICKVIBE_WORKER_HOME"]
	if first.Identity == "" || !filepath.IsAbs(home) || strings.HasPrefix(home, first.WorktreePath) {
		t.Fatalf("missing independent identity or home: %+v %q", first, home)
	}
	note := filepath.Join(home, "idea.txt")
	if err := os.WriteFile(note, []byte("my unfinished thought"), 0600); err != nil {
		t.Fatal(err)
	}
	driver.finish(t, "done")
	harness.awaitActor(t, first.WorkerID, store.ActorIdle)
	harness.awaitLeadMailboxEmpty(t)
	spec := WorkerSpec{Identity: first.Identity, Label: "second", Prompt: "next assignment"}
	if _, err := harness.c.Spawn(harness.ctx, spec); err == nil {
		t.Fatal("same identity admitted before closing the old assignment")
	}
	if _, err := harness.c.Close(harness.ctx, first.WorkerID); err != nil {
		t.Fatal(err)
	}
	if err := harness.db.RecommendWorker(harness.ctx, harness.task.ID, first.Identity, "定位问题"); err != nil {
		t.Fatal(err)
	}
	if err := harness.db.DecideWorker(harness.ctx, 1, "approved"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("worktree not cleaned: %v", err)
	}
	second, err := harness.c.Spawn(harness.ctx, spec)
	if err != nil || second.WorkerID == first.WorkerID || second.Identity != first.Identity {
		t.Fatalf("recall: %+v %v", second, err)
	}
	returned := nextValue(t, harness.ctx, harness.worker)
	start := nextValue(t, harness.ctx, returned.starts)
	prompt := nextValue(t, harness.ctx, returned.initial)
	if !strings.Contains(prompt, "你已转正") || !strings.Contains(prompt, "cv-worker name") || !strings.Contains(prompt, spec.Prompt) || strings.Contains(prompt, "实习编号") {
		t.Fatalf("missing promotion or assignment: %s", prompt)
	}
	if start.Resume || start.Env["CLICKVIBE_WORKER_HOME"] != home || !strings.Contains(prompt, first.Identity) || strings.Contains(prompt, "my unfinished thought") {
		t.Fatalf("unexpected recalled session: %q %q", start.Env["CLICKVIBE_WORKER_HOME"], prompt)
	}
	if content, err := os.ReadFile(note); err != nil || string(content) != "my unfinished thought" {
		t.Fatalf("note lost: %q %v", content, err)
	}
	other, otherDriver := harness.startWorker(t, "second", "other.go")
	if other.Identity == first.Identity || nextValue(t, harness.ctx, otherDriver.starts).Env["CLICKVIBE_WORKER_HOME"] == home {
		t.Fatal("same label reused another Worker's identity")
	}
}

func TestControllerWorkersWithoutPathsRunConcurrently(t *testing.T) {
	h := newControllerHarness(t, time.Hour)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)

	spawn := func(label string) (WorkerStatus, *mockSession) {
		status, err := h.c.Spawn(h.ctx, WorkerSpec{Label: label, Prompt: "implement " + label})
		if err != nil || status.State != store.ActorRunning {
			t.Fatalf("spawn %s without assigned paths: %+v (%v)", label, status, err)
		}
		driver := nextValue(t, h.ctx, h.worker)
		nextValue(t, h.ctx, driver.initial)
		return status, driver
	}
	first, _ := spawn("first")
	second, _ := spawn("second")
	for _, id := range []string{first.WorkerID, second.WorkerID} {
		if _, err := h.db.ActiveActorTurn(h.ctx, h.task.ID, id); err != nil {
			t.Fatalf("worker %s is not concurrently active: %v", id, err)
		}
	}

	h.apply(t, "cancel", "")
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err != nil || !exit.outcome.Cancelled {
		t.Fatalf("cancel: %+v", exit)
	}
	h.awaitActor(t, first.WorkerID, store.ActorClosed)
	h.awaitActor(t, second.WorkerID, store.ActorClosed)
}

func TestWorkerPersonalSpaceRejectsRedirectedHome(t *testing.T) {
	harness := newControllerHarness(t, time.Minute)
	lead := nextValue(t, harness.ctx, harness.lead)
	nextValue(t, harness.ctx, lead.initial)
	root := filepath.Dir(harness.db.WorkerHome("fixture"))
	if err := os.Symlink(t.TempDir(), root); err != nil {
		t.Fatal(err)
	}
	status, err := harness.c.Spawn(harness.ctx, WorkerSpec{Label: "first", Prompt: "work"})
	if err != nil {
		t.Fatal(err)
	}
	harness.awaitActor(t, status.WorkerID, store.ActorFailed)
	actor, err := harness.db.Actor(harness.ctx, harness.task.ID, status.WorkerID)
	if err != nil || !strings.Contains(actor.LastSummary, "Worker personal directory") || strings.Contains(actor.LastSummary, "\n") {
		t.Fatalf("directory failure: %q %v", actor.LastSummary, err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("wrote through redirected home: %v %v", entries, err)
	}
}

func TestWorkerSpawnRechecksLeadInputAfterPreparingWorktree(t *testing.T) {
	const stop = "Stop. Do not start another Worker."
	var prepared Workspace
	var preparedID string
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		create := h.c.config.CreateWorker
		h.c.config.CreateWorker = func(ctx context.Context, id string) (Workspace, error) {
			ws, err := create(ctx, id)
			if err != nil {
				return ws, err
			}
			if preparedID == "" {
				prepared, preparedID = ws, id
				return ws, dialogueReply(ctx, h.db, h.task.ID, stop)
			}
			return ws, nil
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	if _, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "Stale plan", Prompt: "Implement stale plan"}); !errors.Is(err, errUndeliveredLeadInput) {
		t.Fatalf("spawn after committed reply: %v", err)
	}
	if preparedID == "" {
		t.Fatal("test did not reach worktree preparation")
	}
	if _, err := os.Stat(prepared.Dir); !os.IsNotExist(err) {
		t.Fatalf("prepared worktree was not removed: %v", err)
	}
	if _, err := h.db.Actor(h.ctx, h.task.ID, preparedID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stale worker actor was committed: %v", err)
	}
	if turns, err := h.db.ActorTurns(h.ctx, h.task.ID, preparedID); err != nil || len(turns) != 0 || len(h.worker) != 0 {
		t.Fatalf("stale spawn admitted %d turns and %d drivers: %v", len(turns), len(h.worker), err)
	}
	if prompt := nextValue(t, h.ctx, lead.steers); !strings.Contains(prompt, stop) {
		t.Fatalf("Lead steer omitted the stop: %q", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	h.startWorker(t, "updated plan", "allowed.txt")
}

func TestWorkerAdmissionRejectsUnseenReplyAndAllowsRecovery(t *testing.T) {
	h := newControllerHarness(t, time.Minute)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	idle, idleDriver := h.startWorker(t, "idle", "idle.txt")
	idleDriver.finish(t, "completed")
	h.awaitActor(t, idle.WorkerID, store.ActorIdle)
	h.awaitLeadMailboxEmpty(t)
	active, activeDriver := h.startWorker(t, "active", "active.txt")
	lead.mu.Lock()
	lead.blockSteer = true
	lead.mu.Unlock()

	const stop = "Stop assigning Workers until you have reviewed this."
	if err := dialogueReply(h.ctx, h.db, h.task.ID, stop); err != nil {
		t.Fatal(err)
	}
	nextValue(t, h.ctx, lead.rejected)
	if _, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "Stale plan", Prompt: "Implement stale plan"}); !errors.Is(err, errUndeliveredLeadInput) {
		t.Fatalf("spawn with unseen input: %v", err)
	}
	for _, worker := range []WorkerStatus{idle, active} {
		if _, err := h.c.Send(h.ctx, worker.WorkerID, "Stale steering", true); !errors.Is(err, errUndeliveredLeadInput) {
			t.Fatalf("send to %s with unseen input: %v", worker.WorkerID, err)
		}
		if pending, err := h.db.PendingActorMessages(h.ctx, h.task.ID, worker.WorkerID); err != nil || len(pending) != 0 {
			t.Fatalf("stale send was enqueued: %+v (%v)", pending, err)
		}
		if turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID); err != nil || len(turns) != 1 {
			t.Fatalf("stale send started another turn: %+v (%v)", turns, err)
		}
	}
	if len(idleDriver.initial)+len(activeDriver.initial)+len(activeDriver.aborts)+len(activeDriver.steers)+len(h.worker) != 0 {
		t.Fatal("stale request started, steered, or interrupted a worker")
	}
	if _, err := h.c.Abort(h.ctx, active.WorkerID); err != nil {
		t.Fatalf("abort during pending stop: %v", err)
	}
	nextValue(t, h.ctx, activeDriver.aborts)
	if _, err := h.c.Close(h.ctx, active.WorkerID); err != nil {
		t.Fatalf("close during pending stop: %v", err)
	}
	h.awaitActor(t, active.WorkerID, store.ActorClosed)

	lead.finish(t, `{"status":"needs_input","question":"This stale decision must wait."}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, stop) {
		t.Fatalf("next Lead turn omitted the stop: %q", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	if _, err := h.c.Send(h.ctx, idle.WorkerID, "Updated assignment", false); err != nil {
		t.Fatalf("send after Lead received input: %v", err)
	}
	if prompt := nextValue(t, h.ctx, idleDriver.initial); prompt != "Updated assignment" {
		t.Fatalf("resumed worker received %q", prompt)
	}
}

func TestWorkerReplacementRequiresFreshCommandAfterLeadInput(t *testing.T) {
	const stop = "Stop before starting the replacement turn."
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		h.c.config.Answer = func(*store.Tx, leadResult) error { return nil }
		h.c.config.WorkerChanges = func(ctx context.Context, _ store.Actor, success bool) ([]string, error) {
			// An admitted interrupt can finish just as a new human reply arrives.
			if success {
				return nil, nil
			}
			return nil, dialogueReply(ctx, h.db, h.task.ID, stop)
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	worker, session := h.startWorker(t, "interruptible", "work.txt")
	lead.mu.Lock()
	lead.blockSteer = true
	lead.mu.Unlock()

	status, err := h.c.Send(h.ctx, worker.WorkerID, "Replacement assignment", true)
	if err != nil || status.Delivery != "queued" {
		t.Fatalf("replacement did not stay queued: %+v (%v)", status, err)
	}
	nextValue(t, h.ctx, session.aborts)
	nextValue(t, h.ctx, lead.rejected)
	h.awaitActor(t, worker.WorkerID, store.ActorIdle)
	turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID)
	if err != nil || len(turns) != 1 || turns[0].Status != store.TurnAborted || len(session.initial) != 0 {
		t.Fatalf("replacement started before the stop reached Lead: %+v (%v)", turns, err)
	}
	if pending, err := h.db.PendingActorMessages(h.ctx, h.task.ID, store.LeadActorID(h.task.ID)); err != nil ||
		len(pending) != 1 || pending[0].Kind != store.MailboxHumanReply {
		t.Fatalf("deferred start emitted a Worker failure or dropped the reply: %+v (%v)", pending, err)
	}

	lead.finish(t, `{"status":"needs_input","question":"This stale decision must wait."}`)
	if prompt := nextValue(t, h.ctx, lead.initial); !strings.Contains(prompt, stop) {
		t.Fatalf("Lead did not receive stop: %q", prompt)
	}
	h.awaitLeadMailboxEmpty(t)
	inputTurn := h.lastTurn(t, store.LeadActorID(h.task.ID))
	lead.finish(t, `{"status":"answer","summary":"Stop received."}`)
	nextValue(t, h.ctx, lead.initial) // The existing continuation nudge follows the persisted answer.
	if _, err := h.db.OpenAttention(h.ctx, h.task.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("superseded assignment created a human attention: %v", err)
	}
	if turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID); err != nil ||
		len(turns) != 1 || len(session.initial)+len(session.steers) != 0 {
		t.Fatalf("before explicit continuation: turns=%d prompts=%d err=%v", len(turns), len(session.initial)+len(session.steers), err)
	}
	assertWorkerMailboxOrder(t, h, worker.WorkerID, inputTurn.ID, "Replacement assignment", "")
	if status, err := h.c.Status(h.ctx, worker.WorkerID); err != nil || !strings.Contains(status.Summary, "fresh cv-worker send") {
		t.Fatalf("superseded work unavailable in Worker status: %+v (%v)", status, err)
	}
	if _, err := h.c.Send(h.ctx, worker.WorkerID, "Fresh assignment", false); err != nil {
		t.Fatal(err)
	}
	if prompt := nextValue(t, h.ctx, session.initial); prompt != "Fresh assignment" {
		t.Fatalf("replacement prompt: %q", prompt)
	}
	session.finish(t, "continued")
	h.awaitActor(t, worker.WorkerID, store.ActorIdle)
	if turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID); err != nil ||
		len(turns) != 2 || turns[1].Status != store.TurnDone || len(session.initial)+len(session.steers) != 0 {
		t.Fatalf("after explicit continuation: turns=%+v extra prompts=%d err=%v", turns, len(session.initial)+len(session.steers), err)
	}
	assertWorkerMailboxOrder(t, h, worker.WorkerID, inputTurn.ID, "Replacement assignment", "Fresh assignment")
	t.Log("replacement prompts before receipt/after receipt and answer=0, explicit prompts=1, original turns=1, final turns=2")
}

// TestWorkerFinishedPayloadStaysBoundedWithExactRunReference is the issue
// #425 regression: a huge successful result reaches the Lead as one bounded,
// single-line payload summary with the exact run reference, while the full
// text stays on the persisted run surfaces and in the managed log reference.
func TestWorkerFinishedPayloadStaysBoundedWithExactRunReference(t *testing.T) {
	const marker = "unbounded-evidence-marker"
	long := strings.Repeat("完成段落。", 3000) + marker + strings.Repeat(" tail", 500)
	h := newControllerHarness(t, 0)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.mu.Lock()
	lead.blockSteer = true // keep the result mailbox payload pending for inspection
	lead.mu.Unlock()
	worker, driver := h.startWorker(t, "verbose", "verbose.txt")
	driver.settle(t, SessionEvent{Text: long, Usage: Usage{In: 12, Out: 3}})
	h.awaitActor(t, worker.WorkerID, store.ActorIdle)

	turn := h.lastTurn(t, worker.WorkerID)
	if turn.Status != store.TurnDone || turn.Summary != long {
		t.Fatalf("managed run summary lost the full result text: status=%s runes=%d", turn.Status, utf8.RuneCountInString(turn.Summary))
	}
	eventSummary, eventStatus := h.runFinishedSummary(t, turn.ID)
	if eventStatus != store.TurnDone || eventSummary != long {
		t.Fatalf("run.finished summary did not retain the full source: status=%s runes=%d", eventStatus, utf8.RuneCountInString(eventSummary))
	}
	actor, err := h.db.Actor(h.ctx, h.task.ID, worker.WorkerID)
	if err != nil || actor.LastSummary != long {
		t.Fatalf("actor summary did not retain the full source: %+v (%v)", actor, err)
	}

	var payload workerEventPayload
	if err := json.Unmarshal(h.pendingLeadPayload(t, "worker_finished"), &payload); err != nil {
		t.Fatalf("decode worker_finished payload: %v", err)
	}
	if payload.RunID != turn.ID || payload.RunID <= 0 {
		t.Fatalf("payload run_id = %d, want the exact finished run %d", payload.RunID, turn.ID)
	}
	if payload.LogPath != turn.LogPath {
		t.Fatalf("payload log_path = %q, want the managed run log %q", payload.LogPath, turn.LogPath)
	}
	if payload.WorkerID != worker.WorkerID || payload.Label != "verbose" || !slices.Equal(payload.ChangedFiles, []string{"verbose.txt"}) {
		t.Fatalf("payload identity or scope metadata changed: %+v", payload)
	}
	if runes := utf8.RuneCountInString(payload.Summary); runes > diagnosticSummaryLimit {
		t.Fatalf("payload summary is unbounded with %d runes", runes)
	}
	if strings.Contains(payload.Summary, marker) || strings.Contains(payload.Summary, long) {
		t.Fatal("payload duplicated the unbounded result text")
	}
	if strings.ContainsAny(payload.Summary, "\n\r\t") || !utf8.ValidString(payload.Summary) {
		t.Fatalf("payload summary is not one valid line: %q", clampSummary(payload.Summary))
	}
	folded := strings.Join(strings.Fields(shortActorSummary(long)), " ")
	if !strings.HasPrefix(folded, strings.TrimSuffix(payload.Summary, "...")) || !strings.HasSuffix(payload.Summary, "...") {
		t.Fatalf("payload summary is not a bounded prefix of the result: %q", clampSummary(payload.Summary))
	}

	h.apply(t, "cancel", "")
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err != nil || !exit.outcome.Cancelled {
		t.Fatalf("cancel: %+v", exit)
	}
	h.awaitActor(t, worker.WorkerID, store.ActorClosed)
}

// TestWorkerStalledPayloadNamesPhaseAndExactRun pins the stalled handoff: the
// watchdog result names its phase, stays bounded and carries the exact run.
func TestWorkerStalledPayloadNamesPhaseAndExactRun(t *testing.T) {
	h := newControllerHarness(t, 100*time.Millisecond)
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	lead.mu.Lock()
	lead.blockSteer = true // keep the stalled payload pending for inspection
	lead.mu.Unlock()
	worker, driver := h.startWorker(t, "stalled", "stalled.txt")
	nextValue(t, h.ctx, driver.aborts)
	nextValue(t, h.ctx, lead.rejected) // the blocked stall wake stays pending
	h.awaitActor(t, worker.WorkerID, store.ActorFailed)

	turn := h.lastTurn(t, worker.WorkerID)
	var payload workerEventPayload
	if err := json.Unmarshal(h.pendingLeadPayload(t, "worker_stalled"), &payload); err != nil {
		t.Fatalf("decode worker_stalled payload: %v", err)
	}
	if payload.RunID != turn.ID || payload.RunID <= 0 {
		t.Fatalf("stalled payload run_id = %d, want the exact stalled run %d", payload.RunID, turn.ID)
	}
	if payload.State != store.ActorFailed || payload.WorkerID != worker.WorkerID {
		t.Fatalf("stalled payload identity: %+v", payload)
	}
	if !strings.Contains(payload.Summary, "Worker watchdog stall:") {
		t.Fatalf("stalled payload lost its phase: %q", payload.Summary)
	}
	if strings.ContainsAny(payload.Summary, "\n\r") || utf8.RuneCountInString(payload.Summary) > diagnosticSummaryLimit {
		t.Fatalf("stalled payload is unbounded: %q", payload.Summary)
	}

	h.apply(t, "cancel", "")
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err != nil || !exit.outcome.Cancelled {
		t.Fatalf("cancel: %+v", exit)
	}
	h.awaitActor(t, worker.WorkerID, store.ActorClosed)
}

// TestLeadWakeCarriesHandoffGuidance pins the near-dispatch guidance: a Lead
// wake carrying a Worker result event explains the exact-run log read, raw
// paging and the verification advisory usage — while the log root is
// reachable, so every advised action is executable.
func TestLeadWakeCarriesHandoffGuidance(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	h := newControllerHarness(t, 0, func(h *controllerHarness) {
		h.c.config.LogRoot = root
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	worker, driver := h.startWorker(t, "guided", "guided.txt")
	lead.finish(t, "waiting for the guided worker result")
	driver.finish(t, "guided result")
	prompt := nextValue(t, h.ctx, lead.initial)
	for _, want := range []string{"worker_finished", worker.WorkerID, "Worker result handoff", "--run-id", "--raw --offset", "verification advisory",
		// The retained-artifact handoff rides the same wake: references by
		// exact run, bounded reads, and the unproven rule.
		"Lead Worker retained artifacts", "cv-worker artifact-get --ref REF", "unproven",
		// The reuse contract rides the terminal wake too: applicability and
		// entry evidence stay distinct, artifact_status is scoped to managed
		// references, and infeasible ended-turn retries are replaced by
		// fresh-turn reruns or an explicit missing outcome.
		"reusable proof only when the advisory applicability is matches_current_head", "legacy or absent artifact_index",
		"fresh Worker turn on the current candidate"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("Lead wake lost %q", want)
		}
	}
	h.awaitLeadMailboxEmpty(t)
	lead.finish(t, `{"status":"done","summary":"integrated the guided result"}`)
	exit := nextValue(t, h.ctx, h.exit)
	if exit.err != nil || exit.outcome.Verdict.Status != "done" {
		t.Fatalf("completion: %+v", exit)
	}
}

// TestWorkerAssignmentPromptDocumentsArtifactRetention pins the Worker-side
// guidance: large evidence is retained through the managed artifact path
// before finishing, because retention binds to the exact active turn.
func TestWorkerAssignmentPromptDocumentsArtifactRetention(t *testing.T) {
	spec := WorkerSpec{Label: "retain", Prompt: "Implement the assignment."}
	prompt := workerAssignmentPrompt(spec, config.Role{Backend: config.BackendPi, Model: "test"})
	for _, want := range []string{
		"Before finishing, retain evidence that must outlive this worktree",
		"cv-worker artifact-put --path PATH --name NAME",
		"cite the printed managed reference in your finish or failure text",
		"record --artifact-index",
		"Retention binds to your exact active turn, so a file retained after finishing is not bound to this run",
		"the Lead reads retained evidence by reference, never from your worktree path",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("worker prompt is missing artifact retention guidance %q", want)
		}
	}
}

func assertWorkerMailboxOrder(t *testing.T, h *controllerHarness, workerID string, leadTurnID int64, staleText, freshText string) {
	t.Helper()
	rows, err := h.db.ListActorMessages(h.ctx, h.task.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	var stale, human, fresh store.ActorMessage
	for _, row := range rows {
		if row.ToActorID == store.LeadActorID(h.task.ID) && (row.Kind == store.MailboxHumanReply || row.Kind == store.MailboxSteer) {
			human = row
		}
		if row.ToActorID != workerID {
			continue
		}
		var body map[string]string
		if err := json.Unmarshal(row.Payload, &body); err != nil {
			t.Fatal(err)
		}
		switch body["message"] {
		case staleText:
			if stale.ID != 0 {
				t.Fatal("stale command duplicated")
			}
			stale = row
		case freshText:
			if fresh.ID != 0 {
				t.Fatal("fresh command duplicated")
			}
			fresh = row
		}
	}
	if stale.ID == 0 || stale.ID >= human.ID || stale.Status != "dropped" || !stale.DeliveredAt.IsZero() || human.Status != "delivered" {
		t.Fatalf("stale and human mailbox disposition: stale=%+v human=%+v", stale, human)
	}
	if freshText != "" && (human.ID >= fresh.ID || fresh.Status != "delivered" || fresh.DeliveredAt.IsZero()) {
		t.Fatalf("fresh mailbox disposition: human=%+v fresh=%+v", human, fresh)
	}
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		inputs, err := tx.LeadTurnInputs(h.task.ID, leadTurnID)
		if err != nil {
			return err
		}
		var previous int64
		var receipts int
		for _, input := range inputs {
			if input.ID <= previous {
				return fmt.Errorf("Lead input IDs are out of order: %d after %d", input.ID, previous)
			}
			previous = input.ID
			if input.ID == human.ID {
				receipts++
			}
		}
		if receipts != 1 {
			return fmt.Errorf("unexpected Lead receipt for turn %d: %+v", leadTurnID, inputs)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("ordered mailbox stale=%d:%s human=%d:%s fresh=%d:%s", stale.ID, stale.Status, human.ID, human.Status, fresh.ID, fresh.Status)
}

func TestWorkerSpawnBlockedCleanupFailureIsRedacted(t *testing.T) {
	const secret = "ghp_fixtureSecretToken123456789"
	const detail = "fixture worktree removal denied"
	h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
		create := h.c.config.CreateWorker
		h.c.config.CreateWorker = func(ctx context.Context, id string) (Workspace, error) {
			ws, err := create(ctx, id)
			if err != nil {
				return ws, err
			}
			return ws, dialogueReply(ctx, h.db, h.task.ID, "Stop before starting work.")
		}
		h.c.config.RemoveWorker = func(context.Context, store.Actor) error {
			return errors.New(detail + "\n" + secret + strings.Repeat(" extra", 500))
		}
	})
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	_, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "Stale plan", Prompt: "Implement stale plan"})
	if !errors.Is(err, errUndeliveredLeadInput) {
		t.Fatalf("spawn lost its admission failure: %v", err)
	}
	message := err.Error()
	if !strings.Contains(message, "Worker turn admission") || !strings.Contains(message, detail) ||
		strings.ContainsAny(message, "\r\n") || strings.Contains(message, secret) || len(message) > 500 {
		t.Fatalf("cleanup cause was missing or unsafe: %q", message)
	}
	if len(h.worker) != 0 {
		t.Fatal("blocked spawn started a Worker driver")
	}
}

type gatedWorkerSteer struct {
	*mockSession
	entered chan struct{}
	release chan error
}

func (d *gatedWorkerSteer) SendRunning(ctx context.Context, prompt string, mode SendMode) error {
	d.entered <- struct{}{}
	select {
	case err := <-d.release:
		if err != nil {
			return err
		}
		return d.mockSession.SendRunning(ctx, prompt, mode)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestWorkerIssuedSteerAndQueuedSendAcrossHumanInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "acknowledged", want: "delivered"},
		{name: "uncertain", err: errors.New("fixture link failed\nghp_fixtureSecretToken123456789"), want: "dropped"},
		{name: "known_unsent", err: ErrSteerUnsupported, want: "dropped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, release := make(chan struct{}, 1), make(chan error, 1)
			h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
				factory := h.c.config.NewDriver
				h.c.config.NewDriver = func(role config.Role) (SessionDriver, error) {
					driver, err := factory(role)
					if role.Backend == "pi" && err == nil {
						driver = &gatedWorkerSteer{mockSession: driver.(*mockSession), entered: entered, release: release}
					}
					return driver, err
				}
			})
			lead := nextValue(t, h.ctx, h.lead)
			nextValue(t, h.ctx, lead.initial)
			worker, session := h.startWorker(t, "running", "work.txt")
			// The mock exposes its prompt before the controller settles its
			// launch operation. Start the steer after that acknowledgement.
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				rows, err := h.db.ListActorMessages(h.ctx, h.task.ID, 20)
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) == 1 && rows[0].Status == "delivered" {
					break
				}
				nextValue(t, h.ctx, ticker.C)
			}
			first := make(chan workerResponse, 1)
			go func() {
				status, err := h.c.Send(h.ctx, worker.WorkerID, "in flight", false)
				first <- workerResponse{status: status, err: err}
			}()
			nextValue(t, h.ctx, entered)
			if status, err := h.c.Send(h.ctx, worker.WorkerID, "queued old work", false); err != nil || status.Delivery != "queued" {
				t.Fatalf("second command: %+v (%v)", status, err)
			}
			h.apply(t, "steer", "Stop queued work")
			if prompt := nextValue(t, h.ctx, lead.steers); prompt != "Stop queued work" {
				t.Fatalf("Lead received %q", prompt)
			}
			h.awaitLeadMailboxEmpty(t)
			inputTurn := h.lastTurn(t, store.LeadActorID(h.task.ID))
			release <- tc.err
			resp := nextValue(t, h.ctx, first)
			wantPrompts := 0
			if tc.err == nil {
				wantPrompts = 1
				if resp.err != nil || nextValue(t, h.ctx, session.steers) != "in flight" {
					t.Fatalf("issued steer result: %+v", resp)
				}
			} else if tc.want == "dropped" && !errors.Is(tc.err, ErrSteerUnsupported) {
				if !errors.Is(resp.err, tc.err) || resp.status.Delivery != "uncertain" ||
					strings.ContainsAny(resp.err.Error(), "\r\n") || strings.Contains(resp.err.Error(), "ghp_") {
					t.Fatalf("unsafe uncertain steer result: %+v", resp)
				}
			}
			// While held, closing remains valid. Await the stale disposition
			// before closing so the close itself cannot satisfy the assertion.
			for {
				status, err := h.c.Status(h.ctx, worker.WorkerID)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(status.Summary, "superseded") {
					break
				}
			}
			assertWorkerMailboxOrder(t, h, worker.WorkerID, inputTurn.ID, "queued old work", "")
			rows, err := h.db.ListActorMessages(h.ctx, h.task.ID, 20)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) < 2 || !strings.Contains(string(rows[1].Payload), "in flight") || rows[1].Status != tc.want {
				t.Fatalf("issued command disposition: %+v", rows)
			}
			if _, err := h.c.Abort(h.ctx, worker.WorkerID); err != nil {
				t.Fatal(err)
			}
			nextValue(t, h.ctx, session.aborts)
			if _, err := h.c.Close(h.ctx, worker.WorkerID); err != nil {
				t.Fatal(err)
			}
			turns, err := h.db.ActorTurns(h.ctx, h.task.ID, worker.WorkerID)
			if err != nil || len(turns) != 1 || len(session.initial)+len(session.steers)+len(entered) != 0 {
				t.Fatalf("Worker side effects: turns=%d prompts=%d extra sends=%d err=%v", len(turns), len(session.initial)+len(session.steers), len(entered), err)
			}
			t.Logf("in-flight prompts=%d queued prompts=0 Worker turns=1, issued=%s", wantPrompts, tc.want)
		})
	}
}

func TestWorkerDispatchAfterSQLiteReopen(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db, task, repo, root := newDetachedStore(t)
	workerID := "w-recovered"
	leadID := store.LeadActorID(task.ID)
	if err := db.Change(ctx, func(tx *store.Tx) error {
		lead := newLeadActor(task.ID, repo, filepath.Join(root, "lead"), Workspace{Dir: root})
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		worker := store.Actor{ID: workerID, TaskID: task.ID, Role: "worker", Label: "recovered",
			Backend: "pi", WorktreePath: filepath.Join(root, "worker"), State: store.ActorIdle}
		if err := tx.CreateActor(&worker); err != nil {
			return err
		}
		// The first row models a recovered operation whose issue committed.
		// The other two were pending at shutdown, one from the legacy path.
		for _, cmd := range []struct{ text, kind string }{
			{"issued with no receipt", store.MailboxWorkerCommand},
			{"queued before restart", store.MailboxWorkerCommand},
			{"legacy before restart", store.MailboxSteer},
		} {
			msg, err := tx.EnqueueActorMessage(store.ActorMessage{TaskID: task.ID, ToActorID: workerID,
				FromActorID: leadID, Kind: cmd.kind, Payload: json.RawMessage(fmt.Sprintf(`{"message":%q}`, cmd.text))})
			if err != nil {
				return err
			}
			if cmd.text == "issued with no receipt" {
				if err := tx.DropWorkerMessages(task.ID, workerID, []int64{msg.ID}); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := dialogueReply(ctx, db, task.ID, "Stop work queued by the previous daemon"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	lead, worker := newMockSession(), newMockSession()
	cfg := detachedConfig(db, task, repo, root, nil)
	cfg.Answer = func(*store.Tx, leadResult) error { return nil }
	cfg.NewDriver = func(role config.Role) (SessionDriver, error) {
		if role.Backend == "codex" {
			return lead, nil
		}
		return worker, nil
	}
	cfg.RemoveWorker = nil
	ctrl := NewTaskController(cfg)
	exit := make(chan controllerExit, 1)
	go func() { result, err := ctrl.Run(ctx); exit <- controllerExit{result, err} }()
	defer func() { cancel(); <-ctrl.done }()
	if prompt := nextValue(t, ctx, lead.initial); !strings.Contains(prompt, "Stop work queued") {
		t.Fatalf("restored Lead input: %q", prompt)
	}
	h := &controllerHarness{ctx: ctx, db: db, task: task, c: ctrl}
	h.awaitLeadMailboxEmpty(t)
	inputTurn := h.lastTurn(t, leadID)
	lead.finish(t, `{"status":"answer","summary":"Stop received after restart."}`)
	nextValue(t, ctx, lead.initial)
	if turns, err := db.ActorTurns(ctx, task.ID, workerID); err != nil || len(turns) != 0 || len(worker.initial) != 0 {
		t.Fatalf("recovered command replayed: turns=%d prompts=%d err=%v", len(turns), len(worker.initial), err)
	}
	if _, err := ctrl.Send(ctx, workerID, "explicit after restart", false); err != nil {
		t.Fatal(err)
	}
	if prompt := nextValue(t, ctx, worker.initial); prompt != "explicit after restart" {
		t.Fatalf("recovered Worker received %q", prompt)
	}
	worker.finish(t, "continued")
	h.awaitActor(t, workerID, store.ActorIdle)
	// The worker result is queued in the same transaction as the idle state.
	// Let the Lead receive it before completing the current turn.
	h.awaitLeadMailboxEmpty(t)
	for _, text := range []string{"queued before restart", "legacy before restart", "issued with no receipt"} {
		assertWorkerMailboxOrder(t, h, workerID, inputTurn.ID, text, "explicit after restart")
	}
	if turns, err := db.ActorTurns(ctx, task.ID, workerID); err != nil || len(turns) != 1 || len(worker.initial) != 0 {
		t.Fatalf("fresh command duplicated: turns=%d extra prompts=%d err=%v", len(turns), len(worker.initial), err)
	}
	lead.finish(t, doneVerdict())
	if out := nextValue(t, ctx, exit); out.err != nil {
		t.Fatal(out.err)
	}
	t.Log("after SQLite reopen: recovered turns=0 prompts=0, explicit turns=1 prompts=1")
}

func TestWorkerAdoptedWithPendingCommandChecksRecoveredMailbox(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db, task, repo, root := newDetachedStore(t)
	leadID := store.LeadActorID(task.ID)
	actor := store.Actor{ID: "w-adopted", TaskID: task.ID, Role: "worker", Label: "adopted",
		Backend: "pi", WorktreePath: root, State: store.ActorIdle}
	turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		lead := newLeadActor(task.ID, repo, filepath.Join(root, "lead"), Workspace{Dir: root})
		if err := tx.CreateActor(&lead); err != nil {
			return err
		}
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		if err := tx.StartActorTurn(&turn, func(t *store.ActorTurn) error {
			log, err := runlog.PrepareActorLog(filepath.Join(root, "logs"), task, actor, t, "original")
			if err != nil {
				return err
			}
			return log.Close()
		}); err != nil {
			return err
		}
		_, err := tx.EnqueueActorMessage(store.ActorMessage{TaskID: task.ID, ToActorID: actor.ID,
			FromActorID: leadID, Kind: store.MailboxWorkerCommand, Interrupt: true,
			Payload: json.RawMessage(`{"message":"old command for the adopted Worker"}`)})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := dialogueReply(ctx, db, task.ID, "Stop the pending replacement"); err != nil {
		t.Fatal(err)
	}
	lead, worker := newMockDetached(), newMockDetached()
	worker.mockSession.running = true
	ready := make(chan error, 1)
	cfg := detachedConfig(db, task, repo, root, func(err error) { ready <- err })
	cfg.RemoveWorker = nil
	cfg.Detached = &DetachedSessions{
		New: func(ShimIdentity) DetachableSession { return lead },
		Attach: func(_ context.Context, _ SessionConfig, meta shim.Meta, anchor string) (DetachableSession, error) {
			if meta.ActorID != actor.ID || anchor != turnAnchor(&turn) {
				return nil, fmt.Errorf("unexpected adopted actor %s anchor %s", meta.ActorID, anchor)
			}
			return worker, nil
		},
	}
	cfg.Adopted = map[string]shim.Meta{actor.ID: {TaskID: task.ID, ActorID: actor.ID, Role: "worker"}}
	cfg.CheckPendingDelivery = true
	ctrl := NewTaskController(cfg)
	go func() { _, _ = ctrl.Run(ctx) }()
	defer func() { cancel(); <-ctrl.done }()
	if err := nextValue(t, ctx, ready); err != nil {
		t.Fatal(err)
	}
	nextValue(t, ctx, lead.initial)
	h := &controllerHarness{ctx: ctx, db: db, task: task, c: ctrl}
	h.awaitLeadMailboxEmpty(t)
	if turns, err := db.ActorTurns(ctx, task.ID, actor.ID); err != nil || len(turns) != 1 ||
		len(worker.initial)+len(worker.steers)+len(worker.aborts) != 0 {
		t.Fatalf("adopted Worker was disturbed: turns=%d prompts=%d steers=%d aborts=%d err=%v",
			len(turns), len(worker.initial), len(worker.steers), len(worker.aborts), err)
	}
	worker.finish(t, "original turn completed")
	h.awaitActor(t, actor.ID, store.ActorIdle)
	inputTurn := h.lastTurn(t, leadID)
	if _, err := ctrl.Send(ctx, actor.ID, "explicit after adoption", false); err != nil {
		t.Fatal(err)
	}
	if prompt := nextValue(t, ctx, worker.initial); prompt != "explicit after adoption" {
		t.Fatalf("adopted Worker received %q", prompt)
	}
	worker.finish(t, "continued")
	h.awaitActor(t, actor.ID, store.ActorIdle)
	assertWorkerMailboxOrder(t, h, actor.ID, inputTurn.ID, "old command for the adopted Worker", "explicit after adoption")
	if turns, err := db.ActorTurns(ctx, task.ID, actor.ID); err != nil || len(turns) != 2 ||
		len(worker.initial)+len(worker.steers)+len(worker.aborts) != 0 {
		t.Fatalf("unexpected extra adoption work: turns=%d extra prompts=%d err=%v", len(turns), len(worker.initial)+len(worker.steers), err)
	}
	t.Log("adopted Worker preserved original turn, recovered command prompts=0 aborts=0, explicit prompts=1, total turns=2")
}

// startPiFallbackController starts one detached controller whose Worker role
// carries the opt-in Pi backup model, with the Lead served by the mock
// detached session and Workers running the real managed Pi launcher. Options
// run before Run starts, so any value they configure stays immutable while
// the controller's own event loop owns it.
func startPiFallbackController(t *testing.T, cli CLI, ds *DetachedSessions, options ...func(*TaskController)) (*TaskController, *store.Store, store.Task) {
	t.Helper()
	db, task, repo, root := newDetachedStore(t)
	repo.Roles.Worker.Model = "zai-coding-cn/glm-5.3-flash"
	repo.Roles.Worker.FallbackModel = "deepseek/deepseek-flash"
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan error, 1)
	cfg := detachedConfig(db, task, repo, root, func(err error) { ready <- err })
	cfg.Detached = ds
	c := NewTaskController(cfg)
	for _, option := range options {
		option(c)
	}
	exit := make(chan error, 1)
	go func() { _, err := c.Run(ctx); exit <- err }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-exit:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Error(err)
			}
		case <-time.After(8 * time.Second):
			t.Error("controller did not shut down")
		}
	})
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("controller did not become ready")
	}
	return c, db, task
}

// TestWorkerPiFallbackFailureDeliversOneLeadResult drives the real controller
// Worker entry with real Pi 1.7.0 RPC and fixed loopback providers: when both
// routes answer with rate limit evidence, exactly one Worker failure reaches
// the Lead result mailbox naming both models with one bounded redacted cause
// each, and the actor is failed.
func TestWorkerPiFallbackFailureDeliversOneLeadResult(t *testing.T) {
	testWorkerPiFallbackFailure(t, `{"error":{"code":"1302","message":"busy"}}`, "Too many requests",
		"HTTP 429 provider rate limit (code 1302)", "HTTP 429 provider rate limit")
}

func TestWorkerPiFallbackBothQuotaDeliversOneLeadResult(t *testing.T) {
	const cause = "HTTP 429 provider quota or billing limit"
	testWorkerPiFallbackFailure(t, `{"error":{"code":"billing_hard_limit_reached","message":"fixture-key"}}`, "Quota exhausted", cause, cause)
}

func testWorkerPiFallbackFailure(t *testing.T, primaryBody, backupBody, primaryCause, backupCause string) {
	t.Helper()
	zaiCapture, zai := captureCompletions(t, "glm-5.3-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiJSONError(w, http.StatusTooManyRequests, primaryBody)
	})
	deepseekCapture, deepseek := captureCompletions(t, "deepseek-flash", func(_ int, w http.ResponseWriter, _ *http.Request) {
		writePiStatus(w, http.StatusTooManyRequests, "text/plain; charset=utf-8", backupBody)
	})
	newPiFallbackFixture(t, zai, deepseek)

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runtimeDir := t.TempDir()
	shimtest.RegisterRuntime(t, runtimeDir)
	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	turns := NewPiTurns(2)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	ds := NewDetachedSessions(cli, runtimeDir, binary)
	newSession := ds.New
	ds.New = func(id ShimIdentity) DetachableSession {
		if id.Role == "lead" {
			return newMockDetached()
		}
		return newSession(id)
	}
	c, db, task := startPiFallbackController(t, cli, ds)

	spawnCtx, stopSpawn := context.WithTimeout(t.Context(), 5*time.Second)
	status, err := c.Spawn(spawnCtx, WorkerSpec{Label: "fallback", Prompt: "Use the model fixture."})
	stopSpawn()
	if err != nil || status.State != store.ActorRunning {
		t.Fatalf("spawned %+v: %v", status, err)
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		actor, err := db.Actor(t.Context(), task.ID, status.WorkerID)
		if err != nil {
			t.Fatal(err)
		}
		if actor.State == store.ActorFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not fail in time: %+v", actor)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Exactly one Worker failure reaches the Lead result mailbox for this
	// specific Worker turn, naming both models with two independent bounded
	// redacted limit causes.
	var stalledPayload json.RawMessage
	failed, err := db.ListActorMessages(t.Context(), task.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range failed {
		if message.Kind != "worker_failed" || message.ToActorID != store.LeadActorID(task.ID) {
			continue
		}
		if stalledPayload != nil {
			t.Fatalf("Lead received a second worker_failed result: %s", message.Payload)
		}
		var body struct {
			WorkerID string `json:"worker_id"`
			Summary  string `json:"summary"`
		}
		if json.Unmarshal(message.Payload, &body) != nil {
			t.Fatalf("worker_failed payload = %s", message.Payload)
		}
		if body.WorkerID != status.WorkerID {
			t.Fatalf("worker_failed result belongs to %s, want %s", body.WorkerID, status.WorkerID)
		}
		summary := body.Summary
		for _, want := range []string{
			"zai-coding-cn/glm-5.3-flash: " + primaryCause,
			"deepseek/deepseek-flash: " + backupCause,
		} {
			if !strings.Contains(summary, want) {
				t.Fatalf("Lead mailbox summary missing independent cause %s: %q", want, summary)
			}
		}
		if strings.ContainsFunc(summary, unicode.IsControl) || len(summary) > 300 || strings.Contains(summary, "fixture-key") {
			t.Fatalf("Lead mailbox summary is not one bounded redacted line: %q", summary)
		}
		stalledPayload = message.Payload
	}
	if stalledPayload == nil {
		t.Fatal("no worker_failed message reached the Lead mailbox")
	}
	if got := zaiCapture.count(); got != 1 {
		t.Fatalf("primary requests = %d, want 1 armed attempt", got)
	}
	if got := deepseekCapture.count(); got != 1 {
		t.Fatalf("backup requests = %d, want 1 armed attempt", got)
	}
	// The daemon persisted the shared cooldown for both physical models.
	awaitPiCooldown(t, shared, "zai-coding-cn/glm-5.3-flash", primaryCause)
	awaitPiCooldown(t, shared, "deepseek/deepseek-flash", backupCause)
}

// awaitWorkerState polls the actor until it reaches the wanted state.
func awaitWorkerState(t *testing.T, db *store.Store, task store.Task, workerID, state string) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		actor, err := db.Actor(t.Context(), task.ID, workerID)
		if err != nil {
			t.Fatal(err)
		}
		if actor.State == state {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker %s did not reach %s in time: %+v", workerID, state, actor)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// leadWorkerFinished returns the summary of the worker_finished message a
// worker delivered to the Lead result mailbox.
func leadWorkerFinished(t *testing.T, db *store.Store, task store.Task) string {
	t.Helper()
	messages, err := db.ListActorMessages(t.Context(), task.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	summary := ""
	for _, message := range messages {
		if message.Kind != "worker_finished" || message.ToActorID != store.LeadActorID(task.ID) {
			continue
		}
		var body struct {
			Summary string `json:"summary"`
		}
		if json.Unmarshal(message.Payload, &body) != nil {
			t.Fatalf("worker_finished payload = %s", message.Payload)
		}
		summary = body.Summary
	}
	return summary
}

// TestWorkerPiFallbackSuccessSharedCooldownAndExpiry drives the real
// controller Worker entry with real Pi 1.7.0 and fixed loopback providers:
// a Worker that hits a definite rate limit after one completed tool effect
// delivers its successful result through the Lead mailbox with the effect
// performed once; a second Worker in the same daemon observes the shared
// cooldown and skips the primary before any inference; after expiry a third
// Worker prefers the recovered primary.
func TestWorkerPiFallbackSuccessSharedCooldownAndExpiry(t *testing.T) {
	if os.Getenv("CLICKVIBE_TEST_PI_RUNTIME") == "" {
		t.Skip("set CLICKVIBE_TEST_PI_RUNTIME=1 with the supported Pi package on PATH")
	}
	if _, err := exec.LookPath("pi"); err != nil {
		t.Skip("no pi executable on PATH")
	}
	t.Setenv("PI_OFFLINE", "1")
	t.Setenv("ZAI_CODING_CN_API_KEY", "fixture-key")
	t.Setenv("DEEPSEEK_API_KEY", "fixture-key")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	var zaiRequests, deepseekRequests atomic.Int32
	zai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		n := zaiRequests.Add(1)
		switch {
		case n == 1:
			writePiFixtureStream(w, `{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"echo once >> tool-count\"}"}}]}`, "tool_calls")
		case n == 2:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"code":"1302","message":"busy"}}`)
		default:
			writePiFixtureStream(w, `{"content":"primary recovered"}`, "stop")
		}
	}))
	defer zai.Close()
	deepseek := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		deepseekRequests.Add(1)
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	}))
	defer deepseek.Close()
	agentDir := t.TempDir()
	models := fmt.Sprintf(`{"providers":{"zai-coding-cn":{"baseUrl":%q,"apiKey":"fixture-key"},"deepseek":{"baseUrl":%q}}}`,
		zai.URL+"/v1", deepseek.URL+"/v1")
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(models), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runtimeDir := t.TempDir()
	shimtest.RegisterRuntime(t, runtimeDir)
	// Regression: a relative state path used to hand the launcher the same
	// relative cooldown location, which detached Pi resolved against each
	// Worker worktree instead of the daemon directory, so Worker B never saw
	// Worker A's evidence. The daemon must resolve one absolute location
	// shared by its own reader and every shim-side writer.
	t.Chdir(t.TempDir())
	const state = "state"
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(state, "pi-cooldown.json")
	turns := NewPiTurns(2)
	turns.cooldown = newPiCooldown(shared)
	if resolved := turns.cooldown.path(); !filepath.IsAbs(resolved) {
		t.Fatalf("cooldown path %q is not daemon-absolute", resolved)
	}
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	ds := NewDetachedSessions(cli, runtimeDir, binary)
	newSession := ds.New
	ds.New = func(id ShimIdentity) DetachableSession {
		if id.Role == "lead" {
			return newMockDetached()
		}
		return newSession(id)
	}
	c, db, task := startPiFallbackController(t, cli, ds)
	spawn := func(label string) store.Actor {
		spawnCtx, stopSpawn := context.WithTimeout(t.Context(), 5*time.Second)
		status, err := c.Spawn(spawnCtx, WorkerSpec{Label: label, Prompt: "Use the model fixture."})
		stopSpawn()
		if err != nil || status.State != store.ActorRunning {
			t.Fatalf("spawned %+v: %v", status, err)
		}
		actor, err := db.Actor(t.Context(), task.ID, status.WorkerID)
		if err != nil {
			t.Fatal(err)
		}
		return actor
	}

	// Worker A: tool effect runs once, the follow-up request hits a definite
	// 1302 limit, and the backup completes the turn successfully.
	a := spawn("fallback-a")
	awaitWorkerState(t, db, task, a.ID, store.ActorIdle)
	if got, err := os.ReadFile(filepath.Join(a.WorktreePath, "tool-count")); err != nil || string(got) != "once\n" {
		t.Fatalf("tool effect = %q, %v", got, err)
	}
	if summary := leadWorkerFinished(t, db, task); !strings.Contains(summary, "fixture success") {
		t.Fatalf("Lead mailbox worker_finished summary = %q", summary)
	}
	if got := int(zaiRequests.Load()); got != 2 {
		t.Fatalf("primary requests = %d, want tool loop plus one armed attempt", got)
	}
	data, err := os.ReadFile(shared)
	if err != nil || !strings.Contains(string(data), "zai-coding-cn/glm-5.3-flash") {
		t.Fatalf("cooldown file = %s, %v", data, err)
	}

	// Worker B in the same daemon skips the cooled primary before any
	// inference and completes on the backup.
	before := int(zaiRequests.Load())
	b := spawn("fallback-b")
	awaitWorkerState(t, db, task, b.ID, store.ActorIdle)
	if summary := leadWorkerFinished(t, db, task); !strings.Contains(summary, "fixture success") {
		t.Fatalf("Worker B Lead summary = %q", summary)
	}
	if got := int(zaiRequests.Load()); got != before {
		t.Fatalf("cooled primary consulted for Worker B: zai=%d", got)
	}

	// After the shared cooldown expires, Worker C prefers the recovered
	// primary.
	expired := fmt.Sprintf(`{"entries":{"zai-coding-cn/glm-5.3-flash":{"until":%d,"cause":"expired"}}}`, time.Now().Add(-time.Second).UnixMilli())
	if err := os.WriteFile(shared, []byte(expired), 0600); err != nil {
		t.Fatal(err)
	}
	cBefore := int(zaiRequests.Load())
	dBefore := int(deepseekRequests.Load())
	cc := spawn("fallback-c")
	awaitWorkerState(t, db, task, cc.ID, store.ActorIdle)
	if summary := leadWorkerFinished(t, db, task); !strings.Contains(summary, "primary recovered") {
		t.Fatalf("Worker C Lead summary = %q; zai=%d->%d deepseek=%d->%d",
			summary, cBefore, zaiRequests.Load(), dBefore, deepseekRequests.Load())
	}
	if got := int(zaiRequests.Load()); got != cBefore+1 || int(deepseekRequests.Load()) != dBefore {
		t.Fatalf("expired cooldown routing zai=%d->%d deepseek=%d->%d", cBefore, zaiRequests.Load(), dBefore, deepseekRequests.Load())
	}
}

// TestWorkerPiFallbackTurnTimeoutStopsAndFreesSlot drives the controller's
// own event loop against a real Pi Worker whose loopback provider hangs in
// flight: the pre-start total turn deadline expires inside the controller's
// serial loop, which aborts the turn exactly once, delivers exactly one
// terminal stalled result to the Lead, makes no further inference, and lets
// a fresh Worker reuse the same PiTurns slot. The test never touches
// controller-owned state from its own goroutine.
func TestWorkerPiFallbackTurnTimeoutStopsAndFreesSlot(t *testing.T) {
	if os.Getenv("CLICKVIBE_TEST_PI_RUNTIME") == "" {
		t.Skip("set CLICKVIBE_TEST_PI_RUNTIME=1 with the supported Pi package on PATH")
	}
	if _, err := exec.LookPath("pi"); err != nil {
		t.Skip("no pi executable on PATH")
	}
	t.Setenv("PI_OFFLINE", "1")
	t.Setenv("ZAI_CODING_CN_API_KEY", "fixture-key")
	t.Setenv("DEEPSEEK_API_KEY", "fixture-key")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	release := make(chan struct{})
	var zaiRequests, deepseekRequests atomic.Int32
	zai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if zaiRequests.Add(1) == 1 {
			// Hold the first inference in flight until the deadline aborts it.
			<-release
		}
		writePiFixtureStream(w, `{"content":"primary recovered"}`, "stop")
	}))
	defer zai.Close()
	deepseek := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		deepseekRequests.Add(1)
		writePiFixtureStream(w, `{"content":"fixture success"}`, "stop")
	}))
	defer deepseek.Close()
	agentDir := t.TempDir()
	models := fmt.Sprintf(`{"providers":{"zai-coding-cn":{"baseUrl":%q,"apiKey":"fixture-key"},"deepseek":{"baseUrl":%q}}}`,
		zai.URL+"/v1", deepseek.URL+"/v1")
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), []byte(models), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runtimeDir := t.TempDir()
	shimtest.RegisterRuntime(t, runtimeDir)
	shared := filepath.Join(t.TempDir(), "pi-cooldown.json")
	// A single PiTurns slot proves the fresh Worker reuses the timed-out
	// Worker's slot rather than a second one.
	turns := NewPiTurns(1)
	turns.cooldown = newPiCooldown(shared)
	cli := CLI{PiTurns: turns, PiInferenceRetry: true}
	ds := NewDetachedSessions(cli, runtimeDir, binary)
	newSession := ds.New
	ds.New = func(id ShimIdentity) DetachableSession {
		if id.Role == "lead" {
			return newMockDetached()
		}
		return newSession(id)
	}
	// A short turn deadline is fixed before Run starts and stays immutable
	// while the controller's serial loop owns it; it must stay longer than
	// real Pi startup plus the first provider call.
	const turnTimeout = 8 * time.Second
	c, db, task := startPiFallbackController(t, cli, ds, func(c *TaskController) {
		c.workerTurnLimit = turnTimeout
	})

	spawnCtx, stopSpawn := context.WithTimeout(t.Context(), 5*time.Second)
	status, err := c.Spawn(spawnCtx, WorkerSpec{Label: "timeout", Prompt: "Use the model fixture."})
	stopSpawn()
	if err != nil || status.State != store.ActorRunning {
		t.Fatalf("spawned %+v: %v", status, err)
	}
	// Wait only on the test-owned provider counter: the in-flight request
	// proves the turn started and the deadline is armed on the controller's
	// own loop, which fires it without any direct state access from here.
	deadline := time.Now().Add(40 * time.Second)
	for int(zaiRequests.Load()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("provider never saw the in-flight inference")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The controller's event loop expires the total turn deadline on its
	// own: the held inference keeps the turn running past turnTimeout while
	// the Lead stays well inside its idle reclaim window.
	awaitWorkerState(t, db, task, status.WorkerID, store.ActorFailed)

	// Exactly one terminal stalled result reached the Lead, and no provider
	// saw an additional attempt after the timeout.
	var stalled int
	messages, err := db.ListActorMessages(t.Context(), task.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if message.ToActorID == store.LeadActorID(task.ID) && message.Kind == "worker_stalled" {
			stalled++
		}
	}
	if stalled != 1 {
		t.Fatalf("Lead stalled results = %d, want exactly one", stalled)
	}
	if got := int(zaiRequests.Load()); got != 1 || int(deepseekRequests.Load()) != 0 {
		t.Fatalf("attempts after timeout zai=%d deepseek=%d", got, deepseekRequests.Load())
	}

	// Release the provider and prove the slot was freed: a fresh Worker
	// completes through the same single PiTurns slot.
	close(release)
	spawnCtx2, stopSpawn2 := context.WithTimeout(t.Context(), 30*time.Second)
	nextStatus, err := c.Spawn(spawnCtx2, WorkerSpec{Label: "timeout-next", Prompt: "Use the model fixture."})
	stopSpawn2()
	if err != nil || nextStatus.State != store.ActorRunning {
		t.Fatalf("fresh spawn %+v: %v", nextStatus, err)
	}
	awaitWorkerState(t, db, task, nextStatus.WorkerID, store.ActorIdle)
	if summary := leadWorkerFinished(t, db, task); !strings.Contains(summary, "primary recovered") {
		t.Fatalf("fresh Worker Lead summary = %q", summary)
	}
}

// TestLeadWakeRecoveryFollowsObservedRootFailure pins the one shared Lead
// handoff composition at actual dispatch, across starts and steers: the whole
// delivered wake — mailbox events, result guidance, retained-artifact advisory
// and verification advisory — follows a single recovery decision taken from
// the typed root failures the applicable discovery and resolution sub-reads
// observed, including one first encountered while resolving a legacy event's
// bound record. Machine-readable evidence and binding stay separate from the
// recovery prose, and every forbidden-action assertion runs against the
// complete daemon-authored message, not a helper substring.
func TestLeadWakeRecoveryFollowsObservedRootFailure(t *testing.T) {
	// Actions that can never succeed while the classified root failure
	// stands; a root-unavailable wake must not reintroduce any of them in
	// any section of the complete message.
	rootForbiddenActions := []string{
		"cv-worker logs", "cv-worker artifact", "Rerun anything stale",
		"rerun the execution", "fresh Worker turn",
	}
	rootRequiredGuidance := []string{
		"cannot open the log root: not a directory",
		"Restore the log root along its configuration or access path",
		"keep the evidence missing",
	}

	// rootWakeFixture builds one task with a real Git workspace, a log root
	// and a matching Issue snapshot, and consumes the seeded Lead turn.
	rootWakeFixture := func(t *testing.T, logRoot string) (*controllerHarness, *mockSession, string, string) {
		t.Helper()
		root := t.TempDir()
		wsDir := filepath.Join(root, "ws")
		gitT(t, root, "init", "-q", "-b", "dev", wsDir)
		if err := os.WriteFile(filepath.Join(wsDir, "one"), []byte("one"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitT(t, wsDir, "add", "-A")
		gitT(t, wsDir, "commit", "-qm", "fixture")
		digest := issueReviewDigest("Fix it.\n\n## Verification\n\n- Manual: unit | make unit\n")
		h := newControllerHarness(t, time.Minute, func(h *controllerHarness) {
			h.c.config.Workspace = Workspace{Dir: wsDir}
			h.c.config.LogRoot = logRoot
			h.c.config.VerificationIssueDigest = digest
		})
		lead := nextValue(t, h.ctx, h.lead)
		nextValue(t, h.ctx, lead.initial)
		return h, lead, wsDir, digest
	}

	// seedBoundPass retains one managed artifact and records a pass bound to
	// it, like a Worker whose evidence must stay readable after its turn.
	seedBoundPass := func(t *testing.T, h *controllerHarness, wsDir, digest, logRoot, workerID string, turnID int64, name string) string {
		t.Helper()
		ref := retainFixtureArtifact(t, t.Context(), logRoot, h.task, workerID, turnID, name, "unit output\n")
		ev := verification.Evidence{Source: verification.SourceWorker, Identifier: "unit", Command: "make unit",
			Result: verification.ResultPass, Scopes: []string{"one"}, ArtifactIndex: ref}
		var err error
		if ev.Binding, err = verification.Capture(t.Context(), wsDir, digest, ev.Scopes); err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.db.AddVerification(h.ctx, h.task.ID, workerID+":req-pass", ev); err != nil {
			t.Fatal(err)
		}
		return ref
	}

	// seedLegacyRecord records one unbound legacy-index pass of the same
	// Worker: opaque metadata that must never gain a run label.
	seedLegacyRecord := func(t *testing.T, h *controllerHarness, wsDir, digest, workerID string) int64 {
		t.Helper()
		ev := verification.Evidence{Source: verification.SourceWorker, Identifier: "docs", Command: "make docs",
			Result: verification.ResultPass, Scopes: []string{"one"}, ArtifactIndex: "build-log.txt"}
		var err error
		if ev.Binding, err = verification.Capture(t.Context(), wsDir, digest, ev.Scopes); err != nil {
			t.Fatal(err)
		}
		added, _, err := h.db.AddVerification(h.ctx, h.task.ID, workerID+":req-legacy", ev)
		if err != nil {
			t.Fatal(err)
		}
		return added.ID
	}

	// enqueueLegacyResult queues one historical Worker result event without
	// a run_id, like mail persisted by an older daemon.
	enqueueLegacyResult := func(t *testing.T, h *controllerHarness, workerID string) {
		t.Helper()
		if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
			_, err := tx.EnqueueActorMessage(store.ActorMessage{
				TaskID: h.task.ID, ToActorID: store.LeadActorID(h.task.ID), FromActorID: workerID,
				Kind: "worker_stalled", Payload: []byte(`{"worker_id":"` + workerID + `"}`),
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	// blockRoot replaces the log root with a regular file and returns its
	// idempotent restore, also wired as cleanup.
	blockRoot := func(t *testing.T, logRoot string) func() {
		t.Helper()
		if err := os.Rename(logRoot, logRoot+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(logRoot, []byte("file"), 0o600); err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		restore := func() {
			once.Do(func() {
				if err := os.Remove(logRoot); err != nil {
					t.Error(err)
				}
				if err := os.Rename(logRoot+".saved", logRoot); err != nil {
					t.Error(err)
				}
			})
		}
		t.Cleanup(restore)
		return restore
	}

	// mailboxEventsLine extracts the delivered mailbox events line so the
	// historical payload itself can be checked for a missing run locator.
	mailboxEventsLine := func(t *testing.T, prompt string) string {
		t.Helper()
		_, raw, found := strings.Cut(prompt, "Daemon mailbox events in delivery order:\n")
		if !found {
			t.Fatalf("wake lost the mailbox events section: %s", prompt)
		}
		line, _, _ := strings.Cut(raw, "\n")
		return line
	}

	// decodeMailboxEvents decodes one wake's mailbox events line and requires
	// exactly the expected event kinds in delivery order, so a missing or
	// extra event fails instead of leaving a kind check vacuous.
	decodeMailboxEvents := func(t *testing.T, prompt string, wantKinds ...string) []json.RawMessage {
		t.Helper()
		line := mailboxEventsLine(t, prompt)
		var events []struct {
			Kind    string          `json:"kind"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal([]byte(line), &events); err != nil {
			t.Fatalf("events decode: %v (%s)", err, line)
		}
		if len(events) != len(wantKinds) {
			t.Fatalf("mailbox carried %d events, want exactly %v: %s", len(events), wantKinds, line)
		}
		payloads := make([]json.RawMessage, 0, len(events))
		for i, event := range events {
			if event.Kind != wantKinds[i] {
				t.Fatalf("mailbox event %d is %q, want %q: %s", i, event.Kind, wantKinds[i], line)
			}
			payloads = append(payloads, event.Payload)
		}
		return payloads
	}

	// decodeAdvisoryRecords decodes one wake's verification advisory records
	// and requires at least one, so per-record checks cannot pass vacuously.
	decodeAdvisoryRecords := func(t *testing.T, prompt string) []workerVerificationObservation {
		t.Helper()
		_, raw, found := strings.Cut(prompt, "Lead Worker verification advisory (JSON data):\n")
		if !found {
			t.Fatalf("wake lost the verification advisory: %s", prompt)
		}
		line, _, _ := strings.Cut(raw, "\n")
		var advisory struct {
			Records []workerVerificationObservation `json:"records"`
		}
		if err := json.Unmarshal([]byte(line), &advisory); err != nil {
			t.Fatalf("advisory decode: %v (%s)", err, line)
		}
		if len(advisory.Records) == 0 {
			t.Fatalf("advisory carried no records: %s", line)
		}
		return advisory.Records
	}

	// finishDone completes the wake and asserts a clean done outcome.
	finishDone := func(t *testing.T, h *controllerHarness, lead *mockSession) {
		t.Helper()
		h.awaitLeadMailboxEmpty(t)
		lead.finish(t, `{"status":"done","summary":"integrated the guided result"}`)
		exit := nextValue(t, h.ctx, h.exit)
		if exit.err != nil || exit.outcome.Verdict.Status != "done" {
			t.Fatalf("completion: %+v", exit)
		}
	}

	t.Run("healthy root keeps executable recovery on a steer", func(t *testing.T) {
		logRoot := filepath.Join(t.TempDir(), "logs")
		h, lead, _, _ := rootWakeFixture(t, logRoot)
		worker, driver := h.startWorker(t, "guided", "guided.txt")
		turn := h.lastTurn(t, worker.WorkerID)
		retainFixtureArtifact(t, t.Context(), logRoot, h.task, worker.WorkerID, turn.ID, "evidence.log", "evidence")
		driver.finish(t, "guided result")
		prompt := nextValue(t, h.ctx, lead.steers)
		for _, want := range []string{
			"cv-worker logs WORKER_ID --run-id RUN_ID", "cv-worker artifact-get --ref REF",
			"cv-worker artifacts WORKER_ID --run-id RUN_ID", "Rerun anything stale",
			"Lead Worker retained artifacts (JSON data):", `"evidence.log"`, `"status":"ok"`,
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("healthy wake lost %q: %s", want, prompt)
			}
		}
		for _, banned := range []string{
			"Restore the log root along its configuration or access path",
			"log root is unreachable", "managed artifact discovery failed",
		} {
			if strings.Contains(prompt, banned) {
				t.Fatalf("healthy wake claims a root failure: %s", banned)
			}
		}
		finishDone(t, h, lead)
	})

	t.Run("ordinary missing entry stays recoverable on the reachable root", func(t *testing.T) {
		logRoot := filepath.Join(t.TempDir(), "logs")
		h, lead, _, _ := rootWakeFixture(t, logRoot)
		worker, driver := h.startWorker(t, "guided", "guided.txt")
		seedBoundPass(t, h, h.c.config.Workspace.Dir, h.c.config.VerificationIssueDigest, logRoot, worker.WorkerID, 5, "unit.log")
		managed := filepath.Join(logRoot, "test__actors", "issue-1", "artifacts", worker.WorkerID, "5", "unit.log")
		if err := os.Remove(managed); err != nil {
			t.Fatal(err)
		}
		driver.finish(t, "guided result")
		prompt := nextValue(t, h.ctx, lead.steers)
		for _, want := range []string{
			"cv-worker logs WORKER_ID --run-id RUN_ID", "cv-worker artifact-get --ref REF",
			"Rerun anything stale", `"artifact_status":"missing"`, "managed artifact entry is missing",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("ordinary-missing wake lost %q: %s", want, prompt)
			}
		}
		for _, banned := range []string{
			"Restore the log root along its configuration or access path",
			"log root is unreachable", "cannot open the log root",
		} {
			if strings.Contains(prompt, banned) {
				t.Fatalf("ordinary-missing wake claims a root failure: %s", banned)
			}
		}
		finishDone(t, h, lead)
	})

	t.Run("root failure with an exact run keeps only root recovery on a steer", func(t *testing.T) {
		logRoot := filepath.Join(t.TempDir(), "logs")
		h, lead, _, _ := rootWakeFixture(t, logRoot)
		worker, driver := h.startWorker(t, "guided", "guided.txt")
		turn := h.lastTurn(t, worker.WorkerID)
		retainFixtureArtifact(t, t.Context(), logRoot, h.task, worker.WorkerID, turn.ID, "evidence.log", "evidence")
		restore := blockRoot(t, logRoot)
		driver.finish(t, "guided result")
		prompt := nextValue(t, h.ctx, lead.steers)
		restore()
		for _, want := range append(rootRequiredGuidance,
			// The exact delivered run stays named metadata even though the
			// blocked root let no entry surface.
			`"worker_id":"`+worker.WorkerID+`","run_id":`+strconv.FormatInt(turn.ID, 10),
			`"managed artifact discovery failed: cannot open the log root: not a directory`) {
			if !strings.Contains(prompt, want) {
				t.Fatalf("root-failed wake lost %q: %s", want, prompt)
			}
		}
		for _, banned := range rootForbiddenActions {
			if strings.Contains(prompt, banned) {
				t.Fatalf("root-failed wake advises an unavailable action %q: %s", banned, prompt)
			}
		}
		finishDone(t, h, lead)
	})

	t.Run("root failure first observed on a legacy bound pass keeps only root recovery", func(t *testing.T) {
		logRoot := filepath.Join(t.TempDir(), "logs")
		h, lead, wsDir, digest := rootWakeFixture(t, logRoot)
		worker, driver := h.startWorker(t, "legacy", "legacy.txt")
		turn := h.lastTurn(t, worker.WorkerID)
		ref := seedBoundPass(t, h, wsDir, digest, logRoot, worker.WorkerID, 5, "unit.log")
		unboundID := seedLegacyRecord(t, h, wsDir, digest, worker.WorkerID)
		// The blocked root precedes the legacy mail, so the wake that first
		// observes the root failure cannot resolve anything against a healthy
		// root. The queued historical event is then the only pending input,
		// so it steers the still-running Lead on its own; the Worker's turn
		// is finished only after that wake was received, which orders the
		// legacy-only delivery and the delivered exact run deterministically
		// instead of assuming one racy batched dispatch.
		restore := blockRoot(t, logRoot)
		enqueueLegacyResult(t, h, worker.WorkerID)
		prompt := nextValue(t, h.ctx, lead.steers)
		for _, want := range append(rootRequiredGuidance, ref, `"artifact_status":"missing"`, `"run_id":5`, `"applicability":"matches_current_head"`) {
			if !strings.Contains(prompt, want) {
				t.Fatalf("legacy root-failed wake lost %q: %s", want, prompt)
			}
		}
		for _, banned := range rootForbiddenActions {
			if strings.Contains(prompt, banned) {
				t.Fatalf("legacy root-failed wake reintroduces %q: %s", banned, prompt)
			}
		}
		// The historical event itself carries no run locator, and the wake
		// invents none: the delivery holds exactly that one stalled event.
		for _, payload := range decodeMailboxEvents(t, prompt, "worker_stalled") {
			if strings.Contains(string(payload), "run_id") {
				t.Fatalf("historical event gained a run locator: %s", payload)
			}
		}
		// The root failure was observed by the wake's own record resolutions:
		// the bound pass keeps its authoritative run label and the missing
		// status, while the unbound legacy record stays opaque and unlabeled.
		var sawBound, sawUnbound bool
		for _, record := range decodeAdvisoryRecords(t, prompt) {
			if record.RecordID == unboundID {
				sawUnbound = true
				if record.RunID != 0 || record.ArtifactStatus != "" || record.Artifact != "build-log.txt" {
					t.Fatalf("unbound legacy record was relabeled or given status: %+v", record)
				}
			}
			if record.Artifact == ref {
				sawBound = true
				if record.RunID != 5 || record.ArtifactStatus != "missing" {
					t.Fatalf("bound pass lost its own label or status: %+v", record)
				}
			}
		}
		if !sawBound || !sawUnbound {
			t.Fatalf("legacy root-failed advisory lost records (bound seen %v, unbound seen %v)", sawBound, sawUnbound)
		}
		// The Worker's exact run then completes against the same blocked root
		// and is delivered alone: it names its own locator and its discovery
		// failure, and the whole wake still keeps only the root recovery.
		driver.finish(t, "legacy result")
		exact := nextValue(t, h.ctx, lead.steers)
		restore()
		for _, want := range append(rootRequiredGuidance,
			// The exact delivered run stays named metadata even though the
			// blocked root let no entry surface.
			`"worker_id":"`+worker.WorkerID+`","run_id":`+strconv.FormatInt(turn.ID, 10),
			`"managed artifact discovery failed: cannot open the log root: not a directory`) {
			if !strings.Contains(exact, want) {
				t.Fatalf("legacy root-failed exact-run wake lost %q: %s", want, exact)
			}
		}
		for _, banned := range rootForbiddenActions {
			if strings.Contains(exact, banned) {
				t.Fatalf("legacy root-failed exact-run wake reintroduces %q: %s", banned, exact)
			}
		}
		// The fresh completion keeps its exact run and the already delivered
		// historical event is not re-delivered alongside it.
		for _, payload := range decodeMailboxEvents(t, exact, "worker_finished") {
			var finished struct {
				WorkerID string `json:"worker_id"`
				RunID    int64  `json:"run_id"`
			}
			if err := json.Unmarshal(payload, &finished); err != nil {
				t.Fatalf("finished decode: %v (%s)", err, payload)
			}
			if finished.WorkerID != worker.WorkerID || finished.RunID != turn.ID {
				t.Fatalf("fresh completion lost its exact run: %s", payload)
			}
		}
		finishDone(t, h, lead)
	})

	t.Run("historical event without run_id keeps binding without attribution", func(t *testing.T) {
		logRoot := filepath.Join(t.TempDir(), "logs")
		h, lead, wsDir, digest := rootWakeFixture(t, logRoot)
		worker, driver := h.startWorker(t, "historical", "history.txt")
		ref := seedBoundPass(t, h, wsDir, digest, logRoot, worker.WorkerID, 5, "unit.log")
		unboundID := seedLegacyRecord(t, h, wsDir, digest, worker.WorkerID)
		// The seeded Lead turn settles before the legacy mail exists, so the
		// queued event alone wakes an idle Lead instead of racing a steer of
		// the still-running seed turn.
		lead.finish(t, "waiting for the historical worker evidence")
		h.awaitActor(t, store.LeadActorID(h.task.ID), store.ActorIdle)
		enqueueLegacyResult(t, h, worker.WorkerID)
		prompt := nextValue(t, h.ctx, lead.initial)
		for _, want := range []string{
			// No event carried a run locator, so the wake directs exact reads
			// only at locators that exist: the managed reference stays
			// readable by its explicit reference.
			"cv-worker artifact-get --ref REF", ref, `"artifact_status":"ok"`,
			`"run_id":5`, `"applicability":"matches_current_head"`,
			"Rerun anything stale", "keep the evidence missing when a rerun is blocked",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("historical healthy wake lost %q: %s", want, prompt)
			}
		}
		for _, banned := range []string{
			"Restore the log root along its configuration or access path",
			"log root is unreachable", "Lead Worker retained artifacts",
			// No direction may require the locator the historical event lacks.
			"cv-worker logs", "--raw --offset", "Use the run_id and log_path",
		} {
			if strings.Contains(prompt, banned) {
				t.Fatalf("historical healthy wake claims or directs %q: %s", banned, prompt)
			}
		}
		// No event carried a run locator and the delivery holds exactly the
		// one stalled event, so the wake directs exact reads only at locators
		// that exist: the managed reference stays readable by its explicit
		// reference.
		for _, payload := range decodeMailboxEvents(t, prompt, "worker_stalled") {
			if strings.Contains(string(payload), "run_id") {
				t.Fatalf("historical event gained a run locator: %s", payload)
			}
		}
		var sawBound, sawUnbound bool
		for _, record := range decodeAdvisoryRecords(t, prompt) {
			if record.RecordID == unboundID {
				sawUnbound = true
				if record.RunID != 0 || record.ArtifactStatus != "" || record.Artifact != "build-log.txt" {
					t.Fatalf("unbound legacy record was relabeled or given status: %+v", record)
				}
			}
			if record.Artifact == ref {
				sawBound = true
				if record.RunID != 5 || record.ArtifactStatus != "ok" {
					t.Fatalf("bound pass lost its own label or status: %+v", record)
				}
			}
		}
		if !sawBound || !sawUnbound {
			t.Fatalf("historical healthy advisory lost records (bound seen %v, unbound seen %v)", sawBound, sawUnbound)
		}
		driver.finish(t, "historical result")
		recovered := nextValue(t, h.ctx, lead.steers)
		if !strings.Contains(recovered, "Rerun anything stale") ||
			strings.Contains(recovered, "log root is unreachable") {
			t.Fatalf("recovered wake kept the root-only guidance: %s", recovered)
		}
		finishDone(t, h, lead)
	})
}
