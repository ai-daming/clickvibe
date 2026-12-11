package intake

import (
	"context"
	"sync"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Run phase values, aligned with the backend observation stages.
const (
	runPhaseClarify = "clarification"
	runPhaseSummary = "summary"
	runPhaseDedupe  = "dedupe"
)

// Run lifecycle status values.
const (
	runRunning     = "running"
	runOK          = "ok"
	runFailed      = "failed"
	runInterrupted = "interrupted"
)

// Bounded history and diagnostics keep the persisted session small.
const (
	maxRuns     = 40
	maxRunCause = 300
	maxRunModel = 120
)

// runObserver captures terminal backend observations for one attempt.
// Observations never mutate persisted state directly; they settle together
// with the attempt in finishRun.
type runObserver struct {
	mu                  sync.Mutex
	model               string
	tokensIn, tokensOut *int
}

func newRunObserver() *runObserver { return &runObserver{} }

func (o *runObserver) receive(obs intakeagent.Observation) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if obs.Model != "" {
		o.model = obs.Model
	}
	if obs.TokensIn != nil && *obs.TokensIn >= 0 {
		value := *obs.TokensIn
		o.tokensIn = &value
	}
	if obs.TokensOut != nil && *obs.TokensOut >= 0 {
		value := *obs.TokensOut
		o.tokensOut = &value
	}
}

func (o *runObserver) apply(run *Run) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.model != "" {
		run.ActualModel = limitText(github.SummarizeDiagnostic(o.model), maxRunModel)
	}
	// Copy only known, nonnegative counts; a nil observation never erases an
	// earlier reported value.
	if o.tokensIn != nil && *o.tokensIn >= 0 {
		v := *o.tokensIn
		run.TokensIn = &v
	}
	if o.tokensOut != nil && *o.tokensOut >= 0 {
		v := *o.tokensOut
		run.TokensOut = &v
	}
}

// closeRunningRuns settles every in-flight attempt. Used when a new attempt
// supersedes an unfinished one after a restart.
func (r *record) closeRunningRuns(status, cause string) {
	for i := range r.Runs {
		if r.Runs[i].Status != runRunning {
			continue
		}
		r.Runs[i].Status = status
		r.Runs[i].FinishedAt = nowMilli()
		if cause != "" && r.Runs[i].Cause == "" {
			r.Runs[i].Cause = cause
		}
	}
}

// beginRun persists a running attempt for phase before the backend call.
// Starting a new attempt supersedes any stale in-flight attempt left by a
// restart, closing it once as interrupted. The CAS row passed in must be the
// caller's exact observed snapshot; a conflict (for example a racing user
// input) returns the error so the caller skips the now-obsolete model call.
func (s *Service) beginRun(ctx context.Context, row store.IntakeRow, phase string, opts WorkerOptions) (store.IntakeRow, error) {
	return s.mutate(ctx, row, func(_ *store.IntakeRow, r *record) error {
		r.closeRunningRuns(runInterrupted, "进程重启或新一轮尝试开始，上次尝试未收到完成结果")
		r.Runs = append(r.Runs, Run{
			Phase:     phase,
			Status:    runRunning,
			StartedAt: nowMilli(),
			Backend:   opts.AgentBackend,
			Provider:  opts.AgentProvider,
			Model:     opts.AgentModel,
		})
		if len(r.Runs) > maxRuns {
			r.Runs = append([]Run(nil), r.Runs[len(r.Runs)-maxRuns:]...)
		}
		return nil
	})
}

// finishRun settles the newest running attempt after the backend call. The
// cause is a bounded, secret-redacted diagnostic; raw provider output never
// reaches the persisted record.
func (s *Service) finishRun(ctx context.Context, row store.IntakeRow, obs *runObserver, runErr error) store.IntakeRow {
	status, cause := runOK, ""
	if runErr != nil {
		status = runFailed
		cause = limitText(github.SummarizeDiagnostic(runErr.Error()), maxRunCause)
	}
	next, err := s.mutate(ctx, row, func(_ *store.IntakeRow, r *record) error {
		for i := len(r.Runs) - 1; i >= 0; i-- {
			if r.Runs[i].Status != runRunning {
				continue
			}
			r.Runs[i].Status = status
			r.Runs[i].FinishedAt = nowMilli()
			if cause != "" {
				r.Runs[i].Cause = cause
			}
			obs.apply(&r.Runs[i])
			break
		}
		return nil
	})
	if err != nil {
		return row
	}
	return next
}
