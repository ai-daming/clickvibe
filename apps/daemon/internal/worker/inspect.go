package worker

import (
	"context"
	"errors"
	"fmt"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func (m *Manager) logs(ctx context.Context, taskID string, controller workerControl, req Request) (Response, error) {
	if req.Offset < 0 || (!req.Raw && req.Offset != 0) || (req.Raw && len(req.Types) != 0) {
		return Response{}, errors.New("offset requires raw mode and event types select summarized events")
	}
	status, err := controller.Status(ctx, req.WorkerID)
	if err != nil {
		return Response{}, err
	}
	// TurnID doubles as the --run-id selector: a positive value reads that
	// exact managed run so the read stays stable after the Worker closes or
	// newer runs supersede it; zero keeps the current-turn behavior.
	runID := status.TurnID
	if req.TurnID > 0 {
		runID = req.TurnID
	}
	if runID == 0 {
		return Response{LogNotice: "Worker has no turn logs yet"}, nil
	}
	run, err := m.opts.Store.Run(ctx, taskID, runID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return Response{}, logReadDiagnostic(req.WorkerID, runID,
				errors.New("run is not part of this task"),
				"use the run_id from the Worker result payload; cv-worker status "+req.WorkerID+" shows the current run")
		}
		return Response{}, logReadDiagnostic(req.WorkerID, runID, err,
			"retry the bounded read once, or continue without this log evidence")
	}
	if run.ActorID != req.WorkerID {
		return Response{}, logReadDiagnostic(req.WorkerID, runID,
			fmt.Errorf("run belongs to worker %s in this task", run.ActorID),
			"read only your own task runs; ask the Lead or the owning Worker for that evidence")
	}
	if req.Raw {
		data, notice, err := runlog.WorkerRawChunk(m.opts.LogRoot, run, req.Offset)
		if err != nil {
			return Response{}, logReadFailure(req.WorkerID, runID, err)
		}
		return Response{RawLog: data, LogNotice: notice}, nil
	}
	if req.Tail < 1 || req.Tail > maxTail {
		return Response{}, fmt.Errorf("tail must be between 1 and %d", maxTail)
	}
	page, err := runlog.WorkerEvidence(ctx, m.opts.LogRoot, run, req.Tail, req.Types)
	if err != nil {
		return Response{}, logReadFailure(req.WorkerID, runID, err)
	}
	return Response{Logs: page.Lines, LogNotice: page.Notice}, nil
}

// logReadFailure distinguishes an unavailable log root and a missing
// managed log from other read failures before rendering the bounded
// diagnostic. A root-open failure is a root failure even for ENOENT: the
// concrete, path-free errno cause stays in the message and the only
// recovery offered is restoring the directory with its owner or keeping
// the evidence missing until it is available — never a retry and never the
// ordinary missing-log status advisory. The rendered cause stays compact
// so the whole recovery text survives the bounded summary with real-length
// worker and run references.
func logReadFailure(workerID string, runID int64, cause error) error {
	if errors.Is(cause, runlog.ErrLogRootUnavailable) {
		var root *runlog.LogRootUnavailableError
		if errors.As(cause, &root) && root.Detail != "" {
			cause = errors.New(root.Detail)
		}
		return logReadDiagnostic(workerID, runID, cause,
			"restore the log root with its owner, or keep this run's log evidence missing until it is available")
	}
	if errors.Is(cause, runlog.ErrNoLog) {
		return logReadDiagnostic(workerID, runID,
			errors.New("no managed log file exists for this run"),
			"continue with cv-worker status "+workerID+" and the verification advisory; the log evidence is unavailable")
	}
	return logReadDiagnostic(workerID, runID, cause,
		"retry the bounded read once, or continue without this log evidence")
}

// logReadDiagnostic renders a failed Worker log read as one bounded,
// secret-redacted line naming the phase, the exact run reference, the
// concrete cause and only a recovery action that can still help. The
// transport boundary redacts the caller token again.
func logReadDiagnostic(workerID string, runID int64, cause error, recovery string) error {
	return errors.New(github.SummarizeDiagnostic(fmt.Sprintf(
		"Worker log read failed (worker %s run %d): %v. Recovery: %s", workerID, runID, cause, recovery)))
}
