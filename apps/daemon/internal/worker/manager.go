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
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type Options struct {
	Store      *store.Store
	LogRoot    string
	Executable string
}

type workerControl interface {
	Spawn(context.Context, runner.WorkerSpec) (runner.WorkerStatus, error)
	Send(context.Context, string, string, bool) (runner.WorkerStatus, error)
	Abort(context.Context, string) (runner.WorkerStatus, error)
	Close(context.Context, string) (runner.WorkerStatus, error)
	List(context.Context) ([]runner.WorkerStatus, error)
	Status(context.Context, string) (runner.WorkerStatus, error)
}

type Manager struct {
	opts     Options
	dir      string
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	closed   bool
	wg       sync.WaitGroup
	teardown sync.Once
	closeErr error
}

// Listen makes the daemon binary available to Lead sessions under its cv-worker alias.
func Listen(ctx context.Context, opts Options) (*Manager, error) {
	if opts.Store == nil || opts.LogRoot == "" {
		return nil, errors.New("worker: store and log root are required")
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
	dir, err := os.MkdirTemp("", "cv-worker-")
	if err != nil {
		return nil, err
	}
	if err := os.Symlink(exe, filepath.Join(dir, "cv-worker")); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	return &Manager{opts: opts, dir: dir, ctx: ctx, cancel: cancel}, nil
}

func (m *Manager) Close() error {
	m.teardown.Do(func() {
		m.mu.Lock()
		m.closed = true
		m.cancel()
		m.mu.Unlock()
		m.wg.Wait()
		m.closeErr = os.RemoveAll(m.dir)
	})
	return m.closeErr
}

func (m *Manager) TaskEnvironment(ctx context.Context, task store.Task, ws runner.Workspace, controller *runner.TaskController) (map[string]string, func() error, error) {
	return m.taskEnvironment(ctx, task, ws, controller)
}

func (m *Manager) taskEnvironment(ctx context.Context, task store.Task, ws runner.Workspace, controller workerControl) (map[string]string, func() error, error) {
	m.mu.Lock()
	if m.closed || m.ctx.Err() != nil || ctx.Err() != nil {
		m.mu.Unlock()
		return nil, nil, errors.New("worker: task endpoint unavailable")
	}
	m.wg.Add(1)
	m.mu.Unlock()
	var started bool
	defer func() {
		if !started {
			m.wg.Done()
		}
	}()

	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, nil, err
	}
	token := hex.EncodeToString(raw[:])
	root := ws.WorkerRoot()
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, nil, err
	}
	if canonical, err := filepath.EvalSymlinks(root); err != nil || canonical != root {
		return nil, nil, errors.New("worker: the task worker root must be a canonical directory")
	}
	// There is one controller per task and the database lock excludes older
	// daemon instances. Remove endpoint directories left by a crash.
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		suffix, owned := strings.CutPrefix(entry.Name(), "task-ipc-")
		if _, err := strconv.ParseUint(suffix, 10, 32); !owned || err != nil {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
			return nil, nil, err
		}
	}
	endpoint, err := os.MkdirTemp(root, "task-ipc-")
	if err != nil {
		return nil, nil, err
	}
	ipcCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.ctx, cancel)
	done := make(chan struct{})
	var serveErr error
	started = true
	go func() {
		defer m.wg.Done()
		defer close(done)
		defer stop()
		serveErr = serveMailbox(ipcCtx, endpoint, token, func(ctx context.Context, _ string, req Request) (Response, error) {
			return m.dispatch(ctx, task.ID, controller, req)
		})
		serveErr = errors.Join(serveErr, os.RemoveAll(endpoint))
	}()

	env := map[string]string{
		"CLICKVIBE_TASK_ID":     task.ID,
		"CLICKVIBE_WORKTREE":    ws.Dir,
		"CLICKVIBE_REPO":        task.Repo,
		"CLICKVIBE_WORKER_ROOT": root,
		envEndpoint:             endpoint,
		envToken:                token,
		"PATH":                  m.dir,
	}
	if path := os.Getenv("PATH"); path != "" {
		env["PATH"] += string(os.PathListSeparator) + path
	}
	return env, func() error {
		cancel()
		<-done
		return serveErr
	}, nil
}

func (m *Manager) dispatch(ctx context.Context, taskID string, controller workerControl, req Request) (Response, error) {
	var result runner.WorkerStatus
	var err error
	switch req.Op {
	case "spawn":
		if strings.TrimSpace(req.Label) == "" || len(req.Label) > 512 {
			return Response{}, errors.New("nonempty worker label up to 512 bytes is required")
		}
		if err := validMessage(req.Prompt); err != nil {
			return Response{}, err
		}
		files, err := canonicalTargets(req.Files)
		if err != nil {
			return Response{}, err
		}
		result, err = controller.Spawn(ctx, runner.WorkerSpec{
			Label: strings.TrimSpace(req.Label), Prompt: workerPrompt(req.Prompt, files), TargetFiles: files,
		})
		if err != nil {
			return Response{}, err
		}
	case "send":
		if err := validMessage(req.Prompt); err != nil {
			return Response{}, err
		}
		result, err = controller.Send(ctx, req.WorkerID, req.Prompt, req.Interrupt)
	case "abort":
		result, err = controller.Abort(ctx, req.WorkerID)
	case "close":
		result, err = controller.Close(ctx, req.WorkerID)
	case "list":
		results, err := controller.List(ctx)
		return Response{Results: results}, err
	case "status":
		result, err = controller.Status(ctx, req.WorkerID)
	case "logs":
		return m.logs(ctx, taskID, controller, req)
	default:
		return Response{}, fmt.Errorf("unknown command %q", req.Op)
	}
	if err != nil {
		return Response{}, err
	}
	return Response{Results: []runner.WorkerStatus{result}}, nil
}

func validMessage(message string) error {
	if strings.TrimSpace(message) == "" || len(message) > maxTaskFileBytes {
		return errors.New("nonempty worker instructions up to 4 MiB are required")
	}
	return nil
}

func workerPrompt(raw string, files []string) string {
	if len(files) > 0 {
		raw += "\n\nAssigned file boundaries:\n- " + strings.Join(files, "\n- ")
	}
	return raw + "\n\nImplement only this assignment in your detached worktree. Run targeted checks, commit the verified changes in your worktree and report the commit and results. The Lead integrates changes. The daemon owns GitHub writes and publication."
}
