package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type Options struct {
	Store       *store.Store
	LogRoot     string
	Agent       runner.AgentRunner
	Worktrees   *runner.Worktrees
	ResolveRepo func(context.Context, string) (config.Repo, error)
	Executable  string
}

type leadLease struct {
	task        store.Task
	repo        config.Repo
	ws          runner.Workspace
	parentID    int64
	token       string
	endpoint    string
	ctx         context.Context
	cancel      context.CancelFunc
	mailboxDone chan struct{}
	mailboxErr  error

	// admit couples the durable budget check to run creation. workspace
	// serializes operations that touch the Lead worktree.
	admit     sync.Mutex
	workspace sync.Mutex

	// active and closing are guarded by Manager.mu. work tracks both
	// reserved starts and children that have already received a run ID.
	active     map[*job]struct{}
	closing    bool
	hadWork    bool
	work       sync.WaitGroup
	cleanup    sync.Once
	cleanupErr error
}

type Manager struct {
	opts Options
	dir  string
	done chan struct{}

	mu       sync.Mutex
	closing  bool
	leases   map[string]*leadLease
	tasks    map[string]*leadLease
	jobs     map[int64]*job
	closeErr error
}

// Listen prepares a private worker directory. The helper symlink points at
// the same daemon binary and uses its cv-worker alias.
func Listen(ctx context.Context, opts Options) (*Manager, error) {
	if opts.Store == nil || opts.Agent == nil || opts.Worktrees == nil || opts.LogRoot == "" {
		return nil, errors.New("worker: store, runner, worktrees and log root are required")
	}
	logRoot, err := filepath.Abs(opts.LogRoot)
	if err != nil {
		return nil, err
	}
	opts.LogRoot = logRoot
	exe := opts.Executable
	if exe == "" {
		exe, err = os.Executable()
		if err != nil {
			return nil, err
		}
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("/tmp", "cv-worker-")
	if err != nil {
		return nil, err
	}
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	dir = canonical
	if err := os.Symlink(exe, filepath.Join(dir, "cv-worker")); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	m := &Manager{
		opts: opts, dir: dir, done: make(chan struct{}),
		leases: make(map[string]*leadLease), tasks: make(map[string]*leadLease), jobs: make(map[int64]*job),
	}
	go func() {
		select {
		case <-ctx.Done():
			_ = m.Close()
		case <-m.done:
		}
	}()
	return m, nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		<-m.done
		return m.closeErr
	}
	m.closing = true
	leases := make([]*leadLease, 0, len(m.tasks))
	for _, lease := range m.tasks {
		leases = append(leases, lease)
	}
	m.mu.Unlock()

	for _, lease := range leases {
		lease.cancel()
	}
	for _, lease := range leases {
		m.closeErr = errors.Join(m.closeErr, m.closeLease(lease))
	}
	m.closeErr = errors.Join(m.closeErr, os.RemoveAll(m.dir))
	close(m.done)
	return m.closeErr
}

func (m *Manager) LeadEnvironment(ctx context.Context, task store.Task, repo config.Repo, workspace runner.Workspace, run store.Run) (map[string]string, func() error, error) {
	if task.ID == "" || run.ID <= 0 || run.TaskID != task.ID || run.Role != "lead" {
		return nil, nil, errors.New("worker: invalid Lead run identity")
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, nil, err
	}
	token := hex.EncodeToString(raw[:])
	root := workspace.WorkerRoot()
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, nil, err
	}
	if canonical, err := filepath.EvalSymlinks(root); err != nil || canonical != root {
		return nil, nil, errors.New("worker: the task worker root must be a canonical directory")
	}
	endpoint, err := os.MkdirTemp(root, "lead-")
	if err != nil {
		return nil, nil, err
	}
	leaseCtx, cancel := context.WithCancel(ctx)
	lease := &leadLease{
		task: task, repo: repo, ws: workspace, parentID: run.ID, token: token, endpoint: endpoint, ctx: leaseCtx, cancel: cancel,
		active: make(map[*job]struct{}), mailboxDone: make(chan struct{}),
	}
	m.mu.Lock()
	if m.closing || m.tasks[task.ID] != nil || ctx.Err() != nil {
		m.mu.Unlock()
		cancel()
		_ = os.RemoveAll(endpoint)
		return nil, nil, errors.New("worker: Lead registration unavailable")
	}
	m.leases[token], m.tasks[task.ID] = lease, lease
	m.mu.Unlock()
	go func() {
		defer close(lease.mailboxDone)
		lease.mailboxErr = serveMailbox(leaseCtx, endpoint, token, m.dispatch)
		if lease.mailboxErr != nil {
			lease.cancel()
		}
	}()
	env := map[string]string{
		"CLICKVIBE_TASK_ID":       task.ID,
		"CLICKVIBE_PARENT_RUN_ID": strconv.FormatInt(run.ID, 10),
		"CLICKVIBE_WORKTREE":      workspace.Dir,
		"CLICKVIBE_REPO":          task.Repo,
		"CLICKVIBE_WORKER_ROOT":   root,
		envEndpoint:               endpoint,
		envToken:                  token,
		"PATH":                    m.dir,
	}
	if path := os.Getenv("PATH"); path != "" {
		env["PATH"] += string(os.PathListSeparator) + path
	}
	return env, func() error {
		err := m.closeLease(lease)
		if lease.hadWork {
			return errors.Join(err, errors.New("Lead exited while workers were still active; outstanding workers stopped"))
		}
		return err
	}, nil
}

func (m *Manager) closeLease(lease *leadLease) error {
	lease.cleanup.Do(func() {
		m.mu.Lock()
		lease.closing = true
		lease.hadWork = len(lease.active) != 0
		delete(m.leases, lease.token)
		m.mu.Unlock()

		lease.cancel()
		<-lease.mailboxDone
		lease.work.Wait()
		lease.cleanupErr = errors.Join(lease.mailboxErr, os.RemoveAll(lease.endpoint))
		m.mu.Lock()
		delete(m.tasks, lease.task.ID)
		m.mu.Unlock()
	})
	return lease.cleanupErr
}

func (m *Manager) dispatch(ctx context.Context, token string, req Request) (Response, error) {
	m.mu.Lock()
	lease := m.leases[token]
	m.mu.Unlock()
	if lease == nil {
		return Response{}, errUnauthorized
	}
	if req.Op == "run" || req.Op == "start" || req.Op == "resume" {
		j, run, err := m.start(lease, req)
		if err != nil {
			return Response{Error: err.Error()}, nil
		}
		if req.Op == "start" {
			return Response{Results: []Result{result(run)}}, nil
		}
		if err := j.wait(ctx); err != nil {
			return Response{}, err
		}
		req = Request{Op: "status", IDs: []int64{run.ID}}
	}
	resp, err := m.inspect(ctx, lease.task.ID, req)
	if err != nil {
		return Response{Error: fmt.Sprintf("worker %s: %v", req.Op, err)}, nil
	}
	return resp, nil
}
