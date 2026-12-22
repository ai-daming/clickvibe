package team

// Dispatch runs one claimed job. A job carrying a QueueVerify directive is
// the merge queue's mechanical re-verification: it integrates the candidate
// and re-runs the configured checks without waking any model. Every other
// job is a team run.
import (
	"context"

	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func Dispatch(ctx context.Context, job protocol.Job, models protocol.Models, dir string, sink protocol.Sink, opts ...RunOption) (protocol.Result, error) {
	if job.Queue != nil {
		return QueueVerify(ctx, job, models, dir, sink)
	}
	return Run(ctx, job, models, dir, sink, opts...)
}
