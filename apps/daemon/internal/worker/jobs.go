package worker

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/budget"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/google/uuid"
)

type job struct {
	lease  *leadLease
	files  []string
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

func (j *job) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-j.done:
		return j.err
	}
}

func (m *Manager) start(lease *leadLease, req Request) (_ *job, _ store.Run, err error) {
	if strings.TrimSpace(req.Prompt) == "" || len(req.Prompt) > maxTaskFileBytes {
		return nil, store.Run{}, errors.New("nonempty worker prompt up to 4 MiB is required")
	}
	if req.Op != "resume" && (strings.TrimSpace(req.Label) == "" || len(req.Label) > 512) {
		return nil, store.Run{}, errors.New("nonempty worker label up to 512 bytes is required")
	}

	// Release admission after the run is durably recorded, so simultaneous
	// requests cannot exceed the per-task call budget.
	lease.admit.Lock()
	defer lease.admit.Unlock()
	ctx := lease.ctx
	task, err := m.opts.Store.Task(ctx, lease.task.ID)
	if err != nil {
		return nil, store.Run{}, err
	}
	repo := lease.repo
	if m.opts.ResolveRepo != nil {
		repo, err = m.opts.ResolveRepo(ctx, task.Repo)
		if err != nil {
			return nil, store.Run{}, err
		}
	}
	runs, err := m.opts.Store.Runs(ctx, task.ID, false)
	if err != nil {
		return nil, store.Run{}, err
	}
	calls := 0
	var prior *store.Run
	for _, run := range runs {
		if run.Role != "worker" {
			continue
		}
		if !run.StartedAt.Before(task.BudgetStartedAt) {
			calls++
		}
		if req.Op == "resume" && (run.SessionID == req.Session || run.WorkspaceID == req.Session) && req.Session != "" {
			candidate := run
			prior = &candidate
		}
	}
	files, err := canonicalTargets(req.Files)
	if err != nil {
		return nil, store.Run{}, err
	}
	role := repo.Roles.Worker
	record := store.Run{
		TaskID: task.ID, Role: "worker", ParentRunID: &lease.parentID,
		Label: strings.TrimSpace(req.Label), TargetFiles: files, Attempt: 1, WorkspaceID: uuid.NewString(),
	}
	record.SessionID = record.WorkspaceID
	if req.Op == "resume" {
		if prior == nil || prior.WorkspaceID == "" || prior.WorkspaceBaseSHA == "" || prior.SessionID == "" {
			return nil, store.Run{}, errors.New("worker session has no resumable worktree for this task")
		}
		if active(prior.Status) {
			return nil, store.Run{}, fmt.Errorf("worker run %d is still active", prior.ID)
		}
		record.Label, record.TargetFiles, record.Attempt = prior.Label, prior.TargetFiles, prior.Attempt+1
		record.SessionID, record.WorkspaceID, record.ResumedFrom = prior.SessionID, prior.WorkspaceID, &prior.ID
		role = config.Role{Model: prior.Model, Backend: prior.Backend}
	}
	record.Backend, record.Model = role.Backend, role.Model
	limit := repo.MaxWorkerCallsPerTask
	if limit <= 0 {
		limit = 15
	}
	if calls >= limit {
		budget.Trip(ctx, budget.ErrWorkerCalls)
		return nil, store.Run{}, budget.ErrWorkerCalls
	}

	j, err := m.reserve(lease, record.TargetFiles, max(repo.MaxWorkersPerTask, 1))
	if err != nil {
		return nil, store.Run{}, err
	}
	defer func() {
		if err != nil {
			m.release(j, 0)
		}
	}()
	ws, err := m.prepare(j.ctx, lease, record.WorkspaceID, prior)
	if err != nil {
		return nil, store.Run{}, err
	}
	record.WorkspaceBaseSHA = ws.BaseSHA
	w, err := runlog.Open(j.ctx, m.opts.Store, m.opts.LogRoot, task, record, req.Prompt)
	if err != nil {
		return nil, store.Run{}, err
	}
	run := w.Run
	m.mu.Lock()
	m.jobs[run.ID] = j
	m.mu.Unlock()
	reqAgent := runner.AgentRequest{
		Role: role, WorkDir: ws.Dir,
		SessionDir: filepath.Join(m.opts.LogRoot, "sessions", task.ID, record.WorkspaceID),
		SessionID:  record.SessionID, Resume: prior != nil,
		Prompt: promptForWorker(req.Prompt, task.Steering, record.TargetFiles),
	}
	go m.execute(j, w, run, ws, reqAgent)
	return j, run, nil
}

func (m *Manager) reserve(lease *leadLease, files []string, limit int) (*job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if lease.closing || m.closing || lease.ctx.Err() != nil {
		return nil, errors.New("Lead is no longer accepting workers")
	}
	if len(lease.active) >= limit {
		return nil, fmt.Errorf("worker concurrency limit reached (%d/%d)", len(lease.active), limit)
	}
	for current := range lease.active {
		if overlaps(files, current.files) {
			return nil, errors.New("target files overlap an active worker; wait or choose disjoint files")
		}
	}
	ctx, cancel := context.WithCancel(lease.ctx)
	j := &job{lease: lease, files: files, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	lease.active[j] = struct{}{}
	lease.work.Add(1)
	return j, nil
}

func (m *Manager) release(j *job, id int64) {
	j.cancel()
	m.mu.Lock()
	delete(m.jobs, id)
	delete(j.lease.active, j)
	close(j.done)
	j.lease.work.Done()
	m.mu.Unlock()
}

func (m *Manager) prepare(ctx context.Context, lease *leadLease, name string, prior *store.Run) (runner.Workspace, error) {
	lease.workspace.Lock()
	defer lease.workspace.Unlock()
	if prior == nil {
		return m.opts.Worktrees.CreateSubtask(ctx, lease.ws, name)
	}
	if prior.Status == "done" {
		return m.opts.Worktrees.ResumeSubtask(ctx, lease.ws, name)
	}
	ws, found, err := m.opts.Worktrees.ReopenSubtask(ctx, lease.ws, name, prior.WorkspaceBaseSHA)
	if err != nil {
		return runner.Workspace{}, err
	}
	if !found {
		return runner.Workspace{}, errors.New("retained worker worktree is missing")
	}
	return ws, nil
}

func (m *Manager) execute(j *job, writer *runlog.Writer, run store.Run, ws runner.Workspace, request runner.AgentRequest) {
	defer m.release(j, run.ID)
	ctx := j.ctx
	res, agentErr := m.opts.Agent.Run(ctx, request, runner.Hooks{
		Started: func(pid int, marker string) error { return m.opts.Store.SetProcess(ctx, run.ID, pid, marker) },
		Session: func(id string) error { return m.opts.Store.SetRunSession(ctx, run.ID, id) },
		Trace:   func(event runlog.Entry) error { return writer.Trace(ctx, event) },
	})
	finalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	changed, diffErr := changedFiles(finalCtx, ws)
	run.ChangedFiles = changed
	workErr := errors.Join(agentErr, diffErr)
	var finished bool
	if workErr == nil && ctx.Err() == nil {
		workErr = m.integrate(ctx, j.lease, ws, run.ChangedFiles, run.TargetFiles)
		finished = workErr == nil
	}
	if res.SessionID != "" {
		run.SessionID = res.SessionID
	} else if persisted, err := m.opts.Store.Run(finalCtx, run.TaskID, run.ID); err == nil {
		run.SessionID = persisted.SessionID
	}
	run.TokensIn, run.TokensOut = res.Usage.In, res.Usage.Out
	switch {
	case ctx.Err() != nil && !finished:
		run.Status, run.Summary = "stopped", "worker stopped; worktree retained"
	case workErr != nil:
		run.Status, run.Summary = "failed", compactSummary(workErr.Error())
	default:
		run.Status, run.Summary = "done", compactSummary(res.Text)
		if run.Summary == "" {
			run.Summary = fmt.Sprintf("completed with %d changed files", len(run.ChangedFiles))
		}
	}
	j.err = writer.Finish(finalCtx, run)
}

func (m *Manager) integrate(ctx context.Context, lease *leadLease, ws runner.Workspace, changed, targets []string) error {
	if err := validateChanges(changed, targets); err != nil {
		return err
	}
	if _, err := m.opts.Worktrees.Commit(ctx, ws); err != nil {
		if errors.Is(err, runner.ErrNoChanges) {
			return nil
		}
		return err
	}
	lease.workspace.Lock()
	defer lease.workspace.Unlock()
	return m.opts.Worktrees.Integrate(ctx, lease.ws, ws)
}

func promptForWorker(raw string, steering, files []string) string {
	var supporting []string
	if len(steering) > 0 {
		supporting = append(supporting, "Current task steering:\n- "+strings.Join(steering, "\n- "))
	}
	if len(files) > 0 {
		supporting = append(supporting, "Assigned file boundaries:\n- "+strings.Join(files, "\n- "))
	}
	supporting = append(supporting, "Implement only this worker assignment inside the provided checkout. Run targeted checks and report the result briefly. The daemon owns GitHub writes and publication.")
	return raw + "\n\n" + strings.Join(supporting, "\n\n")
}

func compactSummary(s string) string {
	oneLine := []rune(strings.Join(strings.Fields(s), " "))
	if len(oneLine) > 400 {
		return string(oneLine[:399]) + "…"
	}
	return string(oneLine)
}
