package budget

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

var (
	ErrTaskDuration = errors.New("已达到任务累计执行时长上限")
	ErrWorkerCalls  = errors.New("已达到 Worker 执行次数上限")
	ErrLeadResumes  = errors.New("已达到 Lead 恢复次数上限")
)

type cancelKey struct{}

func Start(ctx context.Context, remaining time.Duration) (context.Context, func()) {
	ctx, trip := context.WithCancelCause(ctx)
	ctx, closeTimer := context.WithTimeoutCause(ctx, remaining, ErrTaskDuration)
	ctx = context.WithValue(ctx, cancelKey{}, trip)
	return ctx, func() {
		closeTimer()
		trip(nil)
	}
}

func Trip(ctx context.Context, reason error) {
	if trip, ok := ctx.Value(cancelKey{}).(context.CancelCauseFunc); ok {
		trip(reason)
	}
}

func Exceeded(ctx context.Context) error {
	cause := context.Cause(ctx)
	for _, limit := range []error{ErrTaskDuration, ErrWorkerCalls, ErrLeadResumes} {
		if errors.Is(cause, limit) {
			return limit
		}
	}
	return nil
}

func Pause(ctx context.Context, db *store.Store, task store.Task, cause error) error {
	runs, err := db.Runs(ctx, task.ID, false)
	if err != nil {
		return err
	}
	prompt := fmt.Sprintf("%v。当前阶段为 %s。回复后可继续执行。", cause, task.State)
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].LogPath != "" {
			prompt += "\n最近一次日志：" + runs[i].LogPath
			if summary := strings.TrimSpace(runs[i].Summary); summary != "" {
				prompt += "\n最近进度：" + summary
			}
			break
		}
	}
	return db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if !store.IsActive(current.State) {
			return nil
		}
		current.ResumeState = current.State
		current.BudgetExceeded = cause.Error()
		kind := store.NeedsInput
		current.State = store.NeedsInput
		if current.PendingEffect != "" {
			kind = "reconcile_required"
			current.State = store.Reconcile
			prompt = fmt.Sprintf("%v。需要先核对远端操作 %s。", cause, current.PendingEffect)
			current.ReconcileReason = prompt
		}
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		return tx.NewAttention(current, kind, prompt)
	})
}
