package intake

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const closurePoll = 250 * time.Millisecond

type cleanupCountingStore struct {
	*fakeStore
	mu            sync.Mutex
	closes        []string
	closeErr      error
	analysisKey   string
	analysisErr   error
	analysisReads int
}

func (f *cleanupCountingStore) CloseIntakeCards(_ context.Context, _, keepThrough, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes = append(f.closes, keepThrough)
	err := f.closeErr
	f.closeErr = nil
	return err
}

func (f *cleanupCountingStore) OutboxItem(ctx context.Context, key string) (store.Outbox, error) {
	f.mu.Lock()
	var err error
	if key == f.analysisKey {
		f.analysisReads++
		err = f.analysisErr
		f.analysisErr = nil
	}
	f.mu.Unlock()
	if err != nil {
		return store.Outbox{}, err
	}
	return f.fakeStore.OutboxItem(ctx, key)
}

func (f *cleanupCountingStore) closeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.closes)
}

func (f *cleanupCountingStore) assertCalls(t *testing.T, reads int, keeps ...string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.closes, keeps) || f.analysisReads != reads {
		t.Fatalf("CloseIntakeCards keeps = %q, analysis reads = %d; want %q and %d",
			f.closes, f.analysisReads, keeps, reads)
	}
}

func newCardCleanupRunner(t *testing.T, backend Backend, agent Agent) *Service {
	t.Helper()
	return New(Options{
		backend: backend, Agent: agent, GitHub: &fakeGH{},
		AttachmentDir: t.TempDir(), Debounce: time.Second, pollInterval: closurePoll,
		Download: func(context.Context, string, string, feishu.Resource, string, int64) (feishu.Attachment, error) {
			return feishu.Attachment{}, nil
		},
	})
}

func newClosureFixture(t *testing.T) (*Service, *cleanupCountingStore, *fakeAgent, store.Intake) {
	t.Helper()
	in := store.Intake{
		ID: "in_cleanup", Bot: "main-bot", ChatID: "oc_chat",
		Repo: "owner/repo", RootMessageID: "om_root", RequesterOpenID: "ou_req", State: StateCollecting,
	}
	fs := &cleanupCountingStore{fakeStore: newFakeStore()}
	if _, err := fs.CreateIntake(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	ag := &fakeAgent{}
	return newCardCleanupRunner(t, fs, ag), fs, ag, in
}

func addCleanupTurn(t *testing.T, fs *cleanupCountingStore, in store.Intake, through string, handled bool) {
	t.Helper()
	if _, err := fs.AddMessage(t.Context(), store.Message{
		IntakeID: in.ID, MessageID: through, SenderOpenID: in.RequesterOpenID,
		Role: RoleUser, Text: "你好", Handled: handled,
		CreatedAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
}

func stageRoundZero(t *testing.T, svc *Service, fs *cleanupCountingStore, in store.Intake, through string) {
	t.Helper()
	fs.analysisKey = intakeAnalysisRoundKey(in.ID, through, 1)
	if err := svc.enqueueIntakeCard(t.Context(), &in, fs.analysisKey, "请原样重发刚才的建单指令。",
		store.IntakeCard{Anchor: intakeCardKey(in.ID, through), Finished: true, Phase: summaryTimeoutPhase},
	); err != nil {
		t.Fatal(err)
	}
}

func startCleanupDrain(t *testing.T, svc *Service) func() {
	t.Helper()
	drain, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- svc.RunDrain(drain, t.Context()) }()
	return func() {
		t.Helper()
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("RunDrain = %v, want context.Canceled", err)
		}
	}
}

func advanceCleanupTicks(ticks int) {
	// The initial half-tick offset keeps assertions off ticker boundaries.
	time.Sleep(time.Duration(ticks) * closurePoll)
	synctest.Wait()
}

func TestRunDrainDoesNotRepeatIdleIntakeCardCleanup(t *testing.T) {
	for _, name := range []string{"empty", "round-zero"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc, fs, ag, in := newClosureFixture(t)
				const through = "om_pending"
				isEmpty := name == "empty"
				addCleanupTurn(t, fs, in, through, isEmpty)
				if !isEmpty {
					stageRoundZero(t, svc, fs, in, through)
				}
				defer startCleanupDrain(t, svc)()
				time.Sleep(closurePoll / 2)
				advanceCleanupTicks(5)
				if isEmpty {
					fs.assertCalls(t, 0, "")
				} else {
					fs.assertCalls(t, 5, through)
				}
				if got := ag.callCount(); got != 0 {
					t.Fatalf("model calls = %d, want 0", got)
				}
			})
		})
	}
}

func TestRunDrainIdleCleanupTracksBatchChangesUntilCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, fs, ag, in := newClosureFixture(t)
		const through = "om_new"
		addCleanupTurn(t, fs, in, "om_done", true)
		stageRoundZero(t, svc, fs, in, through)
		defer startCleanupDrain(t, svc)()
		time.Sleep(closurePoll / 2)
		advanceCleanupTicks(1)
		fs.assertCalls(t, 0, "")

		addCleanupTurn(t, fs, in, through, false)
		advanceCleanupTicks(3)
		fs.assertCalls(t, 3, "", through)

		if err := fs.TransitionIntake(t.Context(), in.ID, StateCollecting, StateCancelled); err != nil {
			t.Fatal(err)
		}
		advanceCleanupTicks(4)
		fs.assertCalls(t, 3, "", through, "")
		if got := ag.callCount(); got != 0 {
			t.Fatalf("model calls = %d, want 0", got)
		}
	})
}

func captureCleanupLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs := new(bytes.Buffer)
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(logger) })
	return logs
}

func cleanupTestError() error {
	return fmt.Errorf("injected store failure\nAuthorization: Bearer fake-cleanup-secret %w", sql.ErrConnDone)
}

func assertCleanupDiagnostic(t *testing.T, logs *bytes.Buffer, phase string) {
	t.Helper()
	line := logs.String()
	if strings.Count(line, "\n") != 1 || !strings.Contains(line, "phase="+phase+" ") ||
		!strings.Contains(line, `cause="database handle closed"`) ||
		strings.Contains(line, "fake-cleanup-secret") || strings.Contains(line, "injected store failure") {
		t.Fatalf("want one redacted diagnostic for %s, got %q", phase, line)
	}
}

func TestRunDrainEarlyStoreFailuresBackOffAndResume(t *testing.T) {
	for _, tc := range []struct {
		phase string
		close bool
	}{
		{phase: "intake:close", close: true},
		{phase: "intake:analysis"},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureCleanupLogs(t)
				svc, fs, ag, in := newClosureFixture(t)
				const through = "om_pending"
				addCleanupTurn(t, fs, in, through, false)
				stageRoundZero(t, svc, fs, in, through)
				firstReads := 1
				if tc.close {
					fs.closeErr = cleanupTestError()
					firstReads = 0
				} else {
					fs.analysisErr = cleanupTestError()
				}

				defer startCleanupDrain(t, svc)()
				time.Sleep(closurePoll / 2)
				advanceCleanupTicks(1)
				fs.assertCalls(t, firstReads, through)
				assertCleanupDiagnostic(t, logs, tc.phase)
				advanceCleanupTicks(4)
				fs.assertCalls(t, firstReads, through)
				advanceCleanupTicks(int(backoffStep/closurePoll) - 4)
				if tc.close {
					fs.assertCalls(t, 1, through, through)
				} else {
					fs.assertCalls(t, 2, through)
				}
				if got := ag.callCount(); got != 0 {
					t.Fatalf("model calls = %d, want 0", got)
				}
			})
		})
	}
}

func TestRunDrainRetriesCleanupVerification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureCleanupLogs(t)
		svc, fs, _, in := newClosureFixture(t)
		const through = "om_pending"
		addCleanupTurn(t, fs, in, through, false)
		stageRoundZero(t, svc, fs, in, through)
		fs.analysisErr = cleanupTestError()
		// A previous replay failed before selecting an analysis round, so
		// the pending final sweep needs to check the current receipt gate.
		svc.cardCleanup[in.ID] = &intakeCardCleanup{
			through: through, final: &intakeFinalCleanup{through: through, text: cardEnded, retry: true},
		}
		defer startCleanupDrain(t, svc)()
		time.Sleep(closurePoll / 2)
		advanceCleanupTicks(5)
		fs.assertCalls(t, 1)
		assertCleanupDiagnostic(t, logs, "intake:close:verify")
		advanceCleanupTicks(int(backoffStep/closurePoll) - 4)
		fs.assertCalls(t, 3, "")
	})
}

type cleanupReadFailureStore struct {
	Backend
	phase string
	calls atomic.Int32
}

func (f *cleanupReadFailureStore) maybeFail(phase string) error {
	if phase == f.phase && f.calls.Add(1) == 1 {
		return cleanupTestError()
	}
	return nil
}

func (f *cleanupReadFailureStore) ListPendingIntakes(ctx context.Context) ([]store.Intake, error) {
	if err := f.maybeFail("intake:list"); err != nil {
		return nil, err
	}
	return f.Backend.ListPendingIntakes(ctx)
}

func (f *cleanupReadFailureStore) IntakeByID(ctx context.Context, id string) (*store.Intake, error) {
	if err := f.maybeFail("intake:read"); err != nil {
		return nil, err
	}
	return f.Backend.IntakeByID(ctx, id)
}

func (f *cleanupReadFailureStore) Messages(ctx context.Context, id string) ([]store.Message, error) {
	if err := f.maybeFail("intake:messages"); err != nil {
		return nil, err
	}
	return f.Backend.Messages(ctx, id)
}

func (f *cleanupReadFailureStore) Attachments(ctx context.Context, id string) ([]store.Attachment, error) {
	if err := f.maybeFail("intake:attachments"); err != nil {
		return nil, err
	}
	return f.Backend.Attachments(ctx, id)
}

func TestRunDrainOrdinaryStoreReadsBackOff(t *testing.T) {
	for _, phase := range []string{"intake:list", "intake:read", "intake:messages", "intake:attachments"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := captureCleanupLogs(t)
				svc, fs, ag, in := newClosureFixture(t)
				backend := &cleanupReadFailureStore{Backend: fs, phase: phase}
				svc.be = backend
				const through = "om_pending"
				addCleanupTurn(t, fs, in, through, false)
				ag.results = []Result{{Intent: IntentHold}}
				defer startCleanupDrain(t, svc)()
				time.Sleep(closurePoll / 2)
				advanceCleanupTicks(5)
				if got := backend.calls.Load(); got != 1 {
					t.Fatalf("failing reads during backoff = %d, want 1", got)
				}
				if got := ag.callCount(); got != 0 {
					t.Fatalf("model calls during backoff = %d, want 0", got)
				}
				assertCleanupDiagnostic(t, logs, phase)
				advanceCleanupTicks(int(backoffStep/closurePoll) - 4)
				if got := backend.calls.Load(); got != 2 {
					t.Fatalf("reads after backoff = %d, want 2", got)
				}
				if got := ag.callCount(); got != 1 {
					t.Fatalf("model calls after backoff = %d, want 1", got)
				}
				fs.assertCalls(t, 0, through, "")
			})
		})
	}
}
