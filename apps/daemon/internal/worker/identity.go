package worker

import (
	"context"
	"errors"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func (m *Manager) identityCommand(ctx context.Context, taskID, actorID string, req Request) (Response, error) {
	database := m.opts.Store
	filter := store.WorkerFilter{Offset: req.Offset}
	if req.Filter != nil {
		filter = *req.Filter
	}
	var resp Response
	var err error
	switch req.Op {
	case historyOp:
		resp.Assignments, err = database.WorkerHistory(ctx, taskID, actorID, filter)
	case rosterOp:
		resp.Assignments, err = database.WorkerRoster(ctx, taskID, filter)
	case resumeOp:
		resp.Assignments, err = database.WorkerResume(ctx, taskID, req.Identity, filter)
	case profileOp:
		profile, err := database.WorkerProfile(ctx, taskID, req.Identity)
		return Response{Profile: &profile}, err
	case sessionsOp:
		if req.TurnID == 0 {
			resp.Sessions, err = database.WorkerSessions(ctx, taskID, actorID, filter)
			break
		}
		if req.Offset < 0 {
			return resp, errors.New("negative byte offset")
		}
		run, err := database.WorkerSessionLog(ctx, taskID, actorID, req.TurnID)
		if err != nil {
			return resp, err
		}
		data, notice, err := runlog.WorkerRawChunk(m.opts.LogRoot, run, req.Offset)
		if err != nil {
			return resp, err
		}
		return Response{RawLog: data, LogNotice: strings.Replace(notice, "--raw --offset", "--offset", 1)}, nil
	case nameOp, introOp:
		err = database.EditWorkerProfile(ctx, taskID, actorID, req.Op, req.Prompt)
	case recommendOp:
		err = database.RecommendWorker(ctx, taskID, req.Identity, req.Prompt)
	default:
		return resp, errUnauthorized
	}
	return resp, err
}
