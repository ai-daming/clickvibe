package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// artifactPut retains one regular file from the calling Worker's own
// registered worktree under the managed run-log artifact store. It is a
// task-authenticated Worker operation: identity comes from the signed
// request, the path is the only payload, and the daemon performs the local
// copy so no content ever crosses the bounded IPC. Both failed and
// successful turns can retain: recording verification evidence is not a
// precondition.
func (m *Manager) artifactPut(ctx context.Context, taskID string, req Request) (Response, error) {
	actorID, ok := ctx.Value(workerIdentityKey{}).(string)
	if !ok {
		return Response{}, errors.New("Worker artifact retention: invalid authenticated request")
	}
	if req.Path == "" {
		return Response{}, errors.New("Worker artifact retention: --path is required")
	}
	if !runlog.ValidArtifactName(req.Name) {
		return Response{}, errors.New("Worker artifact retention: --name must be a safe artifact file name")
	}
	task, err := m.opts.Store.Task(ctx, taskID)
	if err != nil {
		return Response{}, fmt.Errorf("Worker artifact retention: load task: %w", err)
	}
	if task.State != store.Running && task.State != store.NeedsInput {
		return Response{}, errors.New("Worker artifact retention: task is not accepting Worker artifacts")
	}
	// Retention binds the artifact to the exact producing turn. A Worker
	// whose turn already finished must not mint new turn-scoped evidence.
	turn, err := m.opts.Store.ActiveActorTurn(ctx, taskID, actorID)
	if err != nil {
		return Response{}, errors.New("Worker artifact retention: authenticated Worker has no active turn in this task; retain before finishing")
	}
	actor, err := m.opts.Store.Actor(ctx, taskID, actorID)
	if err != nil || actor.Role != "worker" || actor.State != store.ActorRunning {
		return Response{}, errors.New("Worker artifact retention: authenticated Worker has no active registration in this task")
	}
	worktree := actor.WorktreePath
	if worktree == "" {
		return Response{}, errors.New("Worker artifact retention: Worker worktree is unavailable")
	}
	canonical, err := filepath.EvalSymlinks(worktree)
	if err != nil || canonical != worktree {
		return Response{}, errors.New("Worker artifact retention: Worker worktree is unavailable or redirected")
	}
	if marker, err := os.Lstat(filepath.Join(canonical, ".git")); err != nil || !marker.Mode().IsRegular() {
		return Response{}, errors.New("Worker artifact retention: Worker linked-worktree metadata is unavailable")
	}
	rel, err := artifactWorktreeRel(worktree, req.Path)
	if err != nil {
		return Response{}, err
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return Response{}, fmt.Errorf("Worker artifact retention: open worktree: %w", err)
	}
	defer root.Close()
	// O_NONBLOCK keeps a worktree FIFO from blocking the open until a
	// writer appears; the regular-file check below rejects it instead.
	src, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return Response{}, fmt.Errorf("Worker artifact retention: artifact source is unavailable inside this Worker's worktree")
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return Response{}, fmt.Errorf("Worker artifact retention: stat artifact source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return Response{}, errors.New("Worker artifact retention: artifact source must be a regular file")
	}
	if info.Size() > runlog.MaxArtifactBytes {
		return Response{}, errors.New("Worker artifact retention: artifact source exceeds the retained size limit")
	}
	ref, err := runlog.RetainArtifact(m.opts.LogRoot, task, actorID, turn.ID, req.Name, src)
	if err != nil {
		return Response{}, err
	}
	return Response{Artifact: &ArtifactResult{Reference: ref.String(), Size: ref.Size}}, nil
}

// artifactWorktreeRel resolves the requested path to a worktree-relative
// location. Absolute paths must already live inside this Worker's own
// registered worktree, and the result can never traverse out of it, so
// retention cannot proxy reads to private runtime files or other tasks.
func artifactWorktreeRel(worktree, path string) (string, error) {
	clean := filepath.Clean(path)
	if filepath.IsLocal(clean) {
		return clean, nil
	}
	if !filepath.IsAbs(clean) {
		return "", errors.New("Worker artifact retention: artifact path must stay inside this Worker's registered worktree")
	}
	rel, err := filepath.Rel(worktree, clean)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return "", errors.New("Worker artifact retention: artifact path must stay inside this Worker's registered worktree")
	}
	return rel, nil
}

// artifactGet performs the Lead-authorized on-demand bounded range read of
// one managed entry. Resolution is entry-level (existence, file type and
// recorded size); no content is read or transferred beyond the requested
// bounded range, and a reference from another task is refused.
func (m *Manager) artifactGet(ctx context.Context, taskID string, req Request) (Response, error) {
	ref, ok := runlog.ParseArtifactRef(req.Ref)
	if !ok {
		return Response{}, errors.New("Worker artifact read: reference is not a managed artifact reference; legacy artifact_index values are not readable")
	}
	if ref.TaskID != taskID {
		return Response{}, errors.New("Worker artifact read: reference belongs to another task")
	}
	task, err := m.opts.Store.Task(ctx, taskID)
	if err != nil {
		return Response{}, fmt.Errorf("Worker artifact read: load task: %w", err)
	}
	data, more, err := runlog.ReadArtifactRange(m.opts.LogRoot, task, ref, req.Offset, req.Length)
	if err != nil {
		return Response{}, err
	}
	resp := Response{ArtifactData: data}
	if more {
		resp.LogNotice = fmt.Sprintf("Managed artifact continues at --offset %d (bounded reads: at most %d bytes per request).",
			req.Offset+int64(len(data)), runlog.MaxArtifactReadLength)
	}
	return resp, nil
}

// artifacts lists the bounded page of managed artifacts retained by one
// exact run of this task: the continuation for a truncated wake page. It is
// Lead-authorized and task-authenticated like the exact log read: the run
// must exist in this task and belong to the named Worker, and the listing is
// scoped to this task's managed artifact directory, so entries of another
// task are never discoverable or readable through it.
func (m *Manager) artifacts(ctx context.Context, taskID string, req Request) (Response, error) {
	if req.TurnID <= 0 {
		return Response{}, errors.New("Worker artifact listing: --run-id with the exact run_id from the result payload is required")
	}
	if req.Offset < 0 {
		return Response{}, errors.New("Worker artifact listing: --offset must not be negative")
	}
	task, err := m.opts.Store.Task(ctx, taskID)
	if err != nil {
		return Response{}, fmt.Errorf("Worker artifact listing: load task: %w", err)
	}
	run, err := m.opts.Store.Run(ctx, taskID, req.TurnID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return Response{}, artifactsDiagnostic(req.WorkerID, req.TurnID,
				errors.New("run is not part of this task"),
				"use the run_id from the Worker result payload; cv-worker status "+req.WorkerID+" shows the current run")
		}
		return Response{}, artifactsDiagnostic(req.WorkerID, req.TurnID, err,
			"retry the bounded read once, or continue without this evidence")
	}
	if run.ActorID != req.WorkerID {
		return Response{}, artifactsDiagnostic(req.WorkerID, req.TurnID,
			fmt.Errorf("run belongs to worker %s in this task", run.ActorID),
			"list only this task's runs with the owning worker id")
	}
	refs, more, err := runlog.ListArtifacts(m.opts.LogRoot, task, req.WorkerID, req.TurnID, int(req.Offset), runlog.MaxArtifactListEntries)
	if err != nil {
		return Response{}, artifactsDiagnostic(req.WorkerID, req.TurnID, err,
			"retry the bounded read once, or continue without this evidence")
	}
	list := make([]listedArtifact, 0, len(refs))
	for _, ref := range refs {
		list = append(list, listedArtifact{Reference: ref.String(), Name: ref.Name, Size: ref.Size})
	}
	data, err := json.Marshal(list)
	if err != nil {
		return Response{}, errors.New("Worker artifact listing: encode listing failed")
	}
	resp := Response{ArtifactData: data}
	if more {
		resp.LogNotice = fmt.Sprintf("Managed artifacts continue at --offset %d (bounded pages: at most %d entries per request).",
			int(req.Offset)+len(refs), runlog.MaxArtifactListEntries)
	}
	return resp, nil
}

// listedArtifact is one entry of the Lead-facing exact-run listing.
type listedArtifact struct {
	Reference string `json:"reference"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
}

// artifactsDiagnostic renders a failed exact-run artifact listing as one
// bounded, secret-redacted line naming the phase, the exact run reference,
// the concrete cause and only a recovery action that can still help.
func artifactsDiagnostic(workerID string, runID int64, cause error, recovery string) error {
	return errors.New(github.SummarizeDiagnostic(fmt.Sprintf(
		"Worker artifact listing failed (worker %s run %d): %v. Recovery: %s", workerID, runID, cause, recovery)))
}
