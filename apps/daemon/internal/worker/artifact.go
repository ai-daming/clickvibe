package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
		return Response{}, artifactSourceOpenDiagnostic(rel, err)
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
		return Response{}, artifactPublicationDiagnostic(req.Name, turn.ID, err)
	}
	return Response{Artifact: &ArtifactResult{Reference: ref.String(), Size: ref.Size}}, nil
}

// artifactSourceOpenDiagnostic renders a failed source open as one bounded,
// secret-redacted single line naming the phase, the requested path and the
// actual distinguishable cause: a not-found source is separate from any
// other open failure, and both keep the worktree boundary in the message so
// the recovery action can only ever point inside the Worker's own worktree.
func artifactSourceOpenDiagnostic(rel string, err error) error {
	cause, recovery := "cannot be opened inside this Worker's worktree",
		"restore the file inside this Worker's worktree, then retry with a new request id"
	if errors.Is(err, os.ErrNotExist) {
		cause = "does not exist inside this Worker's worktree"
		recovery = "check --path against the worktree root, then retry with a new request id"
	}
	return errors.New(github.SummarizeDiagnostic(fmt.Sprintf(
		"Worker artifact retention failed (phase source open, path %s): source %s: %v. Recovery: %s",
		rel, cause, err, recovery)))
}

// artifactPublicationDiagnostic renders a refused or failed managed
// publication as one bounded, secret-redacted single line naming the phase
// and the managed name. Only a recovery action valid for the detected
// condition is offered: a conflict against a completed entry gets the
// rename-or-cite recovery (the collision lives in the Worker's own turn
// slot, so the name is the actionable identity and the runlog error keeps
// the full reference for bounded rendering), an unpublishable entry gets
// the cannot-replace recovery, and every other publication failure gets the
// fresh-request-id recovery of a durable failure — the journal replays the
// same request id verbatim, so only a new id can make progress.
func artifactPublicationDiagnostic(name string, turnID int64, err error) error {
	recovery := "check worker status, then retry with a new request id"
	line := err.Error()
	line = strings.TrimPrefix(line, "runlog: ")
	line = strings.TrimSuffix(line, ": "+runlog.ErrArtifactNameRetained.Error())
	line = strings.TrimSuffix(line, ": "+runlog.ErrArtifactEntryNotPublishable.Error())
	switch {
	case errors.Is(err, runlog.ErrArtifactNameRetained):
		recovery = "choose a new --name, or keep citing the existing reference from the first retention"
		line = fmt.Sprintf("name %q is already retained in run %d with a different completed entry", name, turnID)
	case errors.Is(err, runlog.ErrArtifactEntryNotPublishable):
		recovery = "choose a different --name; the existing entry cannot be replaced"
		line = fmt.Sprintf("name %q cannot be retained over the existing non-regular entry in run %d", name, turnID)
	}
	return errors.New(github.SummarizeDiagnostic(fmt.Sprintf(
		"Worker artifact retention failed (phase managed publication): %s. Recovery: %s", line, recovery)))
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
		return Response{}, artifactReadDiagnostic(ref, err)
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
		cause, recovery := err, "retry the bounded read once, or continue without this evidence"
		var rootErr *runlog.ArtifactRootError
		if errors.As(err, &rootErr) {
			// The classified root-unavailable condition: the listing itself
			// cannot succeed until access is restored, so only the root
			// recovery is valid — never a retry against the same root.
			cause, recovery = errors.New(rootErr.Detail),
				"restore the log root with its owner, or continue without this evidence"
		}
		return Response{}, artifactsDiagnostic(req.WorkerID, req.TurnID, cause, recovery)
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

// artifactReadDiagnostic renders a failed direct artifact-get as one
// bounded, secret-redacted single line naming the phase, the entry identity
// (worker, run and name — the distinguishing segments of the reference
// inside this authenticated task) and the concrete cause. Recovery is valid
// only for the detected class: an unavailable log root gets the restore-or-
// leave-missing recovery of the root itself — never a listing of the same
// closed root and never a retry — a missing entry gets the runnable exact-run
// listing command with ref.WorkerID, an invalid offset gets the corrected
// range guidance, a permanently unusable entry is left as missing evidence,
// and only a wrapped concrete I/O failure — the one known-transient class —
// suggests a retry.
func artifactReadDiagnostic(ref runlog.ArtifactRef, cause error) error {
	recovery := "retry the bounded read once" // wrapped concrete I/O failure
	line := cause.Error()
	entry := ref.Name
	line = strings.TrimPrefix(line, "runlog: ")
	line = strings.TrimPrefix(line, "managed artifact read of ")
	line = strings.TrimPrefix(line, ref.String()+" ")
	line = strings.TrimPrefix(line, ref.String()+": ")
	line = strings.TrimSuffix(line, ": "+runlog.ErrArtifactOffsetInvalid.Error())
	line = strings.TrimSuffix(line, ": "+runlog.ErrArtifactEntryUnusable.Error())
	var rootErr *runlog.ArtifactRootError
	if errors.As(cause, &rootErr) {
		// The classified root-unavailable condition: the evidence stays
		// missing, and the bounded path-free root detail replaces the
		// wrapped text because no listing of the same root can help and no
		// retry succeeds while the root stays closed.
		line, recovery = rootErr.Detail,
			"restore the log root with its owner, or keep the evidence missing"
		// A large but valid entry identity must not crowd the recovery out
		// of the bounded summary: the name renders within the budget the
		// other segments leave, so the recovery always stays visible.
		entry = boundedArtifactIdentity(ref, line, recovery)
	} else {
		switch {
		case errors.Is(cause, runlog.ErrArtifactEntryMissing):
			recovery = "cv-worker artifacts " + ref.WorkerID + " --run-id " +
				strconv.FormatInt(ref.TurnID, 10) + " lists surviving entries"
		case errors.Is(cause, runlog.ErrArtifactOffsetInvalid):
			recovery = "read a range with a non-negative offset below the retained size"
		case errors.Is(cause, runlog.ErrArtifactEntryUnusable):
			recovery = "treat the entry as missing evidence"
		}
	}
	return errors.New(github.SummarizeDiagnostic(fmt.Sprintf(
		"Worker artifact read failed (worker %s run %d entry %s): %s. Recovery: %s",
		ref.WorkerID, ref.TurnID, entry, line, recovery)))
}

// artifactDiagnosticRunes mirrors the bounded summary limit of
// github.SummarizeDiagnostic so a large valid entry identity is cut here,
// deterministically, instead of pushing the recovery action past the bound.
const artifactDiagnosticRunes = 240

// boundedArtifactIdentity renders the entry name within the budget the
// other diagnostic segments leave, with an ellipsis marker when cut, so
// phase, cause and recovery always stay inside the summary bound. Identities
// too degenerate for any budget fall through to the summary's own bound.
func boundedArtifactIdentity(ref runlog.ArtifactRef, line, recovery string) string {
	prefix := fmt.Sprintf("Worker artifact read failed (worker %s run %d entry ", ref.WorkerID, ref.TurnID)
	suffix := "): " + line + ". Recovery: " + recovery
	budget := artifactDiagnosticRunes - len([]rune(prefix)) - len([]rune(suffix)) - 1 // the marker
	name := []rune(ref.Name)
	if budget <= 0 || len(name) <= budget {
		return ref.Name
	}
	return string(name[:budget]) + "…"
}

// artifactsDiagnostic renders a failed exact-run artifact listing as one
// bounded, secret-redacted line naming the phase, the exact run reference,
// the concrete cause and only a recovery action that can still help.
func artifactsDiagnostic(workerID string, runID int64, cause error, recovery string) error {
	return errors.New(github.SummarizeDiagnostic(fmt.Sprintf(
		"Worker artifact listing failed (worker %s run %d): %v. Recovery: %s", workerID, runID, cause, recovery)))
}
