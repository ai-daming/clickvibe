package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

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
