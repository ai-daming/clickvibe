package runner

import (
	"context"
	"errors"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
)

// ErrHotDetach cancels only this daemon's ownership of a runner.
var ErrHotDetach = errors.New("daemon is detaching for a hot restart")

type ShimIdentity struct {
	TaskID  string
	ActorID string
	Role    string
	RunID   string
}

type DetachableSession interface {
	SessionDriver
	SetTurnAnchor(string)
	Detach() error
}

// DetachedSessions supplies the same driver entry points for new and adopted
// processes. Attach replays through the known journal before returning;
// later frames arrive via SessionDriver.Events.
type DetachedSessions struct {
	New    func(ShimIdentity) DetachableSession
	Attach func(context.Context, SessionConfig, shim.Meta, string) (DetachableSession, error)

	actors  actorHandoffRegistry
	effects effectBarrier
}

func HandoffFailure(phase string, cause error) string {
	return "无法接管" + stageLabel(phase) + "阶段的执行进程。" +
		summarizeExecutionError(cause.Error()) + "。请核对原进程和任务状态后再恢复。"
}
