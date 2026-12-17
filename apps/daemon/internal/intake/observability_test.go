package intake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// observeAgent records the Observe callbacks wired by the service and lets
// tests decide per-call observation and failures.
type observeAgent struct {
	intake    func(req intakeagent.Request)
	dedupe    func(req intakeagent.DedupeRequest)
	result    *intakeagent.Result
	intakeErr error
	dedupeErr error
}

func (a *observeAgent) Intake(ctx context.Context, req intakeagent.Request) (intakeagent.Result, error) {
	if a.intake != nil {
		a.intake(req)
	}
	if a.intakeErr != nil {
		return intakeagent.Result{}, a.intakeErr
	}
	if a.result != nil {
		return leadFixtureDraft(ctx, req, *a.result)
	}
	return intakeagent.Result{Intent: intakeagent.IntentUnclear, Reply: "请补充目标分支"}, nil
}

func (a *observeAgent) Dedupe(ctx context.Context, req intakeagent.DedupeRequest) (intakeagent.DedupeResult, error) {
	if a.dedupe != nil {
		a.dedupe(req)
	}
	if a.dedupeErr != nil {
		return intakeagent.DedupeResult{}, a.dedupeErr
	}
	return intakeagent.DedupeResult{DuplicateIssue: 0}, nil
}

type observeGitHub struct{ issues []github.IntakeIssue }

func (g *observeGitHub) CreateIntakeIssue(context.Context, config.Repo, string, string, ...string) (github.CreatedIssue, error) {
	return github.CreatedIssue{Number: 7, URL: "https://github.com/acme/app/issues/7"}, nil
}

// FindIntakeIssuesForReconciliation is never reached here: these tests never
// enter write_unknown recovery.
func (g *observeGitHub) FindIntakeIssuesForReconciliation(context.Context, config.Repo, string, time.Time) ([]github.IntakeIssue, error) {
	return nil, nil
}

func (g *observeGitHub) GetIntakeIssue(context.Context, config.Repo, int) (github.IntakeIssue, error) {
	return github.IntakeIssue{}, errors.New("not used")
}

func (g *observeGitHub) ListIntakeIssues(context.Context, config.Repo) ([]github.IntakeIssue, error) {
	return g.issues, nil
}

func observeOptions(agent intakeagent.Agent, gh IssueClient) WorkerOptions {
	return WorkerOptions{Agent: agent, GitHub: gh, AgentBackend: "pi", AgentProvider: "zai", AgentModel: "glm-plan"}
}

// approveSummary drives a seeded session into the authorized summary phase.
func approveSummary(t *testing.T, s *Service, session Session) store.IntakeRow {
	t.Helper()
	row, r := loadIntakeRecord(t, s.DB, session.ID)
	shown := nowMilli() - 50
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		r.Status, r.DeliveryID, r.OfferAt = statusAwaitingConfirmation, "confirm-offer", shown-10
		r.Messages = append(r.Messages, Message{ID: "confirm-offer", Role: "assistant", Text: "请确认建单"})
		row.NextAt = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "delivery", Kind: "delivered", Actor: "requester", DeliveryID: "confirm-offer", SentAt: shown}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "approval", Kind: "confirm", Actor: "requester", Revision: r.Revision, SentAt: shown + 1}); err != nil {
		t.Fatal(err)
	}
	row, _ = loadIntakeRecord(t, s.DB, session.ID)
	if row.NextAt <= 0 {
		t.Fatal("approved summary not due for the worker")
	}
	return row
}

func summaryDraft() *intakeagent.Draft {
	return &intakeagent.Draft{Title: "新增项目筛选", Goal: "支持按项目筛选", AcceptanceCriteria: "- 列表可按项目筛选", ProblemEvidence: "列表缺少筛选", NonGoals: "不更改权限"}
}

func TestIntakeRunTelemetryPersistsClarifyAttemptWithUsage(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	tokensIn, tokensOut := 120, 45
	agent := &observeAgent{intake: func(req intakeagent.Request) {
		if req.Observe == nil {
			t.Error("intake request carries no observation callback")
		}
		req.Observe(intakeagent.Observation{Stage: "clarification", Model: "glm-5.3-flash", TokensIn: &tokensIn, TokensOut: &tokensOut})
		// A later model-only event must not erase the reported counts.
		req.Observe(intakeagent.Observation{Stage: "clarification", Model: "glm-5.3-flash"})
	}}
	s.runDue(t.Context(), observeOptions(agent, &observeGitHub{}))
	row, r := loadIntakeRecord(t, db, session.ID)
	if len(r.Runs) != 1 {
		t.Fatalf("runs persisted = %d, want 1", len(r.Runs))
	}
	run := r.Runs[0]
	if run.Phase != runPhaseClarify || run.Status != runOK {
		t.Fatalf("unexpected run: %+v", run)
	}
	if run.Backend != "pi" || run.Provider != "zai" || run.Model != "glm-plan" {
		t.Fatalf("configured identity missing: %+v", run)
	}
	if run.ActualModel != "glm-5.3-flash" || run.TokensIn == nil || *run.TokensIn != 120 || run.TokensOut == nil || *run.TokensOut != 45 {
		t.Fatalf("terminal usage not recorded: %+v", run)
	}
	if run.FinishedAt < run.StartedAt {
		t.Fatalf("finish before start: %+v", run)
	}
	if row.Status != statusCollecting {
		t.Fatalf("business status changed by telemetry: %s", row.Status)
	}
	// The public projection shows the same attempt.
	sess, err := s.Get(t.Context(), "", session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.Runs) != 1 || sess.Runs[0].Status != runOK {
		t.Fatalf("public run projection missing: %+v", sess.Runs)
	}
}

func TestIntakeRunTelemetryRecordsFailureCauseAndRetry(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	agent := &observeAgent{intakeErr: fmt.Errorf("pi: timeout after 20m0s: token sk-abc-secret: %w", context.DeadlineExceeded)}
	s.runDue(t.Context(), observeOptions(agent, &observeGitHub{}))
	_, r := loadIntakeRecord(t, db, session.ID)
	if len(r.Runs) != 1 || r.Runs[0].Status != runFailed {
		t.Fatalf("failed run not recorded: %+v", r.Runs)
	}
	if !strings.Contains(r.Runs[0].Cause, "timeout") || strings.Contains(r.Runs[0].Cause, "sk-abc-secret") {
		t.Fatalf("cause not redacted/bounded: %q", r.Runs[0].Cause)
	}
	if len(r.Runs[0].Cause) > maxRunCause {
		t.Fatalf("cause exceeds bound: %d", len(r.Runs[0].Cause))
	}
	if r.Status != statusRetrying {
		t.Fatalf("existing retry state machine changed: %s", r.Status)
	}
}

func TestIntakeRunTelemetryCoversDedupeAndPropagatesRowToCreate(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	approveSummary(t, s, session)
	tokensIn := 10
	var intakeCalls int
	complete := intakeagent.Result{Intent: intakeagent.IntentComplete, Draft: summaryDraft()}
	agent := &observeAgent{result: &complete, intake: func(req intakeagent.Request) {
		intakeCalls++
		req.Observe(intakeagent.Observation{Stage: "clarification", Model: "glm-lead", TokensIn: &tokensIn})
	}, dedupe: func(req intakeagent.DedupeRequest) {
		t.Error("dedupe should not be called under new protocol")
	}}
	gh := &observeGitHub{issues: []github.IntakeIssue{{Number: 3, Title: "旧的筛选需求", URL: "https://github.com/acme/app/issues/3", State: "open"}}}
	s.runDue(t.Context(), observeOptions(agent, gh))
	_, r := loadIntakeRecord(t, db, session.ID)
	if intakeCalls != 1 {
		t.Fatalf("expected exactly one Agent.Intake call, got %d", intakeCalls)
	}
	if r.Status != statusCompleted || r.IssueKey != "acme/app#7" {
		t.Fatalf("create path broke under propagated row: status=%s issue=%s", r.Status, r.IssueKey)
	}
	var phases []string
	for _, run := range r.Runs {
		phases = append(phases, run.Phase)
		if run.Status != runOK {
			t.Fatalf("run not settled: %+v", run)
		}
	}
	if len(phases) != 1 || phases[0] != runPhaseClarify {
		t.Fatalf("unexpected run phases: %v", phases)
	}
	last := r.Runs[0]
	if last.ActualModel != "glm-lead" || last.TokensIn == nil || *last.TokensIn != 10 || last.TokensOut != nil {
		t.Fatalf("clarification usage partially reported not preserved: %+v", last)
	}
}

func TestIntakeRunTelemetryClosesStaleRunningAttemptOnReattempt(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	row, r := loadIntakeRecord(t, db, session.ID)
	// Simulate a crash that left an in-flight attempt behind.
	if _, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, r *record) error {
		r.Runs = append(r.Runs, Run{Phase: runPhaseClarify, Status: runRunning, StartedAt: nowMilli() - 1000, Model: "old"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.runDue(t.Context(), observeOptions(&observeAgent{}, &observeGitHub{}))
	_, r = loadIntakeRecord(t, db, session.ID)
	if len(r.Runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(r.Runs))
	}
	if r.Runs[0].Status != runInterrupted || r.Runs[0].FinishedAt == 0 || r.Runs[0].Cause == "" {
		t.Fatalf("stale attempt not closed: %+v", r.Runs[0])
	}
	if r.Runs[1].Status != runOK {
		t.Fatalf("fresh attempt not ok: %+v", r.Runs[1])
	}
}

func TestIntakeBeginConflictSkipsModelCall(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	row, r := loadIntakeRecord(t, db, session.ID)
	// A racing write (e.g. a user input) makes the observed row obsolete
	// before the attempt starts; the model call must not happen.
	if _, err := s.mutate(t.Context(), row, func(next *store.IntakeRow, rec *record) error {
		appendAssistant(rec, "并发变化")
		next.NextAt = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var invoked bool
	agent := &observeAgent{intake: func(intakeagent.Request) { invoked = true }}
	if err := s.runDiscussion(t.Context(), observeOptions(agent, &observeGitHub{}), row, r, mustRepo(t)); err == nil {
		t.Fatal("obsolete begin row returned no error")
	}
	if invoked {
		t.Fatal("model invoked on an obsolete observed row")
	}
	_, rec := loadIntakeRecord(t, db, session.ID)
	if len(rec.Runs) != 0 {
		t.Fatalf("attempt recorded against obsolete row: %+v", rec.Runs)
	}
}

func mustRepo(t *testing.T) config.Repo {
	t.Helper()
	repo, err := testResolve(t.Context(), "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestIntakeSupersedingActionsCloseRunningAttemptExactlyOnce(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	row, _ := loadIntakeRecord(t, db, session.ID)
	if _, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, r *record) error {
		r.Runs = append(r.Runs, Run{Phase: runPhaseClarify, Status: runRunning, StartedAt: nowMilli() - 1000})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A cancel while a run is in flight settles the attempt in the same
	// persisted write that leaves the processing state.
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "stop", Kind: "cancel", Actor: "requester", Revision: session.Revision}); err != nil {
		t.Fatal(err)
	}
	_, r := loadIntakeRecord(t, db, session.ID)
	if len(r.Runs) != 1 || r.Runs[0].Status != runInterrupted || r.Runs[0].FinishedAt == 0 || r.Runs[0].Cause == "" {
		t.Fatalf("cancel did not close the attempt durably: %+v", r.Runs)
	}
	first := r.Runs[0]
	sess, err := s.Get(t.Context(), "", session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.Runs) != 1 || sess.Runs[0] != first {
		t.Fatalf("interruption not stable across projections: %+v vs %+v", sess.Runs, r.Runs)
	}
}

func TestIntakeReplacementInputAndActiveRetryRunProjection(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	row, _ := loadIntakeRecord(t, db, session.ID)
	if _, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, r *record) error {
		r.Runs = append(r.Runs, Run{Phase: runPhaseClarify, Status: runRunning, StartedAt: nowMilli() - 1000})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A replacement user message closes the superseded attempt while the
	// session stays processing, before the revision increments.
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "replacement", Kind: "message", Actor: "requester", Text: "补充：还要支持排序", SentAt: nowMilli()}); err != nil {
		t.Fatal(err)
	}
	_, r := loadIntakeRecord(t, db, session.ID)
	if len(r.Runs) != 1 || r.Runs[0].Status != runInterrupted || r.Runs[0].FinishedAt == 0 {
		t.Fatalf("replacement input did not close the attempt: %+v", r.Runs)
	}
	// An active retry keeps its attempt running in the projection.
	row, _ = loadIntakeRecord(t, db, session.ID)
	if _, err := s.mutate(t.Context(), row, func(_ *store.IntakeRow, r *record) error {
		r.Runs = append(r.Runs, Run{Phase: runPhaseClarify, Status: runRunning, StartedAt: nowMilli()})
		r.Status = statusRetrying
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sess, err := s.Get(t.Context(), "", session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(sess.Runs) != 2 || sess.Runs[1].Status != runRunning {
		t.Fatalf("actively retrying attempt not shown running: %+v", sess.Runs)
	}
}
