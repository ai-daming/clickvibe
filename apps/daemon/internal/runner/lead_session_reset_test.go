package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// leadResetHarness drives a claimed running task through real controller
// start/resume boundaries with a configurable Lead session-reset threshold,
// review report and prior Lead round, so rotation decisions are asserted
// against actual driver Start/Send calls and durable task/actor IDs.
type leadResetHarness struct {
	ctx          context.Context
	db           *store.Store
	task         store.Task
	repo         config.Repo
	root         string
	lead         chan *mockSession
	leadGated    chan *gatedLeadSession
	worker       chan *mockSession
	exit         chan controllerExit
	c            *TaskController
	workerIdle   time.Duration
	idleReclaim  time.Duration
	failLeadSend string
	gateLeadSend bool
	resumeLead   string
	detached     *DetachedSessions
	adopted      map[string]shim.Meta
}

// gatedLeadSession delays Send (and therefore the SessionTurnStarted event
// that triggers saveDriverIdentity) so a test can observe the durable state
// committed by beginTurn before the backend reports any identity.
type gatedLeadSession struct {
	*mockSession
	release chan struct{}
}

func (d *gatedLeadSession) Send(ctx context.Context, prompt string, mode SendMode) error {
	select {
	case <-d.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return d.mockSession.Send(ctx, prompt, mode)
}

// failedLaunchSession models a driver whose Start never established a
// session: it reports no identity, unlike the always-on mock SessionID.
type failedLaunchSession struct {
	*mockSession
}

func (d *failedLaunchSession) SessionID() string { return "" }

// resumedLeadSession models a driver that resumed the persisted session and
// reports that same identity, like real backends do.
type resumedLeadSession struct {
	*mockSession
	sessionID string
}

func (d *resumedLeadSession) SessionID() string { return d.sessionID }

func newLeadResetHarness(t *testing.T, reviewReport string, resetTokens int) *leadResetHarness {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	db, task, repo, root := newDetachedStore(t)
	repo.LeadSessionResetTokens = resetTokens
	if reviewReport != "" {
		updated, err := db.UpdateTask(ctx, task.ID, task.State, func(current *store.Task) error {
			current.ReviewReport = reviewReport
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		task = updated
	}
	return &leadResetHarness{
		ctx: ctx, db: db, task: task, repo: repo, root: root,
		lead: make(chan *mockSession, 8), leadGated: make(chan *gatedLeadSession, 8),
		worker: make(chan *mockSession, 8), exit: make(chan controllerExit, 1),
	}
}

func (h *leadResetHarness) start(t *testing.T) {
	t.Helper()
	cfg := detachedConfig(h.db, h.task, h.repo, h.root, func(error) {})
	cfg.Task, cfg.Repo = h.task, h.repo
	cfg.Detached, cfg.Adopted = h.detached, h.adopted
	cfg.NewDriver = func(role config.Role) (SessionDriver, error) {
		d := newMockSession()
		if role.Backend != h.repo.Roles.Lead.Backend {
			h.worker <- d
			return d, nil
		}
		if h.failLeadSend != "" {
			d.startErr = errors.New(h.failLeadSend)
			h.lead <- d
			return &failedLaunchSession{mockSession: d}, nil
		}
		if h.gateLeadSend {
			g := &gatedLeadSession{mockSession: d, release: make(chan struct{})}
			h.leadGated <- g
			return g, nil
		}
		if h.resumeLead != "" {
			h.lead <- d
			return &resumedLeadSession{mockSession: d, sessionID: h.resumeLead}, nil
		}
		h.lead <- d
		return d, nil
	}
	h.c = NewTaskController(cfg)
	h.c.workerIdleLimit = h.workerIdle
	h.c.idleReclaimLimit = h.idleReclaim
	go func() { result, err := h.c.Run(h.ctx); h.exit <- controllerExit{result, err} }()
}

// startSeededTurn creates the Lead actor (when absent) bound to sessionID
// and opens its next turn with a prepared raw log, leaving it running.
func (h *leadResetHarness) startSeededTurn(t *testing.T, sessionID, prompt string) store.ActorTurn {
	t.Helper()
	leadID := store.LeadActorID(h.task.ID)
	var turn store.ActorTurn
	err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		actor, err := tx.Actor(h.task.ID, leadID)
		if errors.Is(err, store.ErrNotFound) {
			actor = newLeadActor(h.task.ID, h.repo, filepath.Join(h.root, "lead-sessions"), Workspace{Dir: h.root, BaseSHA: "lead-base"})
			actor.SessionID = sessionID
			if err := tx.CreateActor(&actor); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		turn = store.ActorTurn{TaskID: h.task.ID, ActorID: leadID, TriggerKind: "initial"}
		return tx.StartActorTurn(&turn, func(at *store.ActorTurn) error {
			log, err := runlog.PrepareActorLog(filepath.Join(h.root, "logs"), h.task, actor, at, prompt)
			if err != nil {
				return err
			}
			return log.Close()
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if turn.LogPath == "" {
		t.Fatal("seeded lead turn has no raw log path")
	}
	return turn
}

// seedPriorLeadRound persists the durable state a completed previous control
// round leaves behind: a Lead actor bound to sessionID, one successful done
// turn whose raw log carries the given lines, and the mirrored
// tasks.lead_session_id.
func (h *leadResetHarness) seedPriorLeadRound(t *testing.T, sessionID string, lines ...string) store.ActorTurn {
	t.Helper()
	turn := h.startSeededTurn(t, sessionID, "prior round")
	if len(lines) > 0 {
		if err := os.WriteFile(turn.LogPath, []byte(strings.Join(lines, "")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		turn.Status, turn.Summary = store.TurnDone, "prior round shipped"
		done, err := tx.Actor(h.task.ID, store.LeadActorID(h.task.ID))
		if err != nil {
			return err
		}
		done.State, done.LastAction = store.ActorIdle, leadDone
		if err := tx.FinishActorTurn(&turn, done); err != nil {
			return err
		}
		task, err := tx.Task(h.task.ID)
		if err != nil {
			return err
		}
		task.LeadSessionID = sessionID
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		h.task = task
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if h.task.LeadSessionID != sessionID {
		t.Fatalf("prior round seeding left tasks.lead_session_id %q", h.task.LeadSessionID)
	}
	return turn
}

// appendFailedLeadTurn records a newest Lead turn that failed without
// carrying usable usage evidence, so the reset decision must fall back to
// the last completed successful turn.
func (h *leadResetHarness) appendFailedLeadTurn(t *testing.T, lines ...string) store.ActorTurn {
	t.Helper()
	turn := h.startSeededTurn(t, "", "failed retry")
	if len(lines) > 0 {
		if err := os.WriteFile(turn.LogPath, []byte(strings.Join(lines, "")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		turn.Status, turn.Summary, turn.LastAction = store.TurnFailed, "boom", "lead_failed"
		failed, err := tx.Actor(h.task.ID, store.LeadActorID(h.task.ID))
		if err != nil {
			return err
		}
		failed.State, failed.LastAction = store.ActorFailed, "lead_failed"
		return tx.FinishActorTurn(&turn, failed)
	})
	if err != nil {
		t.Fatal(err)
	}
	return turn
}

func (h *leadResetHarness) actor(t *testing.T) store.Actor {
	t.Helper()
	actor, err := h.db.Actor(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil {
		t.Fatal(err)
	}
	return actor
}

func (h *leadResetHarness) leadTurns(t *testing.T) []store.ActorTurn {
	t.Helper()
	turns, err := h.db.ActorTurns(h.ctx, h.task.ID, store.LeadActorID(h.task.ID))
	if err != nil {
		t.Fatal(err)
	}
	return turns
}

func (h *leadResetHarness) awaitActorSession(t *testing.T, want string) store.Actor {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		actor := h.actor(t)
		if actor.SessionID == want {
			return actor
		}
		if time.Now().After(deadline) {
			t.Fatalf("lead actor session = %q, want %q", actor.SessionID, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (h *leadResetHarness) awaitTaskLeadSession(t *testing.T, want string) store.Task {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		task, err := h.db.Task(h.ctx, h.task.ID)
		if err == nil && task.LeadSessionID == want {
			return task
		}
		if time.Now().After(deadline) {
			t.Fatalf("tasks.lead_session_id = %q (err %v), want %q", task.LeadSessionID, err, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (h *leadResetHarness) awaitActorState(t *testing.T, id, state string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		actor, err := h.db.Actor(h.ctx, h.task.ID, id)
		if err == nil && actor.State == state {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("actor %s = %s (err %v), want %s", id, actor.State, err, state)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (h *leadResetHarness) reply(t *testing.T, text string) {
	t.Helper()
	data, _ := json.Marshal(map[string]string{"text": text})
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(h.ctx, tx, h.task.ID, "reply", hitl.ChannelControlAPI, data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// assertNoStart fails when the driver records another Start call.
func assertNoStart(t *testing.T, d *mockSession, what string) {
	t.Helper()
	select {
	case cfg := <-d.starts:
		t.Fatalf("%s started another session: %+v", what, cfg)
	case <-time.After(25 * time.Millisecond):
	}
}

// attachedAttach carries the SessionConfig and anchor captured by a mock
// Attach callback on the controller goroutine to the test goroutine.
type attachedAttach struct {
	cfg    SessionConfig
	anchor string
}

// codexUsageLine mimics the verbatim thread/tokenUsage/updated frame the
// Codex driver archives: cumulative totals stay separate from the last call.
func codexUsageLine(totalIn, lastIn int) string {
	return fmt.Sprintf(`{"ts":"2024-01-01T00:00:00Z","type":"turn","detail":{"method":"thread/tokenUsage/updated","params":{"threadId":"thread-1","turnId":"turn-1","tokenUsage":{"total":{"inputTokens":%d,"outputTokens":900},"last":{"inputTokens":%d,"outputTokens":80}}}},"tokens_in":%d,"tokens_out":900}`+"\n", totalIn, lastIn, totalIn)
}

func leadNoiseLine(t *testing.T, text string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"ts": "2024-01-01T00:00:01Z", "type": "message", "detail": map[string]string{"text": text},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

func TestLeadDesignResetRotatesSessionEvenWithTokenGuardDisabled(t *testing.T) {
	h := newLeadResetHarness(t, designResetReport, 0) // explicit 0 disables token rotation
	h.gateLeadSend = true
	h.seedPriorLeadRound(t, "lead-old-session", codexUsageLine(5000, 42))
	h.start(t)

	gated := nextValue(t, h.ctx, h.leadGated)
	cfg := nextValue(t, h.ctx, gated.starts)
	if cfg.SessionID != "" || cfg.Resume {
		t.Fatalf("design reset round must start a fresh session, got SessionID %q Resume %v", cfg.SessionID, cfg.Resume)
	}
	// The old identity was cleared atomically with the new turn row, before
	// the driver started and before the backend reported any identity; the
	// completed prior turn keeps its history.
	if actor := h.actor(t); actor.SessionID != "" {
		t.Fatalf("lead actor session after reset begin: %q", actor.SessionID)
	}
	if task := h.awaitTaskLeadSession(t, ""); task.LeadSessionID != "" {
		t.Fatalf("tasks.lead_session_id after reset begin: %q", task.LeadSessionID)
	}
	turns := h.leadTurns(t)
	if len(turns) != 2 || turns[0].Status != store.TurnDone || turns[1].Status != store.TurnRunning || turns[1].TriggerKind != "initial" {
		t.Fatalf("unexpected turn history: %+v", turns)
	}

	close(gated.release)
	nextValue(t, h.ctx, gated.initial)
	// The new backend identity flows through the existing saveDriverIdentity.
	h.awaitActorSession(t, "mock-thread")
	h.awaitTaskLeadSession(t, "mock-thread")

	gated.finish(t, doneVerdict())
	out := nextValue(t, h.ctx, h.exit)
	if out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit after design reset: %+v", out)
	}
	if actor := h.actor(t); actor.SessionID != "mock-thread" {
		t.Fatalf("lead actor session after completion: %q", actor.SessionID)
	}
}

func TestLeadSessionResetAtExactTokenThreshold(t *testing.T) {
	h := newLeadResetHarness(t, normalReviewReport, config.DefaultLeadSessionResetTokens)
	h.gateLeadSend = true
	h.seedPriorLeadRound(t, "lead-old-session", codexUsageLine(300000, config.DefaultLeadSessionResetTokens))
	h.start(t)

	gated := nextValue(t, h.ctx, h.leadGated)
	cfg := nextValue(t, h.ctx, gated.starts)
	if cfg.SessionID != "" || cfg.Resume {
		t.Fatalf("exact-threshold round must start a fresh session, got SessionID %q Resume %v", cfg.SessionID, cfg.Resume)
	}
	if actor := h.actor(t); actor.SessionID != "" {
		t.Fatalf("lead actor session after threshold reset begin: %q", actor.SessionID)
	}
	close(gated.release)
	nextValue(t, h.ctx, gated.initial)
	h.awaitTaskLeadSession(t, "mock-thread")
	gated.finish(t, doneVerdict())
	if out := nextValue(t, h.ctx, h.exit); out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit: %+v", out)
	}
}

func TestLeadSessionResetRetainsReplacementAfterFailedFirstTurn(t *testing.T) {
	const (
		retiredSession     = "lead-old-session"
		replacementSession = "mock-thread"
	)
	h := newLeadResetHarness(t, normalReviewReport, config.DefaultLeadSessionResetTokens)
	h.gateLeadSend = true
	done := h.seedPriorLeadRound(t, retiredSession, codexUsageLine(500000, 420000))
	if done.SessionID != retiredSession {
		t.Fatalf("finished turn readback has session %q, want %q", done.SessionID, retiredSession)
	}
	h.start(t)

	replacement := nextValue(t, h.ctx, h.leadGated)
	if cfg := nextValue(t, h.ctx, replacement.starts); cfg.Resume || cfg.SessionID != "" {
		t.Fatalf("high usage must start a fresh session, got %+v", cfg)
	}
	close(replacement.release)
	nextValue(t, h.ctx, replacement.initial)
	h.awaitActorSession(t, replacementSession)
	h.awaitTaskLeadSession(t, replacementSession)

	firstTurnErr := errors.New("replacement session first turn failed")
	replacement.events <- SessionEvent{Kind: SessionTurnFinished, Err: firstTurnErr}
	out := nextValue(t, h.ctx, h.exit)
	if !errors.Is(out.err, firstTurnErr) {
		t.Fatalf("controller exit error = %v, want %v", out.err, firstTurnErr)
	}
	h.task = h.awaitTaskLeadSession(t, replacementSession)
	turns := h.leadTurns(t)
	if len(turns) != 2 ||
		turns[0].Status != store.TurnDone || turns[0].SessionID != retiredSession ||
		turns[1].Status != store.TurnFailed || turns[1].SessionID != replacementSession {
		t.Fatalf("expected a successful retired turn and a failed replacement turn, got %+v", turns)
	}

	engine := &Engine{Store: h.db}
	if err := engine.fail(h.ctx, h.task, out.err); err != nil {
		t.Fatal(err)
	}
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		_, err := hitl.Apply(h.ctx, tx, h.task.ID, "resume", hitl.ChannelControlAPI, json.RawMessage("{}"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := h.db.Claim(h.ctx, 1, []string{h.repo.Repo})
	if err != nil || !ok || claimed.State != store.Running || claimed.LeadSessionID != replacementSession {
		t.Fatalf("claim after resume = (%+v, %v, %v), want running task with replacement session", claimed, ok, err)
	}
	h.task = claimed
	h.gateLeadSend = false
	h.resumeLead = replacementSession
	h.start(t)

	retry := nextValue(t, h.ctx, h.lead)
	cfg := nextValue(t, h.ctx, retry.starts)
	nextValue(t, h.ctx, retry.initial)
	retry.finish(t, doneVerdict())
	if out := nextValue(t, h.ctx, h.exit); out.err != nil {
		t.Fatal(out.err)
	}
	if !cfg.Resume || cfg.SessionID != replacementSession {
		t.Fatalf("retry used Resume=%v SessionID=%q, want Resume=true SessionID=%q", cfg.Resume, cfg.SessionID, replacementSession)
	}
}

func TestLeadSessionResetDisabledKeepsHighUsageSession(t *testing.T) {
	h := newLeadResetHarness(t, normalReviewReport, 0)
	h.resumeLead = "lead-old-session"
	h.seedPriorLeadRound(t, h.resumeLead, codexUsageLine(500000, 420000))
	h.start(t)

	driver := nextValue(t, h.ctx, h.lead)
	cfg := nextValue(t, h.ctx, driver.starts)
	nextValue(t, h.ctx, driver.initial)
	driver.finish(t, doneVerdict())
	if out := nextValue(t, h.ctx, h.exit); out.err != nil {
		t.Fatal(out.err)
	}
	if !cfg.Resume || cfg.SessionID != h.resumeLead {
		t.Fatalf("disabled reset used Resume=%v SessionID=%q, want Resume=true SessionID=%q", cfg.Resume, cfg.SessionID, h.resumeLead)
	}
}

func TestLeadSessionReusedBelowThresholdDespiteLargeCumulativeUsage(t *testing.T) {
	h := newLeadResetHarness(t, normalReviewReport, config.DefaultLeadSessionResetTokens)
	// The resumed driver reports the identity it resumed, like real backends.
	h.resumeLead = "lead-old-session"
	h.seedPriorLeadRound(t, "lead-old-session",
		codexUsageLine(1500000, config.DefaultLeadSessionResetTokens-1))
	h.start(t)

	driver := nextValue(t, h.ctx, h.lead)
	cfg := nextValue(t, h.ctx, driver.starts)
	if cfg.SessionID != "lead-old-session" || !cfg.Resume {
		t.Fatalf("below-threshold round must resume the existing session, got SessionID %q Resume %v", cfg.SessionID, cfg.Resume)
	}
	if actor := h.actor(t); actor.SessionID != "lead-old-session" {
		t.Fatalf("lead actor session disturbed below threshold: %q", actor.SessionID)
	}
	if task := h.awaitTaskLeadSession(t, "lead-old-session"); task.LeadSessionID != "lead-old-session" {
		t.Fatalf("tasks.lead_session_id disturbed below threshold: %q", task.LeadSessionID)
	}
	nextValue(t, h.ctx, driver.initial)
	driver.finish(t, doneVerdict())
	if out := nextValue(t, h.ctx, h.exit); out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit: %+v", out)
	}
	if actor := h.actor(t); actor.SessionID != "lead-old-session" {
		t.Fatalf("lead actor session after reuse: %q", actor.SessionID)
	}
}

func TestLeadSessionResetNeedsTrustworthyEvidence(t *testing.T) {
	t.Run("missing turn session ID reuses", func(t *testing.T) {
		h := newLeadResetHarness(t, normalReviewReport, config.DefaultLeadSessionResetTokens)
		h.resumeLead = "lead-old-session"
		done := h.seedPriorLeadRound(t, h.resumeLead, codexUsageLine(500000, 420000))
		if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
			_, err := tx.Exec("UPDATE actor_turns SET session_id='' WHERE id=?", done.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		h.start(t)
		driver := nextValue(t, h.ctx, h.lead)
		if cfg := nextValue(t, h.ctx, driver.starts); cfg.SessionID != h.resumeLead || !cfg.Resume {
			t.Fatalf("missing turn session ID must reuse, got %+v", cfg)
		}
		nextValue(t, h.ctx, driver.initial)
		driver.finish(t, doneVerdict())
		if out := nextValue(t, h.ctx, h.exit); out.err != nil {
			t.Fatalf("controller exit: %+v", out)
		}
	})
	t.Run("malformed review and frameless log reuse", func(t *testing.T) {
		h := newLeadResetHarness(t, "prose only, no verdict", config.DefaultLeadSessionResetTokens)
		h.seedPriorLeadRound(t, "lead-old-session", leadNoiseLine(t, "no usage frames here"))
		h.start(t)
		driver := nextValue(t, h.ctx, h.lead)
		if cfg := nextValue(t, h.ctx, driver.starts); cfg.SessionID != "lead-old-session" || !cfg.Resume {
			t.Fatalf("unparsable review and missing metric must reuse, got %+v", cfg)
		}
		nextValue(t, h.ctx, driver.initial)
		driver.finish(t, doneVerdict())
		if out := nextValue(t, h.ctx, h.exit); out.err != nil {
			t.Fatalf("controller exit: %+v", out)
		}
	})
	t.Run("blank review and corrupt log reuse", func(t *testing.T) {
		h := newLeadResetHarness(t, "", config.DefaultLeadSessionResetTokens)
		h.seedPriorLeadRound(t, "lead-old-session", "{corrupt\n")
		h.start(t)
		driver := nextValue(t, h.ctx, h.lead)
		if cfg := nextValue(t, h.ctx, driver.starts); cfg.SessionID != "lead-old-session" || !cfg.Resume {
			t.Fatalf("blank review and corrupt log must reuse, got %+v", cfg)
		}
		nextValue(t, h.ctx, driver.initial)
		driver.finish(t, doneVerdict())
		if out := nextValue(t, h.ctx, h.exit); out.err != nil {
			t.Fatalf("controller exit: %+v", out)
		}
	})
	t.Run("bad review with good token evidence still rotates", func(t *testing.T) {
		h := newLeadResetHarness(t, "prose only, no verdict", config.DefaultLeadSessionResetTokens)
		h.seedPriorLeadRound(t, "lead-old-session", codexUsageLine(900000, 420000))
		h.start(t)
		driver := nextValue(t, h.ctx, h.lead)
		if cfg := nextValue(t, h.ctx, driver.starts); cfg.SessionID != "" || cfg.Resume {
			t.Fatalf("good token evidence must rotate despite an unparsable review, got %+v", cfg)
		}
		nextValue(t, h.ctx, driver.initial)
		driver.finish(t, doneVerdict())
		if out := nextValue(t, h.ctx, h.exit); out.err != nil {
			t.Fatalf("controller exit: %+v", out)
		}
	})
}

func TestLeadSessionResetUsesLastSuccessfulTurn(t *testing.T) {
	h := newLeadResetHarness(t, "", config.DefaultLeadSessionResetTokens)
	h.seedPriorLeadRound(t, "lead-old-session", codexUsageLine(800000, 500000))
	// The newest turn failed without usable usage evidence; the last
	// completed successful turn remains the context evidence source.
	h.appendFailedLeadTurn(t, leadNoiseLine(t, "failed without usage frames"))
	h.start(t)

	driver := nextValue(t, h.ctx, h.lead)
	cfg := nextValue(t, h.ctx, driver.starts)
	if cfg.SessionID != "" || cfg.Resume {
		t.Fatalf("failed newest turn must not mask the last successful turn, got SessionID %q Resume %v", cfg.SessionID, cfg.Resume)
	}
	turns := h.leadTurns(t)
	if len(turns) != 3 || turns[0].Status != store.TurnDone || turns[1].Status != store.TurnFailed || turns[2].Status != store.TurnRunning {
		t.Fatalf("unexpected turn history: %+v", turns)
	}
	nextValue(t, h.ctx, driver.initial)
	driver.finish(t, doneVerdict())
	if out := nextValue(t, h.ctx, h.exit); out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit: %+v", out)
	}
}

func TestLeadSeededRoundWithMailboxInputStillRotates(t *testing.T) {
	h := newLeadResetHarness(t, normalReviewReport, config.DefaultLeadSessionResetTokens)
	h.seedPriorLeadRound(t, "lead-old-session", codexUsageLine(300000, config.DefaultLeadSessionResetTokens))
	// A pending mailbox message coalesces into the seeded round; rotation is
	// keyed on the seed boundary, never on the mailbox trigger alone.
	if err := h.db.Change(h.ctx, func(tx *store.Tx) error {
		_, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: h.task.ID, ToActorID: store.LeadActorID(h.task.ID), Kind: "human_reply",
			Payload: []byte(`{"text":"prior direction"}`),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h.start(t)

	driver := nextValue(t, h.ctx, h.lead)
	cfg := nextValue(t, h.ctx, driver.starts)
	if cfg.SessionID != "" || cfg.Resume {
		t.Fatalf("seeded round with mailbox input must still rotate, got SessionID %q Resume %v", cfg.SessionID, cfg.Resume)
	}
	prompt := nextValue(t, h.ctx, driver.initial)
	if !strings.Contains(prompt, "Handle fixture issue") || !strings.Contains(prompt, "prior direction") {
		t.Fatalf("seeded round lost the full prompt or mailbox input: %s", prompt)
	}
	turns := h.leadTurns(t)
	if len(turns) != 2 || turns[1].TriggerKind != "human_input" {
		t.Fatalf("mailbox-coalesced seed should keep its trigger kind: %+v", turns)
	}
	driver.finish(t, doneVerdict())
	if out := nextValue(t, h.ctx, h.exit); out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit: %+v", out)
	}
}

func TestLeadDesignRoundContinuationsKeepSession(t *testing.T) {
	h := newLeadResetHarness(t, designResetReport, 0)
	h.seedPriorLeadRound(t, "lead-old-session", codexUsageLine(100, 5))
	h.start(t)

	driver := nextValue(t, h.ctx, h.lead)
	if cfg := nextValue(t, h.ctx, driver.starts); cfg.SessionID != "" || cfg.Resume {
		t.Fatalf("design reset seed must start fresh, got %+v", cfg)
	}
	nextValue(t, h.ctx, driver.initial)
	h.awaitTaskLeadSession(t, "mock-thread")

	status, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "reset", Prompt: "work", TargetFiles: []string{"a.go"}})
	if err != nil || status.State != store.ActorRunning {
		t.Fatalf("spawn inside design reset: %+v (%v)", status, err)
	}
	wd := nextValue(t, h.ctx, h.worker)
	nextValue(t, h.ctx, wd.initial)

	// The Lead parks; DESIGN_TRIPPED remains in the durable report, yet the
	// same-round worker wake must keep the new session.
	driver.finish(t, "plan stated, waiting")
	h.awaitActorState(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	if task, err := h.db.Task(h.ctx, h.task.ID); err != nil || task.ReviewReport != designResetReport {
		t.Fatalf("durable review report changed: %+v (%v)", task, err)
	}
	wd.finish(t, "reset worker committed")
	// The wake opens the next same-round turn on the SAME live driver via a
	// plain Send: no fresh Start, no rotation.
	wake := nextValue(t, h.ctx, driver.initial)
	if !strings.Contains(wake, "worker_finished") || !strings.Contains(wake, "reset worker committed") {
		t.Fatalf("same-round wake missed the worker event: %s", wake)
	}
	assertNoStart(t, driver, "design reset continuation")
	if actor := h.actor(t); actor.SessionID != "mock-thread" {
		t.Fatalf("continuation disturbed the session: %q", actor.SessionID)
	}
	driver.finish(t, doneVerdict())
	if out := nextValue(t, h.ctx, h.exit); out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit: %+v", out)
	}
	turns := h.leadTurns(t)
	if len(turns) != 3 || turns[2].TriggerKind != "worker_event" || turns[2].Status != store.TurnDone {
		t.Fatalf("continuation history must stay in the same design round: %+v", turns)
	}
}

func TestLeadWatchdogContinuationKeepsSession(t *testing.T) {
	h := newLeadResetHarness(t, "", config.DefaultLeadSessionResetTokens)
	h.workerIdle = 80 * time.Millisecond
	h.start(t)

	driver := nextValue(t, h.ctx, h.lead)
	if cfg := nextValue(t, h.ctx, driver.starts); cfg.SessionID != "" || cfg.Resume {
		t.Fatalf("first seed has nothing to resume, got %+v", cfg)
	}
	nextValue(t, h.ctx, driver.initial)
	status, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "stalled", Prompt: "work", TargetFiles: []string{"a.go"}})
	if err != nil {
		t.Fatal(err)
	}
	wd := nextValue(t, h.ctx, h.worker)
	nextValue(t, h.ctx, wd.initial)
	driver.finish(t, "waiting on the worker")
	h.awaitActorState(t, store.LeadActorID(h.task.ID), store.ActorIdle)

	nextValue(t, h.ctx, wd.aborts)
	wake := nextValue(t, h.ctx, driver.initial)
	if !strings.Contains(wake, "worker_stalled") || !strings.Contains(wake, status.WorkerID) {
		t.Fatalf("watchdog continuation missed the stall event: %s", wake)
	}
	assertNoStart(t, driver, "watchdog continuation")
	if actor := h.actor(t); actor.SessionID != "mock-thread" {
		t.Fatalf("watchdog continuation disturbed the session: %q", actor.SessionID)
	}
	driver.finish(t, doneVerdict())
	if out := nextValue(t, h.ctx, h.exit); out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit: %+v", out)
	}
}

func TestLeadReclaimedDriverResumesSameRoundSession(t *testing.T) {
	h := newLeadResetHarness(t, "", config.DefaultLeadSessionResetTokens)
	h.idleReclaim = 80 * time.Millisecond
	h.start(t)

	driver := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, driver.starts)
	nextValue(t, h.ctx, driver.initial)
	h.awaitActorSession(t, "mock-thread")

	driver.finish(t, `{"status":"needs_input","question":"Which option?"}`)
	h.awaitActorState(t, store.LeadActorID(h.task.ID), store.ActorIdle)
	// The idle driver is reclaimed without touching the durable session.
	select {
	case <-driver.exited:
	case <-time.After(2 * time.Second):
		t.Fatal("idle lead driver was never reclaimed")
	}
	if actor := h.actor(t); actor.SessionID != "mock-thread" {
		t.Fatalf("reclaim disturbed the durable session: %q", actor.SessionID)
	}

	h.reply(t, "Take option A")
	if _, ok, err := h.db.Claim(h.ctx, 1, []string{h.repo.Repo}); err != nil || !ok {
		t.Fatalf("reply did not re-admit the task: %v, %v", ok, err)
	}
	// The same-round continuation restarts a driver against the preserved
	// session instead of rotating it.
	restarted := nextValue(t, h.ctx, h.lead)
	cfg := nextValue(t, h.ctx, restarted.starts)
	if cfg.SessionID != "mock-thread" || !cfg.Resume {
		t.Fatalf("reclaimed continuation must resume the same session, got SessionID %q Resume %v", cfg.SessionID, cfg.Resume)
	}
	prompt := nextValue(t, h.ctx, restarted.initial)
	if !strings.Contains(prompt, "Take option A") {
		t.Fatalf("reclaimed continuation lost the reply: %s", prompt)
	}
	if actor := h.actor(t); actor.SessionID != "mock-thread" {
		t.Fatalf("continuation changed the actor session: %q", actor.SessionID)
	}
	restarted.finish(t, doneVerdict())
	out := nextValue(t, h.ctx, h.exit)
	if out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit: %+v", out)
	}
	turns := h.leadTurns(t)
	if len(turns) != 2 || turns[1].TriggerKind != "human_input" {
		t.Fatalf("unexpected continuation history: %+v", turns)
	}
}

func TestLeadFreshSessionLaunchFailureLeavesNoHalfState(t *testing.T) {
	h := newLeadResetHarness(t, normalReviewReport, config.DefaultLeadSessionResetTokens)
	h.seedPriorLeadRound(t, "lead-old-session", codexUsageLine(400000, 380000))
	h.failLeadSend = "backend rejected the fresh session"
	h.start(t)

	driver := nextValue(t, h.ctx, h.lead)
	cfg := nextValue(t, h.ctx, driver.starts)
	if cfg.SessionID != "" || cfg.Resume {
		t.Fatalf("reset round reached the backend with stale identity, got %+v", cfg)
	}
	out := nextValue(t, h.ctx, h.exit)
	if out.err == nil || !strings.Contains(out.err.Error(), "backend rejected the fresh session") {
		t.Fatalf("launch failure was not surfaced with its cause: %+v", out)
	}
	// The committed reset stays consistent with the failed turn: no half
	// state, no resurrection of the old session, history preserved.
	if actor := h.actor(t); actor.State != store.ActorFailed || actor.LastAction != "lead_failed" || actor.SessionID != "" {
		t.Fatalf("lead actor after failed reset round: %+v", actor)
	}
	if task := h.awaitTaskLeadSession(t, ""); task.LeadSessionID != "" {
		t.Fatalf("tasks.lead_session_id after failed reset round: %q", task.LeadSessionID)
	}
	turns := h.leadTurns(t)
	if len(turns) != 2 || turns[0].Status != store.TurnDone || turns[1].Status != store.TurnFailed {
		t.Fatalf("unexpected turn history after failure: %+v", turns)
	}
	if summary := turns[1].Summary; !strings.Contains(summary, "backend rejected the fresh session") {
		t.Fatalf("failed turn lost the redacted cause: %q", summary)
	}
}

func TestLeadAdoptedRunningShimKeepsSession(t *testing.T) {
	h := newLeadResetHarness(t, designResetReport, 0) // even design reset must not disturb a takeover
	h.seedPriorLeadRound(t, "lead-old-session", codexUsageLine(700000, 500000))
	running := h.startSeededTurn(t, "lead-old-session", "adopted round")

	attached := make(chan attachedAttach, 1)
	live := newMockDetached()
	h.detached = &DetachedSessions{Attach: func(_ context.Context, cfg SessionConfig, _ shim.Meta, anchor string) (DetachableSession, error) {
		attached <- attachedAttach{cfg: cfg, anchor: anchor}
		return live, nil
	}}
	h.adopted = map[string]shim.Meta{store.LeadActorID(h.task.ID): {TaskID: h.task.ID, ActorID: store.LeadActorID(h.task.ID), Role: "lead"}}
	h.start(t)

	a := nextValue(t, h.ctx, attached)
	if a.cfg.SessionID != "lead-old-session" || !a.cfg.Resume {
		t.Fatalf("strict attach must receive the persisted session, got SessionID %q Resume %v", a.cfg.SessionID, a.cfg.Resume)
	}
	if a.anchor != fmt.Sprint(running.ID) {
		t.Fatalf("adopted attach anchored %q, want the running turn %d", a.anchor, running.ID)
	}
	if actor := h.actor(t); actor.SessionID != "lead-old-session" || actor.State != store.ActorRunning {
		t.Fatalf("adoption disturbed the running lead: %+v", actor)
	}
	if task := h.awaitTaskLeadSession(t, "lead-old-session"); task.LeadSessionID != "lead-old-session" {
		t.Fatalf("adoption disturbed tasks.lead_session_id: %q", task.LeadSessionID)
	}
	assertNoStart(t, live.mockSession, "adopted running shim")

	// The replayed finish flows through the normal state machine.
	live.mu.Lock()
	live.events <- SessionEvent{Kind: SessionTurnFinished, Text: doneVerdict(), Usage: Usage{In: 5, Out: 1}}
	live.mu.Unlock()
	out := nextValue(t, h.ctx, h.exit)
	if out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit after adoption: %+v", out)
	}
	if actor := h.actor(t); actor.State != store.ActorIdle || actor.SessionID != "lead-old-session" {
		t.Fatalf("lead actor after adopted finish: %+v", actor)
	}
}

func TestLeadAdoptedIdleShimSeedsWithoutReplacingDriver(t *testing.T) {
	h := newLeadResetHarness(t, designResetReport, 0)
	h.seedPriorLeadRound(t, "lead-old-session", codexUsageLine(100, 5))

	attached := make(chan attachedAttach, 1)
	live := newMockDetached()
	h.detached = &DetachedSessions{Attach: func(_ context.Context, cfg SessionConfig, _ shim.Meta, anchor string) (DetachableSession, error) {
		attached <- attachedAttach{cfg: cfg, anchor: anchor}
		return live, nil
	}}
	h.adopted = map[string]shim.Meta{store.LeadActorID(h.task.ID): {TaskID: h.task.ID, ActorID: store.LeadActorID(h.task.ID), Role: "lead"}}
	h.start(t)

	a := nextValue(t, h.ctx, attached)
	if a.cfg.SessionID != "lead-old-session" || !a.cfg.Resume || a.anchor != "" {
		t.Fatalf("idle attach must reuse the persisted session with an empty anchor, got %+v anchor %q", a.cfg, a.anchor)
	}
	// The seeded round runs on the attached live driver: it is sent, never
	// started, and the old identity is never cleared underneath the shim.
	prompt := nextValue(t, h.ctx, live.initial)
	if prompt != "Handle fixture issue" {
		t.Fatalf("seeded round did not run on the adopted driver: %q", prompt)
	}
	assertNoStart(t, live.mockSession, "adopted idle shim")
	// The driver-reported identity flows through the normal save path.
	h.awaitActorSession(t, "mock-thread")
	h.awaitTaskLeadSession(t, "mock-thread")
	live.finish(t, doneVerdict())
	if out := nextValue(t, h.ctx, h.exit); out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit: %+v", out)
	}
}

// The design-path adopted-driver guard is covered end to end by the
// adoption integration tests above; this pins the token path directly.
func TestLeadSessionResetDecisionGuardsAdoptedDriver(t *testing.T) {
	h := newLeadResetHarness(t, "", config.DefaultLeadSessionResetTokens)
	done := h.seedPriorLeadRound(t, "lead-old-session", codexUsageLine(800000, 500000))
	c := NewTaskController(ControllerConfig{
		Task: h.task, Store: h.db, Repo: h.repo, LeadPrompt: "Handle fixture issue",
		LogRoot: filepath.Join(h.root, "logs"),
	})
	rt := &controllerActor{actor: h.actor(t), lastDone: &done}
	rt.driver = newMockSession()
	if c.leadSessionResetDue(rt) {
		t.Fatal("an attached adopted driver must never be reset or replaced (token path)")
	}
	rt.driver = nil
	if !c.leadSessionResetDue(rt) {
		t.Fatal("the same state on a fresh launch must rotate by threshold")
	}
	c.config.Repo.Roles.Lead.Backend = config.BackendPi
	if !c.leadSessionResetDue(rt) {
		t.Fatal("a persisted Codex lead must still rotate by threshold after the configured backend changes")
	}
}
