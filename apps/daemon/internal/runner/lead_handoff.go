package runner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// leadCheckpoint is the small private durable record a detached Lead run
// leaves behind so a restarted daemon can re-attach to its live controller
// without repeating remote discovery, worktree preparation or setup. It
// deliberately stores no GitHub data and no model prompt copy: only the
// workspace identity and the worktree HEAD captured before the controller
// started.
type leadCheckpoint struct {
	Workspace Workspace `json:"workspace"`
	Before    string    `json:"before"`
	// CleanDetach records whether the handing-off daemon had already
	// settled all outbound delivery when it detached. It is only true when
	// the controller acknowledged its quiesce and the context cause was
	// ErrHotDetach; a fresh checkpoint is always false, so a hard daemon
	// crash replays as unclean and can refuse to redeliver pending
	// messages.
	CleanDetach bool `json:"clean_detach,omitempty"`
}

// leadCheckpointPath resolves the checkpoint file for a task: a hashed
// TaskID filename directly under the log root, so no task identity leaks
// into the file name while the location stays deterministic across daemons.
func leadCheckpointPath(root, taskID string) (path, name string, err error) {
	if root == "" || taskID == "" {
		return "", "", errors.New("runner: lead checkpoint requires a log root and a task identity")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(taskID))
	name = "lead-checkpoint-" + hex.EncodeToString(sum[:]) + ".json"
	return filepath.Join(abs, name), name, nil
}

// writeLeadCheckpoint atomically persists the checkpoint: a same-directory
// temporary file is written, synced and renamed over the final name. A
// missing log root is created with mode 0700.
func writeLeadCheckpoint(root, taskID string, ws Workspace, before string, cleanDetach bool) (string, error) {
	path, name, err := leadCheckpointPath(root, taskID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	scope, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer scope.Close()
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	tmp := name + "." + hex.EncodeToString(rnd[:]) + ".tmp"
	file, err := scope.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	encErr := json.NewEncoder(file).Encode(leadCheckpoint{Workspace: ws, Before: before, CleanDetach: cleanDetach})
	syncErr := file.Sync()
	closeErr := file.Close()
	if encErr != nil || syncErr != nil || closeErr != nil {
		_ = scope.Remove(tmp)
		return "", errors.Join(encErr, syncErr, closeErr)
	}
	if err := scope.Rename(tmp, name); err != nil {
		_ = scope.Remove(tmp)
		return "", err
	}
	return path, nil
}

// readLeadCheckpoint loads and validates the checkpoint of a task.
func readLeadCheckpoint(root, taskID string) (leadCheckpoint, string, error) {
	path, name, err := leadCheckpointPath(root, taskID)
	if err != nil {
		return leadCheckpoint{}, "", err
	}
	scope, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return leadCheckpoint{}, "", err
	}
	defer scope.Close()
	data, err := scope.ReadFile(name)
	if err != nil {
		return leadCheckpoint{}, "", err
	}
	var ck leadCheckpoint
	if err := json.Unmarshal(data, &ck); err != nil {
		return leadCheckpoint{}, "", fmt.Errorf("runner: lead checkpoint %s is corrupt: %w", name, err)
	}
	if ck.Workspace.Dir == "" || ck.Workspace.Branch == "" || ck.Before == "" {
		return leadCheckpoint{}, "", fmt.Errorf("runner: lead checkpoint %s is incomplete", name)
	}
	return ck, path, nil
}

// removeLeadCheckpoint drops a served checkpoint. Best-effort: a leftover
// file only reserves a hashed name and cannot resurrect anything on its own.
func removeLeadCheckpoint(path string) {
	if path == "" {
		return
	}
	scope, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return
	}
	defer scope.Close()
	_ = scope.Remove(filepath.Base(path))
}

// ResumeActors re-attaches this daemon to the shim processes left running by
// a previous daemon for the given task and continues the shared Lead control
// phase on the checkpointed workspace. No remote GetIssue, Prepare, setup or
// worktree reset runs: the controller attaches to the persisted actors
// through the adopted metas and notifies ready exactly once after its
// initialization and adoption attach completed. Early validation failures
// notify ready with the error and leave every existing engine state
// untouched. On a clean controller completion the remaining phases are
// delegated to the ordinary engine loop; a parked outcome never starts
// another Lead.
func (e *Engine) ResumeActors(ctx context.Context, task store.Task, metas []shim.Meta, ready func(error)) error {
	notify := func(err error) {
		if ready != nil {
			ready(err)
		}
	}
	if task.ID == "" || task.Repo == "" {
		err := errors.New("runner: resume requires a task identity")
		notify(err)
		return err
	}
	adopted := make(map[string]shim.Meta, len(metas))
	for _, meta := range metas {
		if meta.ActorID == "" || meta.TaskID != task.ID {
			err := fmt.Errorf("runner: adopted shim %q does not belong to task %s", meta.ActorID, task.ID)
			notify(err)
			return err
		}
		if _, dup := adopted[meta.ActorID]; dup {
			err := fmt.Errorf("runner: duplicate adopted shim for actor %s", meta.ActorID)
			notify(err)
			return err
		}
		adopted[meta.ActorID] = meta
	}
	// Rejecting a resume of a merged or cancelled task is pure input
	// validation: it runs before any checkpoint or session plumbing is
	// touched so a stale trigger fails fast with a state-specific error.
	if task.State != store.Running && task.State != store.NeedsInput {
		err := fmt.Errorf("runner: resume requires a running or parked task, state is %q", task.State)
		notify(err)
		return err
	}
	ck, ckPath, err := readLeadCheckpoint(e.LogRoot, task.ID)
	if err != nil {
		err = fmt.Errorf("load lead checkpoint: %w", err)
		notify(err)
		return err
	}
	clean := ck.CleanDetach
	repo, err := e.ResolveRepo(ctx, task.Repo)
	if err != nil {
		err = fmt.Errorf("resolve repo: %w", err)
		notify(err)
		return err
	}
	if err := e.validateLeadResumeWorkspace(ctx, repo, ck.Workspace, task.Branch); err != nil {
		err = fmt.Errorf("resume workspace: %w", err)
		notify(err)
		return err
	}
	if e.Detached == nil {
		err := errors.New("runner: resume requires detached session support")
		notify(err)
		return err
	}
	if e.Detached.Attach == nil {
		err := errors.New("runner: resume requires a detached session attach function")
		notify(err)
		return err
	}
	// The resumed control phase starts from a clean slate: rewrite the
	// checkpoint as an unclean replay before any controller is launched, so
	// a crash of this daemon mid-resume can never look like a clean detach.
	if ckPath, err = writeLeadCheckpoint(e.LogRoot, task.ID, ck.Workspace, ck.Before, false); err != nil {
		err = fmt.Errorf("persist lead checkpoint: %w", err)
		notify(err)
		return err
	}
	if err := e.controlLead(ctx, &task, repo, discovery.Issue{}, ck.Workspace, ck.Before,
		merge.PullRequest{}, e.Detached, adopted, ready, ckPath, !clean); err != nil {
		// A parked outcome is a normal terminal state at this boundary: the
		// task stays parked for the queue and the remaining phases run on
		// the ordinary engine loop after a later resume, so it is not an
		// error for callers.
		if errors.Is(err, errTaskParked) {
			return nil
		}
		return err
	}
	// A parked outcome returns errTaskParked above and is never re-led. The
	// remaining review/merge phases continue through the ordinary loop.
	return e.Run(ctx, task)
}

// validateLeadResumeWorkspace verifies the checkpointed workspace through
// local Git validation only, and that it still matches the recorded issue
// branch, before anything re-attaches to it.
func (e *Engine) validateLeadResumeWorkspace(ctx context.Context, repo config.Repo, ws Workspace, branch string) error {
	if branch == "" || ws.Branch != branch {
		return fmt.Errorf("workspace branch %q does not match the recorded issue branch %q", ws.Branch, branch)
	}
	if w, ok := e.Worktrees.(*Worktrees); ok {
		return w.validateWorkspace(ctx, &repo, ws)
	}
	if ws.Dir == "" {
		return errors.New("runner: workspace dir is empty")
	}
	return nil
}
