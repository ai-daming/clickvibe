//go:build linux || darwin

package shim

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// serveOptions are the package-private tunables; tests shorten the
// grace periods so exited-shim lifecycle runs in milliseconds.
type serveOptions struct {
	drainGrace time.Duration // bounded drain of stdout/stderr after child exit
	killGrace  time.Duration // grace after child-group SIGKILL before final drain cutoff
	exitTTL    time.Duration // how long an exited shim keeps serving ack_exit before self-exit
}

var defaultServeOptions = serveOptions{
	drainGrace: 5 * time.Second,
	killGrace:  2 * time.Second,
	exitTTL:    24 * time.Hour,
}

const (
	maxConns          = 64
	maxOldLeases      = 8
	stdinWriteTimeout = 5 * time.Second
)

// Serve is the shim process entry point without a startup reporter.
// The launch configuration arrives over input (the daemon's inherited
// fd 3 pipe); Serve never touches fd 4 — startup failures are simply
// returned. Serve returns only after the child exited and the shim was
// acked (ack_exit) or its exit TTL elapsed; a live child is never torn
// down by Serve returning.
func Serve(dir string, input io.Reader) error {
	return serveWithOptions(dir, input, nil, defaultServeOptions)
}

// ServeWithReporter is the shim process entry point wired from main
// (`clickvibe-daemon shim --dir <dir> --report-startup`). The launch
// configuration arrives over input (the daemon's inherited fd 3 pipe);
// startup failures are additionally reported as a single redacted
// record on reporter (the daemon's inherited fd 4 pipe) so Launch can
// surface the actual OS cause instead of a bare exit status.
func ServeWithReporter(dir string, input io.Reader, reporter *os.File) error {
	return serveWithOptions(dir, input, reporter, defaultServeOptions)
}

func serveWithOptions(dir string, input io.Reader, startErrFile *os.File, opts serveOptions) error {
	if dir == "" {
		return errors.New("shim: --dir is required")
	}
	fail := func(err error) error {
		reportStartupError(startErrFile, err)
		return err
	}
	cfgData, err := io.ReadAll(io.LimitReader(input, maxRequestLine))
	if err != nil {
		return fail(fmt.Errorf("shim: read launch pipe: %w", err))
	}
	var cfg launchConfig
	if err := json.Unmarshal(cfgData, &cfg); err != nil {
		return fail(fmt.Errorf("shim: parse launch config: %s", trimErr(err.Error())))
	}
	if cfg.TestExitTTL > 0 {
		opts.exitTTL = cfg.TestExitTTL
	}
	if cfg.ProtocolVersion != ProtocolVersion {
		return fail(fmt.Errorf("shim: unsupported launch protocol version %d (want %d)", cfg.ProtocolVersion, ProtocolVersion))
	}
	if cfg.Path == "" || cfg.SocketPath == "" {
		return fail(errors.New("shim: launch config missing child path or socket path"))
	}
	lock, err := acquireShimLock(dir)
	if err != nil {
		return fail(err)
	}
	defer lock.Close()
	j, err := openJournal(dir)
	if err != nil {
		return fail(err)
	}
	defer j.close()

	shimMarker, err := sysproc.ProcessMarker(context.Background(), os.Getpid())
	if err != nil {
		return fail(fmt.Errorf("shim: inspect own process: %w", err))
	}
	dirAbs, err := filepath.Abs(dir)
	if err != nil {
		return fail(fmt.Errorf("shim: resolve state directory: %w", err))
	}
	meta := Meta{
		ProtocolVersion: ProtocolVersion,
		ShimID:          cfg.ShimID,
		TaskID:          cfg.TaskID,
		RunID:           cfg.RunID,
		ActorID:         cfg.ActorID,
		Role:            cfg.Role,
		Kind:            cfg.Kind,
		Dir:             dirAbs,
		SocketPath:      cfg.SocketPath,
		ShimPID:         os.Getpid(),
		ShimStartTime:   shimMarker,
	}
	// Associate the directory with the run before any child can start.
	// Zero ChildPID/StartedAt is an incomplete launch, never availability.
	if err := writeJSONAtomic(metaJSONPath(dir), &meta); err != nil {
		return fail(err)
	}
	child, stdin, stdout, stderr, err := spawnChild(cfg)
	if err != nil {
		return fail(errors.Join(err, os.Remove(metaJSONPath(dir))))
	}
	// From here on any startup failure must close the pipes, kill the
	// original child group before waiting, and reap the child.
	failAfterSpawn := func(cause error) error {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		killChildGroup(child.Process.Pid)
		_, _ = child.Process.Wait()
		return fail(cause)
	}

	// A fast one-shot process can already be a zombie.
	childMarker, _ := sysproc.ProcessMarker(context.Background(), child.Process.Pid)

	// Output pumps start before any stdin feed so large bidirectional
	// traffic cannot deadlock the pipes.
	outDone := make(chan error, 1)
	errDone := make(chan error, 1)
	go pump(stdout, streamStdout, j, outDone)
	go pump(stderr, streamStderr, j, errDone)

	listener, err := sysproc.ListenUnix(cfg.SocketPath)
	if err != nil {
		return failAfterSpawn(fmt.Errorf("shim: bind control socket: %w", err))
	}
	meta.ChildPID = child.Process.Pid
	meta.ChildStartTime = childMarker
	meta.StartedAt = nowUTC()
	if err := writeJSONAtomic(metaJSONPath(dir), &meta); err != nil {
		// The control socket is already bound: an early failure here must
		// unlink it, otherwise a stale node blocks every retry.
		_ = listener.Close()
		return failAfterSpawn(err)
	}

	s := &server{
		opts:        opts,
		j:           j,
		meta:        &meta,
		dir:         dir,
		stdin:       stdin,
		childPID:    child.Process.Pid,
		childGroup:  child.Process.Pid, // SetProcessGroup makes the child its own group leader
		stdout:      stdout,
		stderr:      stderr,
		childMarker: childMarker,
		conns:       map[net.Conn]int{},
		exitDone:    make(chan struct{}),
		ackCh:       make(chan struct{}),
	}
	// The child lifetime watcher must run before any stdin feed or
	// accept loop: it is what eventually publishes exit.json and closes
	// exitDone, so a shim without it serves forever.
	go s.awaitChild(child, outDone, errDone)
	// Oneshot: feed the initial raw bytes and close stdin, journalled
	// like any other write. Async with a bounded stdin write deadline;
	// feed errors surface in Exit.Error.
	if cfg.Kind == KindOneshot {
		go s.feedOneshot(cfg.Input)
	}

	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		s.accept(listener)
	}()

	<-s.exitDone
	// Exited: keep the socket and files available for explicit ack_exit
	// or until the TTL elapses, then self-exit leaving disk for offline
	// replay. The listener unlinks its own socket node on Close.
	select {
	case <-s.ackCh:
	case <-time.After(opts.exitTTL):
	}
	s.closeAllConns()
	_ = listener.Close()
	select {
	case <-acceptDone:
	case <-time.After(2 * time.Second):
	}
	return nil
}

// reportStartupError writes the single redacted startup-error record
// to the inherited fd 4 pipe, if present.
func reportStartupError(f *os.File, err error) {
	if f == nil || err == nil {
		return
	}
	line, merr := json.Marshal(map[string]string{"error": trimErr(err.Error())})
	if merr != nil {
		return
	}
	_ = f.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, _ = f.Write(append(line, '\n'))
	_ = f.Close()
}

func acquireShimLock(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "shim.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("shim: open lock in %s: %w", dir, err)
	}
	if err := sysproc.TryLock(f); err != nil {
		_ = f.Close()
		if errors.Is(err, sysproc.ErrLockBusy) {
			return nil, fmt.Errorf("shim: %s is already served by another shim process: %w", dir, err)
		}
		return nil, err
	}
	return f, nil
}

// spawnChild starts the agent CLI in its own process group with real
// pipes (never exec.CommandContext: the child must survive daemon and
// shim restarts and controller cancellation). Its environment is
// exactly cfg.Env — an empty slice means empty, never inherited
// daemon secrets.
func spawnChild(cfg launchConfig) (*exec.Cmd, *os.File, *os.File, *os.File, error) {
	cmd := exec.Command(cfg.Path, cfg.Args...)
	sysproc.SetProcessGroup(cmd)
	cmd.Dir = cfg.Dir
	env := make([]string, len(cfg.Env))
	copy(env, cfg.Env)
	cmd.Env = env
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("shim: create child stdin pipe: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		closeFiles(stdinR, stdinW)
		return nil, nil, nil, nil, fmt.Errorf("shim: create child stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		closeFiles(stdinR, stdinW, stdoutR, stdoutW)
		return nil, nil, nil, nil, fmt.Errorf("shim: create child stderr pipe: %w", err)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, stdoutW, stderrW
	if err := cmd.Start(); err != nil {
		closeFiles(stdinR, stdinW, stdoutR, stdoutW, stderrR, stderrW)
		return nil, nil, nil, nil, fmt.Errorf("shim: start child: %s", trimErr(redactPaths(err.Error(), cfg.Path)))
	}
	// The shim keeps the write end of stdin and the read ends of the
	// output pipes; close our duplicates of the child-side ends so EOF
	// detection works.
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()
	return cmd, stdinW, stdoutR, stderrR, nil
}

func closeFiles(files ...*os.File) {
	for _, f := range files {
		_ = f.Close()
	}
}

// feedOneshot journals the attempt, writes the bytes under a bounded
// stdin write deadline, journals the accepted result and close marker,
// and closes stdin. Stdin is closed on every path — including partial
// failures — so the child never hangs waiting on an input that will
// never arrive. Errors are recorded for Exit.Error.
func (s *server) feedOneshot(input []byte) {
	const writeID = "oneshot-init"
	s.stdinMu.Lock()
	defer s.stdinMu.Unlock()
	closeStdin := func() {
		if serr := s.stdin.Close(); serr != nil {
			s.recordFeedError(fmt.Errorf("close oneshot stdin: %w", serr))
		}
	}
	if _, _, err := s.j.append(streamStdinAttempt, input, writeID); err != nil {
		s.recordFeedError(err)
		closeStdin()
		return
	}
	n, werr := s.writeStdinBytes(input)
	if _, _, aerr := s.j.append(streamStdin, input[:n], writeID); aerr != nil {
		s.recordFeedError(aerr)
		closeStdin()
		return
	}
	if werr != nil {
		s.recordFeedError(fmt.Errorf("oneshot stdin write: %w", werr))
		closeStdin()
		return
	}
	if _, _, aerr := s.j.append(streamStdinClosed, nil, writeID); aerr != nil {
		s.recordFeedError(aerr)
	}
	closeStdin()
}

func (s *server) recordFeedError(err error) {
	s.feedErrMu.Lock()
	s.feedErr = joinErrText(s.feedErr, trimErr(err.Error()))
	s.feedErrMu.Unlock()
}

// pump forwards one output stream into the journal until EOF, a pipe
// error, or the file being force-closed after a truncated drain.
// io.EOF is the normal end of the stream, never an error.
func pump(f *os.File, stream string, j *journal, done chan<- error) {
	defer close(done)
	buf := make([]byte, 64*1024)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			if _, _, aerr := j.append(stream, buf[:n], ""); aerr != nil {
				done <- aerr
				return
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) {
				done <- fmt.Errorf("read %s stream: %w", stream, err)
			}
			return
		}
	}
}

// realStreamErr reports whether a pump result is a genuine stream or
// journal failure (as opposed to the normal EOF or a pipe closed by
// the shim's own force-close during a truncated drain).
func realStreamErr(err error) bool {
	return err != nil && !errors.Is(err, os.ErrClosed) && !errors.Is(err, io.EOF)
}

// killChildGroup sends SIGKILL to the child group only when the group
// still has the recorded identity, so a recycled pgid is never hit.
// It must only be called while the child is unreaped (its pid is still
// reserved) — never after Wait.
func killChildGroup(childPID int) {
	if childPID <= 0 {
		return
	}
	if pgid, err := sysproc.ProcessGroup(childPID); err == nil && pgid == childPID {
		_ = sysproc.SignalGroup(pgid, syscall.SIGKILL)
	}
}

// server holds the shim-side control state.
type server struct {
	opts        serveOptions
	j           *journal
	meta        *Meta
	dir         string
	stdin       *os.File
	stdinMu     sync.Mutex // serializes child stdin writes
	stdout      *os.File
	stderr      *os.File
	childPID    int
	childGroup  int
	childMarker string

	stateMu      sync.Mutex
	exitObserved bool // child exit observed via process markers, pre-Wait

	mu        sync.Mutex // guards lease/gen/conns
	lease     string
	oldLeases []string
	gen       int
	conns     map[net.Conn]int

	mutMu     sync.Mutex // serializes mutating control operations
	feedErrMu sync.Mutex
	feedErr   string

	exitDone chan struct{}
	ackOnce  sync.Once
	ackCh    chan struct{}
}

// awaitChild observes the child exit via process markers (the pid
// stays reserved as our direct unreaped child, so marker polling is
// race-free against pid reuse), drains the output pipes with bounded
// grace (descendants may still hold them), terminates any surviving
// group with SIGKILL while the child is still unreaped, force-closes
// the pipes at the timeout, joins the reader goroutines, and only then
// reaps via Wait and publishes exit.json. Pump errors and a forced
// truncated drain are recorded in Exit.Error instead of a clean exit.
func (s *server) awaitChild(child *exec.Cmd, outDone, errDone chan error) {
	// Child-lifetime watcher: the child is our direct, still unreaped
	// child, so its pid stays reserved and marker polling is race-free
	// against pid reuse. Only definite absence — the wrapped
	// ErrProcessAbsent, which also covers zombie state — proves death
	// and ends the loop. Any other (non-death) marker error is an
	// inspection failure: it is not evidence the child died, so it must
	// never end the loop and lead to a speculative Wait that could
	// block forever on a live child; keep polling instead.
	childExit := make(chan struct{})
	go func() {
		for {
			_, err := sysproc.ProcessMarker(context.Background(), s.childPID)
			if err != nil && errors.Is(err, sysproc.ErrProcessAbsent) {
				break
			}
			// err == nil (alive) or a transient inspection error: retry.
			time.Sleep(20 * time.Millisecond)
		}
		close(childExit)
	}()

	var notes []string
	var pumpErrs []error
	// While the child is live, watch the pump results too: a real
	// stream error (journal append/sync failure such as ENOSPC, or a
	// pipe read error) means nobody is draining that pipe anymore and
	// the producer can block forever without ever exiting. Stop the
	// verified unreaped child group so the normal exit path proceeds.
	out, errs := outDone, errDone
	for {
		select {
		case <-childExit:
			goto exited
		case err := <-out:
			if realStreamErr(err) {
				pumpErrs = append(pumpErrs, err)
				killChildGroup(s.childPID)
			}
			out = nil // this pump is finished; nil-mask its channel
		case err := <-errs:
			if realStreamErr(err) {
				pumpErrs = append(pumpErrs, err)
				killChildGroup(s.childPID)
			}
			errs = nil
		}
	}
exited:
	s.stateMu.Lock()
	s.exitObserved = true
	s.stateMu.Unlock()

	drained := s.awaitPumps(&out, &errs, s.opts.drainGrace, &pumpErrs)
	if !drained {
		// Optional group kill only while the child is unreaped and the
		// group identity still matches.
		if pgid, err := sysproc.ProcessGroup(s.childPID); err == nil && pgid == s.childGroup {
			_ = sysproc.SignalGroup(pgid, syscall.SIGKILL)
		}
		s.awaitPumps(&out, &errs, s.opts.killGrace, &pumpErrs)
		// Force-close the pipes so any surviving reader goroutine
		// unblocks, then join unconditionally. Channels already nil-masked
		// belong to pumps that finished (and were consumed) earlier.
		_ = s.stdin.Close()
		_ = s.stdout.Close()
		_ = s.stderr.Close()
		if !s.awaitPumps(&out, &errs, 0, &pumpErrs) {
			notes = append(notes, "output drain truncated after deadline")
		}
	}
	for _, e := range pumpErrs {
		notes = append(notes, trimErr(e.Error()))
	}

	// Synchronize any pending stdin write, then close.
	s.stdinMu.Lock()
	_ = s.stdin.Close()
	s.stdinMu.Unlock()

	waitErr := child.Wait() // reaps; signalling on the pgid is forbidden after this point
	info := Exit{FinishedAt: nowUTC()}
	if ps := child.ProcessState; ps != nil {
		info.ExitCode = ps.ExitCode()
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			info.Signal = signalNameForStatus(ws)
		}
	}
	if waitErr != nil && info.Signal == "" {
		info.Error = trimErr(redactPaths(waitErr.Error()))
	}
	if s.feedErrorMessage() != "" {
		info.Error = joinErrText(info.Error, s.feedErrorMessage())
	}
	for _, n := range notes {
		info.Error = joinErrText(info.Error, n)
	}
	if err := s.j.setExit(info); err != nil {
		fmt.Fprintf(os.Stderr, "shim: record exit state in %s: %v\n", s.dir, err)
	}
	close(s.exitDone)
}

func (s *server) feedErrorMessage() string {
	s.feedErrMu.Lock()
	defer s.feedErrMu.Unlock()
	return s.feedErr
}

// awaitPumps waits for the (possibly already finished, i.e. nil)
// pump channels within grace. Each channel is nil-masked in place as
// its pump finishes, and the channels — together with any errors they
// reported, appended to *errsOut — carry across successive calls, so
// the drain-grace and kill-grace intervals see exactly the pumps still
// outstanding. A zero grace still drains every pump that has already
// completed. It returns whether both pumps are finished.
func (s *server) awaitPumps(out, errs *chan error, grace time.Duration, errsOut *[]error) bool {
	for *out != nil || *errs != nil {
		if grace > 0 {
			deadline := time.NewTimer(grace)
			timedOut := !s.awaitOnePump(out, errs, deadline.C, errsOut)
			deadline.Stop()
			if timedOut {
				return false
			}
			continue
		}
		if !s.awaitOnePump(out, errs, nil, errsOut) {
			return false
		}
	}
	return true
}

// awaitOnePump masks one completed pump channel, appending its error
// if any. It returns false when the deadline fires first; a nil
// deadline never fires.
func (s *server) awaitOnePump(out, errs *chan error, deadline <-chan time.Time, errsOut *[]error) bool {
	select {
	case err := <-*out:
		if err != nil {
			*errsOut = append(*errsOut, err)
		}
		*out = nil
		return true
	case err := <-*errs:
		if err != nil {
			*errsOut = append(*errsOut, err)
		}
		*errs = nil
		return true
	case <-deadline:
		return false
	}
}

func signalNameForStatus(ws syscall.WaitStatus) string {
	switch ws.Signal() {
	case syscall.SIGTERM:
		return "TERM"
	case syscall.SIGKILL:
		return "KILL"
	default:
		return ws.Signal().String()
	}
}

func (s *server) accept(listener *net.UnixListener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

// closeAllConns closes every tracked control connection (used on ack
// shutdown and lease replacement).
func (s *server) closeAllConns() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for conn := range s.conns {
		_ = conn.Close()
	}
	s.conns = map[net.Conn]int{}
}

func (s *server) track(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.conns[conn]; ok {
		return true
	}
	if len(s.conns) >= maxConns {
		return false
	}
	s.conns[conn] = s.gen
	return true
}

func (s *server) untrack(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, conn)
}

// leaseValid rechecks the current lease; used again inside serialized
// mutations immediately before any side effect.
func (s *server) leaseValid(lease string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return lease != "" && lease == s.lease
}

func (s *server) statusSnapshot() statusWire {
	st := s.j.state()
	s.mu.Lock()
	meta := *s.meta
	s.mu.Unlock()
	return statusWire{
		Status: Status{
			ProtocolVersion: ProtocolVersion,
			Alive:           !st.Exited,
			ChildPID:        meta.ChildPID,
			ChildStartTime:  meta.ChildStartTime,
			LastSeq:         st.Seq,
			Exited:          st.Exited,
			ExitInfo:        st.ExitInfo,
		},
		ShimPID:       meta.ShimPID,
		ShimStartTime: meta.ShimStartTime,
		UID:           os.Getuid(),
	}
}

// checkLease enforces the single control-plane lease. An unleased
// status request is a new attach: the handshake (protocol version,
// expected shim identity, live controller identity) is fully validated
// BEFORE any old lease is invalidated; only then is the previous lease
// retired (bounded list) and its outstanding connections closed.
func (s *server) checkLease(conn net.Conn, req *request) (newLease string, err error) {
	if req.Lease == "" {
		if req.Op != opStatus {
			return "", errors.New("control lease required: attach with status first")
		}
		if req.ProtocolVersion != ProtocolVersion {
			return "", fmt.Errorf("unsupported protocol version %d (want %d)", req.ProtocolVersion, ProtocolVersion)
		}
		if req.ControllerPID <= 0 || req.ControllerMarker == "" {
			return "", errors.New("controller identity required for attach")
		}
		// Serialize the lease replacement with in-flight old-lease
		// mutations (write_stdin/signal/ack_exit), so a superseded
		// mutation can never interleave between the handshake and the
		// retirement of its lease. Lock order: mutMu, then mu.
		s.mutMu.Lock()
		defer s.mutMu.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		if req.ExpectedShimPID != s.meta.ShimPID || req.ExpectedShimMarker == "" || req.ExpectedShimMarker != s.meta.ShimStartTime {
			return "", errors.New("expected shim identity does not match this shim")
		}
		matches, merr := sysproc.ProcessMatches(context.Background(), req.ControllerPID, req.ControllerMarker)
		if merr != nil {
			return "", fmt.Errorf("verify controller identity: %w", merr)
		}
		if !matches {
			return "", errors.New("controller identity does not match a live process")
		}
		if s.lease != "" {
			s.oldLeases = append(s.oldLeases, s.lease)
			if len(s.oldLeases) > maxOldLeases {
				s.oldLeases = s.oldLeases[len(s.oldLeases)-maxOldLeases:]
			}
		}
		s.lease = newLeaseToken()
		s.gen++
		// Close only the previously tracked (validated) connections; the
		// newly attached connection itself must stay tracked and usable.
		for tracked := range s.conns {
			if tracked != conn {
				_ = tracked.Close()
			}
		}
		s.conns = map[net.Conn]int{conn: s.gen}
		return s.lease, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.Lease == s.lease {
		s.conns[conn] = s.gen
		return "", nil
	}
	for _, old := range s.oldLeases {
		if req.Lease == old {
			return "", fmt.Errorf("%w: a newer attach owns the shim", ErrLeaseSuperseded)
		}
	}
	return "", errors.New("invalid control lease")
}

func (s *server) handleConn(conn net.Conn) {
	defer conn.Close()
	defer s.untrack(conn)
	// Every connection — including not-yet-authenticated ones — is
	// tracked under the same maxConns bound, so a flood of invalid
	// attach attempts cannot exhaust the shim with unbounded sockets.
	if !s.track(conn) {
		return
	}
	// Initial per-connection read deadline: an idle control connection
	// is closed; only subscribe upgrades to an unbounded wait.
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	br := bufio.NewReaderSize(conn, 64*1024)
	for {
		line, err := readLineLimited(br, maxRequestLine)
		if err != nil {
			return
		}
		var req request
		if uerr := json.Unmarshal(line, &req); uerr != nil {
			_ = s.writeResponse(conn, response{Error: trimErr("invalid request: " + uerr.Error())})
			return
		}
		lease, lerr := s.checkLease(conn, &req)
		if lerr != nil {
			resp := response{Error: trimErr(lerr.Error())}
			if errors.Is(lerr, ErrLeaseSuperseded) {
				resp.Code = codeLeaseSuperseded
			}
			_ = s.writeResponse(conn, resp)
			return
		}
		switch req.Op {
		case opStatus:
			if err := s.writeResponse(conn, response{OK: true, Lease: lease, Status: ptr(s.statusSnapshot())}); err != nil {
				return
			}
		case opWriteStdin:
			if err := s.writeStdin(conn, &req, req.Lease); err != nil {
				return
			}
		case opSignal:
			if err := s.signal(conn, &req, req.Lease); err != nil {
				return
			}
		case opAckExit:
			if err := s.ackExit(conn, req.Lease); err != nil {
				return
			}
			return // final response already written
		case opSubscribe:
			// Only subscribe may wait unboundedly; it respects the
			// peer closing the connection via its EOF watcher.
			_ = conn.SetReadDeadline(time.Time{})
			s.subscribe(conn, &req)
			return
		default:
			_ = s.writeResponse(conn, response{Error: fmt.Sprintf("unknown operation %q", req.Op)})
			return
		}
	}
}

func ptr[T any](v T) *T { return &v }

// writeStdin journals the attempt (with the anchor atomically recorded
// in meta beforehand, using the offset captured before the append),
// writes the bytes to the live child stdin under a bounded deadline,
// then journals the accepted result and optional close marker — all
// synced before the response, so an acknowledgement implies
// durability. Writes are serialized; the journal lock is never held
// across the child pipe write; the lease is revalidated immediately
// before the side effect.
func (s *server) writeStdin(conn net.Conn, req *request, lease string) error {
	s.mutMu.Lock()
	defer s.mutMu.Unlock()
	if !s.leaseValid(lease) {
		return s.writeResponse(conn, supersededResponse("write_stdin"))
	}
	s.stdinMu.Lock()
	defer s.stdinMu.Unlock()
	st := s.j.state()
	if st.Exited {
		return s.writeResponse(conn, response{Error: "child already exited: stdin is closed"})
	}
	writeID := newLeaseToken()
	frame, preOffset, aerr := s.j.append(streamStdinAttempt, req.Data, writeID)
	if aerr != nil {
		return s.writeResponse(conn, response{Error: trimErr(aerr.Error())})
	}
	if req.Anchor != "" {
		s.mu.Lock()
		s.meta.TurnAnchors = append(s.meta.TurnAnchors, Anchor{ID: req.Anchor, Seq: frame.Seq, Offset: preOffset})
		merr := writeJSONAtomic(metaJSONPath(s.dir), s.meta)
		s.mu.Unlock()
		if merr != nil {
			return s.writeResponse(conn, response{Error: trimErr(merr.Error())})
		}
	}
	n, werr := s.writeStdinBytes(req.Data)
	if _, _, aerr := s.j.append(streamStdin, req.Data[:n], writeID); aerr != nil {
		return s.writeResponse(conn, response{Error: trimErr(aerr.Error())})
	}
	if req.CloseStdin {
		if _, _, aerr := s.j.append(streamStdinClosed, nil, writeID); aerr != nil {
			return s.writeResponse(conn, response{Error: trimErr(aerr.Error())})
		}
		_ = s.stdin.Close()
	}
	if werr != nil {
		// The accepted-bytes record above makes the outcome known at
		// this layer; surface the write failure instead of a clean ack.
		return s.writeResponse(conn, response{Error: trimErr("child stdin write: " + werr.Error())})
	}
	return s.writeResponse(conn, response{OK: true})
}

// writeStdinBytes writes to the child stdin under a bounded deadline.
// Caller must hold stdinMu.
func (s *server) writeStdinBytes(data []byte) (int, error) {
	_ = s.stdin.SetWriteDeadline(time.Now().Add(stdinWriteTimeout))
	n, err := s.stdin.Write(data)
	_ = s.stdin.SetWriteDeadline(time.Time{})
	return n, err
}

// signal forwards only the two allowed hard-stop signals, and only to
// the child process group — never to the shim, never to stray pgids.
// The child state lock is taken only for observation, never while
// waiting on the live child.
func (s *server) signal(conn net.Conn, req *request, lease string) error {
	s.mutMu.Lock()
	defer s.mutMu.Unlock()
	sig, err := parseSignal(req.Signal)
	if err != nil {
		return s.writeResponse(conn, response{Error: trimErr(err.Error())})
	}
	if !s.leaseValid(lease) {
		return s.writeResponse(conn, supersededResponse("signal"))
	}
	// The exit marker stays locked through the verified signal decision:
	// awaitChild cannot observe the exit, reap the child and free the
	// pid between the check and the kill, so a recycled pgid is never
	// hit. The lock is released before the network write below.
	s.stateMu.Lock()
	if s.exitObserved {
		s.stateMu.Unlock()
		return s.writeResponse(conn, response{Error: "child already exited: signal not applicable"})
	}
	var sigErr error
	if marker := s.childMarker; marker != "" {
		matches, merr := sysproc.ProcessMatches(context.Background(), s.childPID, marker)
		if merr != nil {
			sigErr = fmt.Errorf("verify child identity: %w", merr)
		} else if !matches {
			sigErr = errors.New("child process identity no longer matches; refusing to signal")
		}
	}
	if sigErr == nil {
		pgid, err := sysproc.ProcessGroup(s.childPID)
		if err != nil {
			sigErr = fmt.Errorf("resolve child group: %w", err)
		} else if pgid != s.childGroup {
			sigErr = errors.New("child process group identity no longer matches; refusing to signal")
		} else if serr := sysproc.SignalGroup(pgid, sig); serr != nil {
			sigErr = fmt.Errorf("signal child group: %w", serr)
		}
	}
	s.stateMu.Unlock()
	if sigErr != nil {
		return s.writeResponse(conn, response{Error: trimErr(sigErr.Error())})
	}
	return s.writeResponse(conn, response{OK: true})
}

// ackExit is accepted only after exit.json is complete and only from
// the lease that currently owns the shim; a superseded lease must not
// be able to shut the shim down out from under the new controller. The
// lease is rechecked under mutMu so a concurrent attach cannot slip a
// replacement in between validation and shutdown.
func (s *server) ackExit(conn net.Conn, lease string) error {
	s.mutMu.Lock()
	defer s.mutMu.Unlock()
	if !s.leaseValid(lease) {
		return s.writeResponse(conn, supersededResponse("ack_exit"))
	}
	st := s.j.state()
	if !st.Exited {
		return s.writeResponse(conn, response{Error: "exit not complete: child still alive; subscribe or signal first"})
	}
	if err := s.writeResponse(conn, response{OK: true}); err != nil {
		return err
	}
	// Close the ack signal exactly once, only after the response was
	// sent.
	s.ackOnce.Do(func() { close(s.ackCh) })
	return nil
}

// subscribe replays frames from disk (reading sequentially from an
// independent handle up to the synced boundary from one state
// snapshot) and then follows the live journal until the child exits,
// delivering the exit message after the final frame. One frame at a
// time is emitted; the backlog is never collected in memory. If the
// child already exited and FromSeq is past LastSeq, the exit is
// delivered immediately. A peer that closes the connection unblocks
// the wait via the read-side EOF watcher. Sequence numbers are exact
// and gap-free: the cursor is the on-disk byte boundary plus the seq
// watermark captured under one lock.
func (s *server) subscribe(conn net.Conn, req *request) {
	rawPath, _, _ := journalPaths(s.dir)
	fr, err := openFrameReader(rawPath, 0)
	if err != nil {
		_ = s.writeResponse(conn, response{Error: trimErr(err.Error())})
		return
	}
	defer fr.close()
	// EOF watcher: a blocked wait (no output) must end when the peer
	// closes the connection.
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		buf := make([]byte, 1)
		for {
			_, err := conn.Read(buf)
			if err != nil {
				return
			}
		}
	}()
	defer func() {
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		<-watchDone
	}()

	var lastSent uint64
	expected := uint64(1) // every journal record must continue from seq 1, even skipped ones
	fail := func(format string, args ...any) {
		_ = s.writeResponse(conn, response{Error: trimErr(fmt.Sprintf(format, args...))})
	}
	for {
		boundary := s.j.state()
		for fr.offset < boundary.Offset {
			frame, ok, rerr := fr.next()
			if rerr != nil {
				fail("subscribe: %v", rerr)
				return
			}
			if !ok {
				// The reader hit EOF while the declared snapshot boundary
				// still claims synced bytes ahead: the raw log was
				// truncated or corrupted. Fail loudly, never silently skip.
				fail("subscribe: unexpected end of journal at byte %d within snapshot boundary %d", fr.offset, boundary.Offset)
				return
			}
			if frame.Seq != expected {
				fail("subscribe: sequence gap: frame %d where %d expected", frame.Seq, expected)
				return
			}
			expected = frame.Seq + 1
			// FromSeq filtering applies on every iteration, including
			// frames appended after this subscribe's first loop (future
			// cursor), so a subscriber never receives pre-from frames.
			if frame.Seq < req.FromSeq {
				continue
			}
			if werr := s.writeResponse(conn, response{OK: true, Frame: &frame}); werr != nil {
				return
			}
			lastSent = frame.Seq
		}
		if boundary.Exited && (lastSent >= boundary.Seq || req.FromSeq > boundary.Seq) {
			_ = s.writeResponse(conn, response{OK: true, Exit: boundary.ExitInfo})
			return
		}
		select {
		case <-boundary.Changed:
		case <-watchDone:
			return
		}
	}
}

func supersededResponse(op string) response {
	return response{Code: codeLeaseSuperseded, Error: op + ": " + ErrLeaseSuperseded.Error()}
}

// writeResponse serialises one JSON line with a bounded write deadline
// so a stalled controller cannot pin the shim.
func (s *server) writeResponse(conn net.Conn, resp response) error {
	line, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("shim: encode response: %w", err)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	line = append(line, '\n')
	if _, err := conn.Write(line); err != nil {
		return fmt.Errorf("shim: control write: %w", err)
	}
	return nil
}

// readLineLimited reads one newline-terminated JSON line using
// ReadSlice with a bounded accumulator: anything beyond limit is
// rejected before it can grow the buffer.
func readLineLimited(br *bufio.Reader, limit int) ([]byte, error) {
	var acc []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(acc)+len(chunk) > limit {
			return nil, errors.New("control request exceeds the maximum line size")
		}
		acc = append(acc, chunk...)
		if err == nil {
			return acc[:len(acc)-1], nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return nil, err
	}
}
