//go:build linux || darwin

package shim

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

const defaultRPCTimeout = 15 * time.Second

// Client is a controller-side handle to a shim. Every control call
// uses one short-lived connection with capped deadlines (no blind
// resends: a partial write or read returns the annotated original
// error); Subscribe runs on its own connection with an unbounded wait
// that respects the caller's context, so a live output stream never
// starves status or steering. All operations carry the lease issued at
// Attach time; a newer Attach invalidates it server-side and
// outstanding sockets are closed. Close only closes in-flight local
// connections — it never signals the shim or its child.
type Client struct {
	meta  Meta
	sock  string
	lease string

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}

	// stdinMu serialises whole WriteStdin sequences (all chunks of a
	// chunked write are covered by one lock hold), so concurrent
	// WriteStdin calls cannot interleave their chunks on the child's
	// stdin. Status, Subscribe and the other control operations are
	// independent short-lived round trips and never take it.
	stdinMu sync.Mutex
}

// Attach verifies the shim against the expected Meta — protocol
// version, shim pid + start-time marker, child pid, and the trust
// anchors of a same-UID 0600 socket inside a 0700 holder directory
// (checked via Lstat, symlinks rejected) — performs the wire attach
// handshake, and returns a client holding the control-plane lease.
func Attach(ctx context.Context, meta Meta) (*Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if meta.ProtocolVersion != ProtocolVersion {
		return nil, fmt.Errorf("shim: unsupported protocol version %d in meta (want %d)", meta.ProtocolVersion, ProtocolVersion)
	}
	if meta.SocketPath == "" {
		return nil, errors.New("shim: meta has no socket path")
	}
	info, err := os.Lstat(meta.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("shim: control socket %s: %w", meta.SocketPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("shim: control socket %s is a symlink; refusing to attach", meta.SocketPath)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return nil, fmt.Errorf("shim: %s is not a socket node", meta.SocketPath)
	}
	if info.Mode().Perm() != 0600 {
		return nil, fmt.Errorf("shim: control socket %s has permissions %o; refusing to attach (want 0600)", meta.SocketPath, info.Mode().Perm())
	}
	controllerMarker, err := sysproc.ProcessMarker(ctx, os.Getpid())
	if err != nil {
		return nil, fmt.Errorf("shim: inspect own controller identity: %w", err)
	}
	c := &Client{meta: meta, sock: meta.SocketPath, conns: map[net.Conn]struct{}{}}
	resp, err := c.roundTrip(ctx, request{
		Op:                 opStatus,
		ProtocolVersion:    ProtocolVersion,
		ControllerPID:      os.Getpid(),
		ControllerMarker:   controllerMarker,
		ExpectedShimPID:    meta.ShimPID,
		ExpectedShimMarker: meta.ShimStartTime,
	})
	if err != nil {
		return nil, err
	}
	if resp.Status == nil {
		return nil, errors.New("shim: status attach returned no status payload")
	}
	sw := *resp.Status
	if sw.ProtocolVersion != ProtocolVersion {
		return nil, fmt.Errorf("shim: unsupported wire protocol version %d (want %d)", sw.ProtocolVersion, ProtocolVersion)
	}
	if sw.ShimPID != meta.ShimPID {
		return nil, fmt.Errorf("shim: shim pid mismatch: wire %d, meta %d", sw.ShimPID, meta.ShimPID)
	}
	matches, err := sysproc.ProcessMatches(ctx, sw.ShimPID, meta.ShimStartTime)
	if err != nil {
		return nil, fmt.Errorf("shim: verify shim pid %d: %w", sw.ShimPID, err)
	}
	if !matches {
		return nil, fmt.Errorf("shim: shim pid %d start-time marker does not match meta: refusing to attach to a recycled process", sw.ShimPID)
	}
	if sw.ChildPID != meta.ChildPID {
		return nil, fmt.Errorf("shim: child pid mismatch: wire %d, meta %d", sw.ChildPID, meta.ChildPID)
	}
	if resp.Lease == "" {
		return nil, errors.New("shim: attach did not return a control lease")
	}
	c.lease = resp.Lease
	return c, nil
}

// Status returns the live shim snapshot.
func (c *Client) Status(ctx context.Context) (Status, error) {
	resp, err := c.roundTrip(ctx, request{Op: opStatus, Lease: c.lease})
	if err != nil {
		return Status{}, err
	}
	if resp.Status == nil {
		return Status{}, errors.New("shim: status returned no status payload")
	}
	return resp.Status.Status, nil
}

// Subscribe replays every journal frame with Seq >= fromSeq and then
// streams live until the child exits, returning the Exit. consume is
// called exactly once per frame in seq order with no gaps; a consumer
// error aborts the subscription. This is the only operation with an
// unbounded wait, and it respects ctx cancellation.
func (c *Client) Subscribe(ctx context.Context, fromSeq uint64, consume func(Frame) error) (Exit, error) {
	conn, stopAfterFunc, err := c.dial(ctx)
	if err != nil {
		return Exit{}, fmt.Errorf("shim: subscribe: %w", err)
	}
	defer c.doneWith(conn, stopAfterFunc)
	stopWatch := watchContext(ctx, conn)
	defer stopWatch()
	req := request{Op: opSubscribe, Lease: c.lease, FromSeq: fromSeq}
	line, _ := json.Marshal(req)
	if _, err := conn.Write(append(line, '\n')); err != nil {
		return Exit{}, fmt.Errorf("shim: subscribe request write: %w (outcome unknown; not resent)", err)
	}
	br := bufio.NewReaderSize(conn, 1<<20)
	var exit Exit
	for {
		raw, err := readLineLimited(br, maxResponseLine)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return Exit{}, fmt.Errorf("shim: subscribe: %w", ctxErr)
			}
			return Exit{}, fmt.Errorf("shim: subscribe stream read: %w (outcome unknown; not resent)", err)
		}
		var resp response
		if uerr := json.Unmarshal(raw, &resp); uerr != nil {
			return Exit{}, fmt.Errorf("shim: subscribe: corrupt response: %w", uerr)
		}
		if !resp.OK {
			return Exit{}, c.controlError("subscribe", resp)
		}
		if resp.Frame != nil {
			if cerr := consume(*resp.Frame); cerr != nil {
				return Exit{}, fmt.Errorf("shim: subscribe consumer at seq %d: %w", resp.Frame.Seq, cerr)
			}
			continue
		}
		if resp.Exit != nil {
			exit = *resp.Exit
		}
		return exit, nil
	}
}

// WriteStdin writes raw bytes to the live child's stdin, optionally
// closing it afterwards. When anchor is non-empty the shim records an
// Anchor (journal seq + byte offset before the attempt frame) in
// meta.json atomically before the bytes reach the child. The shim
// fsyncs the journal before acknowledging. Writes larger than
// MaxStdinChunkSize are rejected before the transport is touched and
// instead delivered as serialized chunked write_stdin operations: the
// anchor rides only the first chunk and closeStdin only the last, so
// the journal's attempt/accepted/close shape and the raw bytes are
// preserved per chunk. The entire chunk sequence holds the client's
// stdin write mutex, so concurrent WriteStdin calls never interleave
// chunks. There are no retries: if a chunk fails after earlier chunks
// were already accepted, the error is annotated as a partial write and
// the remaining data is dropped — resending would duplicate the
// already-accepted bytes on the child's stdin.
func (c *Client) WriteStdin(ctx context.Context, data []byte, closeStdin bool, anchor string) error {
	c.stdinMu.Lock()
	defer c.stdinMu.Unlock()
	total := len(data)
	chunked := false
	for len(data) > MaxStdinChunkSize {
		if err := c.writeStdinOnce(ctx, data[:MaxStdinChunkSize], false, anchor); err != nil {
			return annotatePartialStdin(err, chunked, total-len(data))
		}
		anchor = ""
		data = data[MaxStdinChunkSize:]
		chunked = true
	}
	if err := c.writeStdinOnce(ctx, data, closeStdin, anchor); err != nil {
		return annotatePartialStdin(err, chunked, total-len(data))
	}
	return nil
}

// annotatePartialStdin marks a failed chunked WriteStdin whose earlier
// chunks were already accepted by the shim: the write is partial and
// must not be retried.
func annotatePartialStdin(err error, chunked bool, accepted int) error {
	if !chunked || accepted == 0 {
		return err
	}
	return fmt.Errorf("%w (partial write: %d bytes already accepted by the shim; not retried)", err, accepted)
}

func (c *Client) writeStdinOnce(ctx context.Context, data []byte, closeStdin bool, anchor string) error {
	if _, err := c.roundTrip(ctx, request{
		Op: opWriteStdin, Lease: c.lease, Data: data, CloseStdin: closeStdin, Anchor: anchor,
	}); err != nil {
		return fmt.Errorf("shim: write_stdin: %w", err)
	}
	return nil
}

// Signal sends one of the allowed hard-stop signals (SIGTERM/SIGKILL)
// to the child process group only.
func (c *Client) Signal(ctx context.Context, signal syscall.Signal) error {
	if signal != syscall.SIGTERM && signal != syscall.SIGKILL {
		return fmt.Errorf("shim: unsupported signal %v: only SIGTERM and SIGKILL are allowed", signal)
	}
	if _, err := c.roundTrip(ctx, request{Op: opSignal, Lease: c.lease, Signal: signalName(signal)}); err != nil {
		return fmt.Errorf("shim: signal: %w", err)
	}
	return nil
}

// AckExit confirms the controller fully consumed raw.ndjson and
// exit.json; the shim acknowledges and then shuts down, keeping its
// files for offline replay.
func (c *Client) AckExit(ctx context.Context) error {
	if _, err := c.roundTrip(ctx, request{Op: opAckExit, Lease: c.lease}); err != nil {
		return fmt.Errorf("shim: ack_exit: %w", err)
	}
	return nil
}

// Close releases client-side resources permanently: it closes all
// in-flight local connections and the client refuses any further dial
// (every later operation fails). It never signals the shim or its
// child.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for conn := range c.conns {
		_ = conn.Close()
	}
	c.conns = map[net.Conn]struct{}{}
	return nil
}

// dial opens one short-lived local connection, registered for Close,
// with a context.AfterFunc watchdog cancelled (stopped) exactly once
// per request via the returned stop func; a closed client refuses new
// dials.
func (c *Client) dial(ctx context.Context) (net.Conn, func(), error) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return nil, nil, errors.New("shim: client is closed")
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.sock)
	if err != nil {
		return nil, nil, fmt.Errorf("dial %s: %w", c.sock, annotateDial(err))
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = conn.Close()
		return nil, nil, errors.New("shim: client is closed")
	}
	c.conns[conn] = struct{}{}
	c.mu.Unlock()
	stopContext := context.AfterFunc(ctx, func() { _ = conn.Close() })
	stop := func() { stopContext() }
	return conn, stop, nil
}

func (c *Client) doneWith(conn net.Conn, stopAfterFunc func()) {
	stopAfterFunc()
	_ = conn.Close()
	c.mu.Lock()
	delete(c.conns, conn)
	c.mu.Unlock()
}

// controlError maps a server rejection onto the typed error.
func (c *Client) controlError(op string, resp response) error {
	err := errors.New(resp.Error)
	if resp.Code == codeLeaseSuperseded {
		err = fmt.Errorf("%s: %w", op, ErrLeaseSuperseded)
	} else {
		err = fmt.Errorf("%s: %w", op, err)
	}
	return err
}

// roundTrip performs one command on one short-lived connection with
// capped deadlines derived from ctx. Mutating operations annotate
// partial-write failures as outcome-unknown and are never resent.
func (c *Client) roundTrip(ctx context.Context, req request) (*response, error) {
	conn, stopAfterFunc, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer c.doneWith(conn, stopAfterFunc)
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	} else {
		_ = conn.SetDeadline(time.Now().Add(defaultRPCTimeout))
	}
	line, merr := json.Marshal(req)
	if merr != nil {
		return nil, fmt.Errorf("encode request: %w", merr)
	}
	mutating := req.Op == opWriteStdin || req.Op == opSignal || req.Op == opAckExit
	if _, werr := conn.Write(append(line, '\n')); werr != nil {
		err = fmt.Errorf("request write: %w", werr)
		if mutating {
			err = fmt.Errorf("%w (outcome unknown; not resent)", err)
		}
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 64*1024)
	raw, rerr := readLineLimited(br, maxResponseLine)
	if rerr != nil {
		err = fmt.Errorf("response read: %w", rerr)
		if mutating {
			err = fmt.Errorf("%w (outcome unknown; not resent)", err)
		}
		return nil, err
	}
	var resp response
	if uerr := json.Unmarshal(raw, &resp); uerr != nil {
		return nil, fmt.Errorf("corrupt response: %w", uerr)
	}
	if !resp.OK {
		return nil, c.controlError(req.Op, resp)
	}
	return &resp, nil
}

func annotateDial(err error) error {
	var oerr *net.OpError
	if errors.As(err, &oerr) && errors.Is(oerr.Err, syscall.ECONNREFUSED) {
		return fmt.Errorf("%w (shim not listening; socket may be stale or the shim exited)", err)
	}
	return err
}

// watchContext closes conn when ctx is cancelled, unblocking any
// pending read/write; the returned func stops the watchdog.
func watchContext(ctx context.Context, conn net.Conn) (stop func()) {
	done := make(chan struct{})
	stopC := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopC:
		}
	}()
	return func() {
		close(stopC)
		<-done
	}
}
