package worker

import (
	"context"
	"errors"
	"fmt"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
)

func (m *Manager) logs(ctx context.Context, taskID string, controller workerControl, req Request) (Response, error) {
	if req.Offset < 0 || (!req.Raw && req.Offset != 0) || (req.Raw && len(req.Types) != 0) {
		return Response{}, errors.New("offset requires raw mode and event types select summarized events")
	}
	status, err := controller.Status(ctx, req.WorkerID)
	if err != nil {
		return Response{}, err
	}
	if status.TurnID == 0 {
		return Response{LogNotice: "Worker has no turn logs yet"}, nil
	}
	run, err := m.opts.Store.Run(ctx, taskID, status.TurnID)
	if err != nil {
		return Response{}, err
	}
	if req.Raw {
		data, notice, err := runlog.WorkerRawChunk(m.opts.LogRoot, run, req.Offset)
		return Response{RawLog: data, LogNotice: notice}, err
	}
	if req.Tail < 1 || req.Tail > maxTail {
		return Response{}, fmt.Errorf("tail must be between 1 and %d", maxTail)
	}
	page, err := runlog.WorkerEvidence(ctx, m.opts.LogRoot, run, req.Tail, req.Types)
	return Response{Logs: page.Lines, LogNotice: page.Notice}, err
}
