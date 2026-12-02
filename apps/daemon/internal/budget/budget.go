package budget

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

var (
	ErrTaskDuration = errors.New("已达到任务活跃执行时长上限")
	ErrTaskTurns    = errors.New("已达到任务总轮次上限")
)

type clockKey struct{}

type taskClock struct {
	mu     sync.Mutex
	timer  *time.Timer
	cancel context.CancelCauseFunc
}

func Start(ctx context.Context, remaining time.Duration) (context.Context, func()) {
	ctx, trip := context.WithCancelCause(ctx)
	clock := &taskClock{cancel: trip}
	ctx = context.WithValue(ctx, clockKey{}, clock)
	Arm(ctx, remaining)
	return ctx, func() {
		Disarm(ctx)
		trip(nil)
	}
}

func Arm(ctx context.Context, remaining time.Duration) {
	clock, ok := ctx.Value(clockKey{}).(*taskClock)
	if !ok {
		return
	}
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.disarm()
	if remaining <= 0 {
		clock.cancel(ErrTaskDuration)
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(remaining, func() {
		clock.mu.Lock()
		defer clock.mu.Unlock()
		if clock.timer == timer {
			clock.cancel(ErrTaskDuration)
		}
	})
	clock.timer = timer
}

// Disarm hands timing off to the task controller, which can park and wake
// without cancelling its process lifetime context.
func Disarm(ctx context.Context) {
	if clock, ok := ctx.Value(clockKey{}).(*taskClock); ok {
		clock.mu.Lock()
		defer clock.mu.Unlock()
		clock.disarm()
	}
}

func (c *taskClock) disarm() {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}

func Trip(ctx context.Context, reason error) {
	if clock, ok := ctx.Value(clockKey{}).(*taskClock); ok {
		clock.cancel(reason)
	}
}

func Exceeded(ctx context.Context) error {
	cause := context.Cause(ctx)
	for _, limit := range []error{ErrTaskDuration, ErrTaskTurns} {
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
		switch {
		case store.IsActive(current.State):
			current.ResumeState = current.State
		case current.State == store.NeedsInput:
			// The active Worker may have used up the budget while a human
			// question was pending. Its answer still owns the next step.
			current.BudgetExceeded = cause.Error()
			return tx.SaveTask(&current)
		case current.State == store.Queued && current.ResumeState == store.Running:
		default:
			return nil
		}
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
