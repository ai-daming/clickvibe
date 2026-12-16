package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
	"github.com/google/uuid"
)

type Options struct {
	Store         *store.Store
	LogRoot       string
	Executable    string
	CIDiagnostics func(ctx context.Context, repo string, pr int, branch, head, baseBranch string) (string, error)
	// StateDir enables the stable hot-upgrade runtime: a fixed cv-worker
	// alias, per-task persisted tokens, control sockets, durable mailboxes
	// and a durable at-most-once journal that survive daemon restarts.
	// Empty keeps the legacy per-process temp directory behavior.
	StateDir string
}

type workerControl interface {
	ReportReplyRecap(context.Context, int64, string) error
	Spawn(context.Context, runner.WorkerSpec) (runner.WorkerStatus, error)
	Send(context.Context, string, string, bool) (runner.WorkerStatus, error)
	Abort(context.Context, string) (runner.WorkerStatus, error)
	Close(context.Context, string) (runner.WorkerStatus, error)
	List(context.Context) ([]runner.WorkerStatus, error)
	Status(context.Context, string) (runner.WorkerStatus, error)
}

// taskServer owns one registered task endpoint (mailbox plus optional
// control socket). Its mutex serializes registration and cleanup so the
// same task can never be served twice concurrently.
type taskServer struct {
	cancel     context.CancelFunc
	done       chan struct{}
	serveErr   error
	endpoint   string
	socketPath string
	listener   *net.UnixListener
	stable     bool
}

func (s *taskServer) shutdown() error {
	s.cancel()
	<-s.done
	err := s.serveErr
	if !s.stable {
		// Legacy temp endpoints disappear with the process; stable
		// mailboxes are kept for the next registration and are removed
		// only by terminal worktree cleanup.
		err = errors.Join(err, removeIfPresent(s.endpoint))
	}
	return err
}

func removeIfPresent(path string) error {
	if err := os.RemoveAll(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

type Manager struct {
	opts     Options
	dir      string
	aliasDir string
	stateDir string
	ctx      context.Context
	cancel   context.CancelFunc
	teardown sync.Once
	closeErr error
	// mu is the admission and ownership lock: it guards draining, closed,
	// the per-task server registry and the in-flight request table.
	mu       sync.Mutex
	closed   bool
	draining bool
	servers  map[string]*taskServer
	inFlight map[string]*inflightRequest
	// requests counts dispatches admitted through the durable gate (or
	// admitted in memory in legacy mode); Drain waits on exactly these.
	requests sync.WaitGroup
	// wg counts lifetime endpoint servers.
	wg sync.WaitGroup
}

// inflightRequest lets any number of duplicate waiters observe the single
// execution result through a broadcast channel.
type inflightRequest struct {
	done chan struct{}
	mu   sync.Mutex
	resp Response
	err  error
	set  bool
}

func (r *inflightRequest) result() (Response, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resp, r.err
}

func (r *inflightRequest) finish(resp Response, err error) {
	r.mu.Lock()
	r.resp, r.err, r.set = resp, err, true
	r.mu.Unlock()
	close(r.done)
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
	ctx, cancel := context.WithCancel(ctx)
	manager := &Manager{
		opts: opts, ctx: ctx, cancel: cancel,
		servers:  make(map[string]*taskServer),
		inFlight: make(map[string]*inflightRequest),
	}
	if opts.StateDir != "" {
		stateDir, stateErr := filepath.Abs(opts.StateDir)
		if stateErr != nil {
			cancel()
			return nil, stateErr
		}
		manager.stateDir = stateDir
		binDir := filepath.Join(stateDir, "runtime", "bin")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			cancel()
			return nil, err
		}
		if err := installAlias(binDir, "cv-worker", exe); err != nil {
			cancel()
			return nil, err
		}
		manager.aliasDir = binDir
		return manager, nil
	}
	dir, dirErr := os.MkdirTemp("", "cv-worker-")
	if dirErr != nil {
		cancel()
		return nil, dirErr
	}
	if err := os.Symlink(exe, filepath.Join(dir, "cv-worker")); err != nil {
		cancel()
		_ = os.RemoveAll(dir)
		return nil, err
	}
	manager.dir = dir
	manager.aliasDir = dir
	return manager, nil
}

// installAlias publishes the daemon binary under a stable name inside
// binDir via a same-directory temporary symlink and an atomic rename, so
// concurrent readers only ever observe a complete alias.
func installAlias(binDir, name, target string) error {
	link := filepath.Join(binDir, name)
	if existing, err := os.Readlink(link); err == nil && existing == target {
		return nil
	}
	tmp := filepath.Join(binDir, "."+name+"-"+uuid.NewString())
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Drain rejects new task registrations and not-yet-admitted requests and
// waits for every already accepted dispatch to finish, without cancelling
// any context, so accepted worker commands are not prematurely aborted.
// Close remains the caller's decision and shuts the local endpoints down
// while preserving the stable backend data.
func (m *Manager) Drain(ctx context.Context) error {
	m.mu.Lock()
	m.draining = true
	m.mu.Unlock()
	done := make(chan struct{})
	go func() {
		m.requests.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) Close() error {
	m.teardown.Do(func() {
		m.mu.Lock()
		m.closed = true
		m.mu.Unlock()
		m.cancel()
		m.wg.Wait()
		m.mu.Lock()
		servers := make([]*taskServer, 0, len(m.servers))
		for _, server := range m.servers {
			servers = append(servers, server)
		}
		m.mu.Unlock()
		var errs []error
		for _, server := range servers {
			errs = append(errs, server.shutdown())
		}
		if m.dir != "" {
			errs = append(errs, os.RemoveAll(m.dir))
		}
		// The stable StateDir runtime (alias, tokens, journal, mailboxes)
		// is retained across restarts; only per-process temp endpoints are
		// removed here.
		m.closeErr = errors.Join(errs...)
	})
	return m.closeErr
}

// CleanupTask removes the persisted private runtime directory of one task.
// It only deletes for terminal merged/cancelled tasks with no registered
// endpoint, holding the per-manager ownership lock; in every other case
// the durable state is preserved.
func (m *Manager) CleanupTask(ctx context.Context, task store.Task) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if task.State != store.Merged && task.State != store.Cancelled {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stateDir == "" {
		return nil
	}
	if _, active := m.servers[task.ID]; active {
		return fmt.Errorf("worker: task %s endpoint is still active; state preserved", task.ID)
	}
	taskDir := filepath.Join(m.stateDir, "runtime", "tasks", taskHash(task.ID))
	if err := os.RemoveAll(taskDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (m *Manager) TaskEnvironment(ctx context.Context, task store.Task, ws runner.Workspace, controller *runner.TaskController) (map[string]string, func() error, error) {
	return m.taskEnvironment(ctx, task, ws, controller)
}

func (m *Manager) taskEnvironment(ctx context.Context, task store.Task, ws runner.Workspace, controller workerControl) (map[string]string, func() error, error) {
	m.mu.Lock()
	if m.closed || m.draining || m.ctx.Err() != nil || ctx.Err() != nil {
		m.mu.Unlock()
		return nil, nil, errors.New("worker: task endpoint unavailable")
	}
	if _, active := m.servers[task.ID]; active {
		m.mu.Unlock()
		return nil, nil, fmt.Errorf("worker: task %s endpoint is already registered", task.ID)
	}
	server := &taskServer{done: make(chan struct{})}
	m.servers[task.ID] = server
	m.wg.Add(1)
	m.mu.Unlock()
	var registered bool
	defer func() {
		if !registered {
			m.wg.Done()
		}
	}()

	root := ws.WorkerRoot()
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, nil, m.failTask(task.ID, server, err)
	}
	if canonical, err := filepath.EvalSymlinks(root); err != nil || canonical != root {
		return nil, nil, m.failTask(task.ID, server, errors.New("worker: the task worker root must be a canonical directory"))
	}
	var token, signingKey string
	var socketPath string
	var listener *net.UnixListener
	if m.stateDir != "" {
		// Stable per-task runtime: persisted token, durable journal, and a
		// control socket, all under the backend-only StateDir so they
		// survive daemon restarts and are never inside the sandbox.
		hash := taskHash(task.ID)
		taskDir := filepath.Join(m.stateDir, "runtime", "tasks", hash)
		if err := os.MkdirAll(filepath.Join(taskDir, "journal"), 0o700); err != nil {
			return nil, nil, m.failTask(task.ID, server, err)
		}
		var err error
		if token, err = loadOrCreateToken(taskDir); err != nil {
			return nil, nil, m.failTask(task.ID, server, err)
		}
		signingKey, err = loadOrCreateTokenFile(taskDir, "record-signing.token")
		if err != nil {
			slog.Warn("Worker verification registration: " + github.SummarizeDiagnostic(err.Error()))
		}
		runtimeDir := filepath.Join(m.stateDir, "runtime")
		if socketPath, err = sysproc.SocketPath(runtimeDir, "w", task.ID); err != nil {
			return nil, nil, m.failTask(task.ID, server, err)
		}
		if listener, err = sysproc.ListenUnix(socketPath); err != nil {
			return nil, nil, m.failTask(task.ID, server, err)
		}
		server.listener = listener
	} else {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return nil, nil, m.failTask(task.ID, server, err)
		}
		token = hex.EncodeToString(raw[:])
		if _, err := rand.Read(raw[:]); err != nil {
			slog.Warn("Worker verification registration: could not generate signing key")
		} else {
			signingKey = hex.EncodeToString(raw[:])
		}
	}
	auth := taskAuthorization{lead: token, signingKey: signingKey}
	// There is one controller per task and the database lock excludes older
	// daemon instances. Remove randomized stale endpoint directories left
	// by a crash, but never the exact stable mailbox of this task.
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, nil, m.failTask(task.ID, server, err)
	}
	var endpoint string
	if m.stateDir != "" {
		endpoint = filepath.Join(root, "task-ipc-"+taskHash(task.ID))
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		suffix, owned := strings.CutPrefix(entry.Name(), "task-ipc-")
		if !owned {
			suffix, owned = strings.CutPrefix(entry.Name(), "record-ipc-")
		}
		if !owned {
			continue
		}
		if m.stateDir != "" && suffix == taskHash(task.ID) {
			continue
		}
		if _, err := strconv.ParseUint(suffix, 10, 32); err != nil {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
			return nil, nil, m.failTask(task.ID, server, err)
		}
	}
	if m.stateDir != "" {
		// The stable mailbox lives across endpoint detach/attach cycles and
		// is only removed by terminal worktree cleanup. Validate it and
		// reclaim claimed requests from a crashed predecessor before
		// serving, preserving replies that a same-ID retry still needs.
		if err := os.MkdirAll(endpoint, 0700); err != nil {
			return nil, nil, m.failTask(task.ID, server, err)
		}
		if err := reclaimMailbox(endpoint, taskAuthorization{lead: token}); err != nil {
			return nil, nil, m.failTask(task.ID, server, err)
		}
		server.stable = true
	} else {
		if endpoint, err = os.MkdirTemp(root, "task-ipc-"); err != nil {
			return nil, nil, m.failTask(task.ID, server, err)
		}
	}
	// Recording has a separate mailbox in the same task registration.
	// Workers can write there without gaining write access to Lead traffic.
	recordAuth := taskAuthorization{signingKey: signingKey}
	recordEndpoint := ""
	if signingKey != "" {
		recordEndpoint, err = prepareRecordMailbox(root, task.ID, recordAuth, server.stable)
		if err != nil {
			slog.Warn("Worker verification mailbox registration: " + github.SummarizeDiagnostic(err.Error()))
		}
	}
	ipcCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.ctx, cancel)
	server.cancel = cancel
	server.endpoint = endpoint
	server.socketPath = socketPath
	server.listener = listener
	handler := func(reqCtx context.Context, id string, req Request) Response {
		resp, err := m.dispatch(reqCtx, task.ID, id, token, controller, req)
		// Redact at the external transport boundary before anything is
		// serialized back to the Lead.
		if err != nil {
			message := redactToken(err.Error(), token)
			if req.Op == recordOp || req.Op == talkOp || req.Op == teamOp {
				message = github.SummarizeDiagnostic(message)
			}
			resp = Response{Error: message}
		}
		return resp
	}
	registered = true
	go func() {
		defer m.wg.Done()
		defer close(server.done)
		defer stop()
		var serveErr error
		if recordEndpoint != "" {
			recordCtx, stopRecording := context.WithCancel(ipcCtx)
			recordDone := make(chan struct{})
			go func() {
				defer close(recordDone)
				if err := serveMailboxDurable(recordCtx, recordEndpoint, recordAuth, adaptHandler(handler)); err != nil {
					slog.Warn("Worker verification mailbox: " + github.SummarizeDiagnostic(err.Error()))
				}
			}()
			defer func() {
				stopRecording()
				<-recordDone
				if !server.stable {
					_ = removeIfPresent(recordEndpoint)
				}
			}()
		}
		if listener != nil {
			// One combined task context: whichever serve loop exits first
			// cancels its companion, so a failed socket or mailbox loop can
			// never leave the other blocked past shutdown. The socket serve
			// loop owns the outer goroutine, so a listener failure cancels
			// the mailbox companion via the deferred taskCancel.
			taskCtx, taskCancel := context.WithCancel(ipcCtx)
			defer taskCancel()
			mailDone := make(chan struct{})
			var mailErr error
			go func() {
				defer close(mailDone)
				// A failed mailbox loop must also wake the socket serve loop.
				defer taskCancel()
				mailErr = serveMailboxDurable(taskCtx, endpoint, taskAuthorization{lead: token}, adaptHandler(handler))
			}()
			serveErr = serveSocket(taskCtx, listener, auth, handler)
			taskCancel()
			<-mailDone
			// The Unix listener unlinks its node on Close; nothing to
			// remove afterwards.
			serveErr = errors.Join(serveErr, mailErr)
		} else {
			serveErr = serveMailbox(ipcCtx, endpoint, taskAuthorization{lead: token}, adaptHandler(handler))
			serveErr = errors.Join(serveErr, removeIfPresent(endpoint))
		}
		server.serveErr = serveErr
	}()

	env := map[string]string{
		"CLICKVIBE_TASK_ID":     task.ID,
		"CLICKVIBE_WORKTREE":    ws.Dir,
		"CLICKVIBE_REPO":        task.Repo,
		"CLICKVIBE_WORKER_ROOT": root,
		envEndpoint:             endpoint,
		envToken:                token,
		"PATH":                  m.aliasDir,
	}
	if socketPath != "" {
		env[envSocket] = socketPath
	}
	if path := os.Getenv("PATH"); path != "" {
		env["PATH"] += string(os.PathListSeparator) + path
	}
	if ctrl, ok := controller.(interface {
		SetWorkerEnv(func(store.Actor) map[string]string)
	}); ok && signingKey != "" {
		ctrl.SetWorkerEnv(func(actor store.Actor) map[string]string {
			return map[string]string{
				envEndpoint: recordEndpoint, envSocket: socketPath, envToken: auth.workerCredential(actor.ID),
				"CLICKVIBE_WORKER_ROOT": root, "CLICKVIBE_WORKTREE": actor.WorktreePath,
				"CLICKVIBE_TASK_ID": task.ID, "CLICKVIBE_REPO": task.Repo, "PATH": env["PATH"],
			}
		})
	}
	return env, func() error {
		err := server.shutdown()
		m.mu.Lock()
		if m.servers[task.ID] == server {
			delete(m.servers, task.ID)
		}
		m.mu.Unlock()
		return err
	}, nil
}

func prepareRecordMailbox(root, taskID string, auth taskAuthorization, stable bool) (string, error) {
	if !stable {
		return os.MkdirTemp(root, "record-ipc-")
	}
	endpoint := filepath.Join(root, "record-ipc-"+taskHash(taskID))
	if err := os.MkdirAll(endpoint, 0700); err != nil {
		return "", err
	}
	if err := reclaimMailbox(endpoint, auth); err != nil {
		return "", err
	}
	return endpoint, nil
}

// failTask aborts a failed registration: it closes any bound listener,
// releases the endpoint lifetime slot and forgets the server entry.
func (m *Manager) failTask(taskID string, server *taskServer, cause error) error {
	if server.listener != nil {
		server.listener.Close()
	}
	m.mu.Lock()
	delete(m.servers, taskID)
	m.mu.Unlock()
	return cause
}

func (m *Manager) dispatch(ctx context.Context, taskID, id, token string, controller workerControl, req Request) (Response, error) {
	if !isRequestID(id) {
		return Response{}, errors.New("worker: request id must be a UUID")
	}
	switch req.Op {
	case recordOp:
		// The ledger reconciles a replay before capturing Git again. Its
		// SQLite transaction is the only durable write for this operation.
		actorID, ok := ctx.Value(workerIdentityKey{}).(string)
		if !ok || req.Verification == nil {
			return Response{}, errors.New("Worker verification IPC: invalid authenticated request")
		}
		recorder, ok := controller.(interface {
			RecordVerification(context.Context, string, string, runner.WorkerVerification) (int64, error)
		})
		if !ok {
			return Response{}, errors.New("Worker verification IPC: recording is unavailable")
		}
		m.mu.Lock()
		if m.draining || m.closed {
			m.mu.Unlock()
			return Response{}, errors.New("Worker verification IPC: task endpoint is draining")
		}
		m.requests.Add(1)
		m.mu.Unlock()
		defer m.requests.Done()
		recordID, err := recorder.RecordVerification(ctx, actorID, id, *req.Verification)
		return Response{VerificationID: recordID}, err
	case talkOp:
		actorID, _ := ctx.Value(workerIdentityKey{}).(string)
		recipient := req.WorkerID
		if recipient != "lead" && !strings.HasPrefix(recipient, "w-") {
			return Response{}, errors.New("talk recipient must be lead or a w-* worker")
		}
		if err := validMessage(req.Prompt); err != nil {
			return Response{}, err
		}
		talker, ok := controller.(interface {
			Talk(context.Context, string, string, string, string) (runner.TalkReceipt, error)
		})
		if !ok {
			return Response{}, errors.New("Worker talk IPC: talk is unavailable")
		}
		m.mu.Lock()
		if m.draining || m.closed {
			m.mu.Unlock()
			return Response{}, errors.New("Worker talk IPC: task endpoint is draining")
		}
		m.requests.Add(1)
		m.mu.Unlock()
		defer m.requests.Done()
		receipt, err := talker.Talk(ctx, actorID, recipient, id, req.Prompt)
		if err != nil {
			return Response{}, err
		}
		return Response{Talk: &receipt}, nil
	case teamOp:
		actorID, _ := ctx.Value(workerIdentityKey{}).(string)
		team, ok := controller.(interface {
			Team(context.Context, string) (runner.TeamSnapshot, error)
		})
		if !ok {
			return Response{}, errors.New("Worker team IPC: team is unavailable")
		}
		m.mu.Lock()
		if m.draining || m.closed {
			m.mu.Unlock()
			return Response{}, errors.New("Worker team IPC: task endpoint is draining")
		}
		m.requests.Add(1)
		m.mu.Unlock()
		defer m.requests.Done()
		snapshot, err := team.Team(ctx, actorID)
		if err != nil {
			return Response{}, err
		}
		return Response{Team: &snapshot}, nil
	case ciDiagnoseOp:
		return m.ciDiagnose(ctx, taskID, token, req)
	case "decide":
		if req.TurnID <= 0 || req.Prompt == "" || len(req.Prompt) > 256<<10 || req.Prompt != redactToken(req.Prompt, token) {
			return Response{}, errors.New("invalid decide request")
		}
	case replyRecapOp:
		if len(req.Prompt) > runlog.MaxReplyRecapBytes {
			return Response{}, errors.New("invalid reply recap")
		}
		req.Prompt = runlog.PublicReplyRecap(redactToken(req.Prompt, token))
		if req.TurnID <= 0 || req.Prompt == "" {
			return Response{}, errors.New("invalid reply recap")
		}
	case historyOp, rosterOp, resumeOp, profileOp, sessionsOp, nameOp, introOp, recommendOp:
		actorID, _ := ctx.Value(workerIdentityKey{}).(string)
		if personalOp(req.Op) != (actorID != "") {
			return Response{}, errUnauthorized
		}
		run := func(runCtx context.Context) (Response, error) {
			resp, err := m.identityCommand(runCtx, taskID, actorID, req)
			if err != nil {
				return Response{}, fmt.Errorf("worker %s: %s", req.Op, github.SummarizeDiagnostic(err.Error()))
			}
			return resp, nil
		}
		if !isMutation(req.Op) {
			return run(ctx)
		}
		if actorID != "" {
			id = workerScopedRequestID(actorID, id)
		}
		return m.gate(ctx, m.journalFor(taskID), id, token, req, run)
	case "list", "status", "logs", artifactGetOp, artifactsOp:
		// Pure reads are safe to re-run directly; never journal them.
		return m.execute(ctx, taskID, controller, req)
	}
	return m.gate(ctx, m.journalFor(taskID), id, token, req, func(runCtx context.Context) (Response, error) {
		return m.execute(runCtx, taskID, controller, req)
	})
}

func (m *Manager) journalFor(taskID string) taskJournal {
	if m.stateDir == "" {
		return taskJournal{}
	}
	return taskJournal{dir: filepath.Join(m.stateDir, "runtime", "tasks", taskHash(taskID), "journal")}
}

// gate enforces durable at-most-once execution of one mutating command:
// the completed record is always consulted first so a lost response can
// never lead to a second execution, a pending record is fsynced before
// dispatch, and duplicate IDs never execute a second time.
func (m *Manager) gate(ctx context.Context, j taskJournal, id, token string, req Request, run func(context.Context) (Response, error)) (Response, error) {
	payload := hashRequest(req)
	key := j.dir + "\x00" + id
	// Completed outcomes are replayed without any admission.
	if resp, found, err := lookupDone(j, id, payload); found || err != nil {
		return resp, err
	}
	m.mu.Lock()
	if entry, ok := m.inFlight[key]; ok {
		m.mu.Unlock()
		select {
		case <-entry.done:
		case <-ctx.Done():
			return Response{}, fmt.Errorf("worker: request %s is still running: %w", id, ctx.Err())
		}
		// The journal is authoritative once it exists.
		if resp, found, err := lookupDone(j, id, payload); found || err != nil {
			return resp, err
		}
		if j.dir != "" {
			if err := pendingOutcome(j, id, payload); err != nil {
				return Response{}, err
			}
		}
		return entry.result()
	}
	if m.draining || m.closed || m.ctx.Err() != nil {
		m.mu.Unlock()
		// Not yet admitted: a retryable busy outcome lets the CLI re-post
		// the same request ID during a daemon restart window.
		return Response{Error: "worker is draining; resubmit this request with the same id", Retryable: true}, nil
	}
	entry := &inflightRequest{done: make(chan struct{})}
	m.inFlight[key] = entry
	// Admission happens atomically with the draining check so Drain can
	// never return while a request is about to be admitted.
	m.requests.Add(1)
	m.mu.Unlock()

	resp, err := m.runGated(ctx, j, id, token, payload, req, run)
	m.mu.Lock()
	delete(m.inFlight, key)
	m.mu.Unlock()
	m.requests.Done()
	entry.finish(resp, err)
	return resp, err
}

func (m *Manager) runGated(ctx context.Context, j taskJournal, id, token, payload string, req Request, run func(context.Context) (Response, error)) (Response, error) {
	// Cancellation before acceptance issues nothing.
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if j.dir != "" {
		if resp, found, err := lookupDone(j, id, payload); found || err != nil {
			return resp, err
		}
		if err := pendingBlock(j, id, payload); err != nil {
			return Response{}, err
		}
		if err := j.writePending(pendingRecord{RequestID: id, Payload: payload, Op: req.Op}); err != nil {
			return Response{}, fmt.Errorf("worker: record pending request %s: %w", id, err)
		}
	}
	resp, err := run(ctx)
	// From here on the dispatch was accepted and persisted as pending.
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		// The outcome is unknowable, so keep the pending record and refuse
		// to run this ID again.
		return Response{}, fmt.Errorf("worker: request %s was interrupted after dispatch; outcome unknown, check worker status before resubmitting: %w", id, err)
	}
	if err != nil {
		// A definite business failure is durable too: sanitize and store
		// the exact error response so replays return the same outcome.
		resp = Response{Error: redactToken(err.Error(), token)}
	}
	if j.dir == "" {
		if err != nil && resp.Error == "" {
			return resp, err
		}
		return resp, nil
	}
	if ferr := j.finishPending(id, doneRecord{Payload: payload, Response: resp}); ferr != nil {
		return Response{}, fmt.Errorf("worker: request %s completed but its durable record update failed; outcome unknown, check worker status before resubmitting: %w", id, ferr)
	}
	return resp, nil
}

// lookupDone consults the completed record first: a matching payload
// replays the stored response (including a redacted business error), a
// mismatched payload is rejected.
func lookupDone(j taskJournal, id, payload string) (Response, bool, error) {
	if j.dir == "" {
		return Response{}, false, nil
	}
	rec, found, err := j.readDone(id)
	if err != nil || !found {
		return Response{}, false, err
	}
	if rec.Payload != payload {
		return Response{}, true, fmt.Errorf("worker: request id %s was already used for a different command", id)
	}
	return rec.Response, true, nil
}

// pendingBlock reports whether a leftover pending record blocks a new
// execution of this ID: a matching payload yields actionable uncertainty,
// a mismatched payload is rejected. An absent pending record means the
// request was never admitted and may proceed.
func pendingBlock(j taskJournal, id, payload string) error {
	rec, found, err := j.readPending(id)
	if err != nil {
		return fmt.Errorf("worker: inspect pending record for request %s: %w", id, err)
	}
	if !found {
		return nil
	}
	if rec.Payload != payload {
		return fmt.Errorf("worker: request id %s was already used for a different command", id)
	}
	return fmt.Errorf("worker: request %s is pending from an earlier attempt; outcome unknown, check worker status before resubmitting", id)
}

// pendingOutcome resolves a duplicate against the durable journal after a
// wait: the ID must have a pending or completed record.
func pendingOutcome(j taskJournal, id, payload string) error {
	rec, found, err := j.readPending(id)
	if err != nil {
		return fmt.Errorf("worker: inspect pending record for request %s: %w", id, err)
	}
	if !found {
		return nil
	}
	if rec.Payload != payload {
		return fmt.Errorf("worker: request id %s was already used for a different command", id)
	}
	return fmt.Errorf("worker: request %s is pending from an earlier attempt; outcome unknown, check worker status before resubmitting", id)
}

// loadOrCreateToken returns the stable worker context token for a task,
// persisted with mode 0600 in the backend-only runtime directory.
// Creation publishes atomically temp+sync+rename under the existing
// one-controller/daemon database lock, so a crash can never leave an
// empty or truncated durable token behind. An existing file that is not
// a valid 64-hex token (or not mode 0600) fails closed: it is never
// replaced and no token is returned.
func loadOrCreateToken(taskDir string) (string, error) {
	return loadOrCreateTokenFile(taskDir, "worker.token")
}

func loadOrCreateTokenFile(taskDir, name string) (string, error) {
	path := filepath.Join(taskDir, name)
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			return "", fmt.Errorf("worker token file %s must be a private regular file with mode 0600", path)
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return "", readErr
		}
		token := strings.TrimSpace(string(data))
		if !isStableToken(token) {
			return "", fmt.Errorf("worker token file %s does not hold a valid 64-hex token; refusing to replace it", path)
		}
		return token, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw[:])
	tmp := filepath.Join(taskDir, ".tmp-worker-token-"+uuid.NewString())
	file, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err = file.WriteString(token); err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := syncDir(taskDir); err != nil {
		return "", err
	}
	return token, nil
}

// isStableToken reports whether token is a stable 64-hex-character
// worker context token.
func isStableToken(token string) bool {
	if len(token) != 64 {
		return false
	}
	_, err := hex.DecodeString(token)
	return err == nil
}

// execute performs the command against the task controller; it is the
// side-effecting body guarded by the request gate.
func (m *Manager) execute(ctx context.Context, taskID string, controller workerControl, req Request) (Response, error) {
	var result runner.WorkerStatus
	var err error
	switch req.Op {
	case "decide":
		lead, ok := controller.(interface {
			SubmitLeadDecision(context.Context, int64, string) error
		})
		if !ok {
			return Response{}, errors.New("Lead decision unavailable")
		}
		return Response{}, lead.SubmitLeadDecision(ctx, req.TurnID, req.Prompt)
	case replyRecapOp:
		return Response{}, controller.ReportReplyRecap(ctx, req.TurnID, req.Prompt)
	case "spawn":
		if strings.TrimSpace(req.Label) == "" || len(req.Label) > 512 {
			return Response{}, errors.New("nonempty worker label up to 512 bytes is required")
		}
		if req.Prompt != "" {
			if err := validMessage(req.Prompt); err != nil {
				return Response{}, err
			}
		}
		if req.Identity != "" && !strings.HasPrefix(req.Identity, "W-") {
			profile, err := m.opts.Store.WorkerProfile(ctx, taskID, req.Identity)
			if err != nil {
				return Response{}, fmt.Errorf("worker lookup: %w", err)
			}
			req.Identity = profile.Identity
		}
		result, err = controller.Spawn(ctx, runner.WorkerSpec{
			Identity: req.Identity, Label: strings.TrimSpace(req.Label), Prompt: req.Prompt,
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
	case artifactPutOp:
		// The managed artifact store is its own reconciliation boundary:
		// publication is create-if-absent and the gate above replays the
		// durable response, so an uncertain completion can never overwrite
		// a completed reference.
		return m.artifactPut(ctx, taskID, req)
	case artifactGetOp:
		return m.artifactGet(ctx, taskID, req)
	case artifactsOp:
		return m.artifacts(ctx, taskID, req)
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

// adaptHandler lets the mailbox transport use the same redacting handler
// as the socket transport.
func adaptHandler(handler func(context.Context, string, Request) Response) func(context.Context, string, Request) (Response, error) {
	return func(ctx context.Context, id string, req Request) (Response, error) {
		return handler(ctx, id, req), nil
	}
}
