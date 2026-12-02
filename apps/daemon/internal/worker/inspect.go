package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func (m *Manager) inspect(ctx context.Context, taskID string, req Request) (Response, error) {
	switch req.Op {
	case "wait", "status", "logs", "stop":
	default:
		return Response{}, fmt.Errorf("unknown command %q", req.Op)
	}
	if len(req.IDs) == 0 || (req.Op != "wait" && len(req.IDs) != 1) {
		return Response{}, errors.New("wrong number of run IDs")
	}
	var resp Response
	for _, id := range req.IDs {
		run, err := m.opts.Store.Run(ctx, taskID, id)
		if err != nil {
			return Response{}, err
		}
		if run.Role != "worker" {
			return Response{}, store.ErrNotFound
		}

		switch req.Op {
		case "wait", "stop":
			if active(run.Status) {
				run, err = m.wait(ctx, run, req.Op == "stop")
				if err != nil {
					return Response{}, err
				}
			}
		case "logs":
			if req.Offset < 0 || (!req.Raw && req.Offset != 0) || (req.Raw && len(req.Types) != 0) {
				return Response{}, errors.New("offset requires raw mode and event types select summarized events")
			}
			if req.Raw {
				resp.RawLog, resp.LogNotice, err = runlog.WorkerRawChunk(m.opts.LogRoot, run, req.Offset)
				return resp, err
			}
			if req.Tail < 1 || req.Tail > maxTail {
				return Response{}, fmt.Errorf("tail must be between 1 and %d", maxTail)
			}
			page, err := runlog.WorkerEvidence(ctx, m.opts.LogRoot, run, req.Tail, req.Types)
			if err != nil {
				return Response{}, err
			}
			resp.Logs, resp.LogNotice = page.Lines, page.Notice
			return resp, nil
		}
		resp.Results = append(resp.Results, result(run))
	}
	return resp, nil
}

func (m *Manager) wait(ctx context.Context, run store.Run, stop bool) (store.Run, error) {
	m.mu.Lock()
	j := m.jobs[run.ID]
	m.mu.Unlock()
	if j != nil {
		if stop {
			j.cancel()
		}
		if err := j.wait(ctx); err != nil {
			return store.Run{}, err
		}
	}
	current, err := m.opts.Store.Run(ctx, run.TaskID, run.ID)
	if err != nil {
		return store.Run{}, err
	}
	if active(current.Status) {
		return store.Run{}, errors.New("run is active outside this worker manager and requires reconciliation")
	}
	return current, nil
}

func active(status string) bool {
	return status == "starting" || status == "running"
}

func result(run store.Run) Result {
	elapsed := run.DurationMS
	if active(run.Status) {
		elapsed = max(0, time.Since(run.StartedAt).Milliseconds())
	}
	files := run.ChangedFiles
	if files == nil {
		files = []string{}
	}
	return Result{
		RunID: run.ID, SessionID: run.SessionID, Status: run.Status,
		Summary: run.Summary, LogPath: run.LogPath, RecentAction: run.LastAction,
		ChangedFiles: files, TokensIn: run.TokensIn, TokensOut: run.TokensOut, DurationMS: elapsed,
	}
}
