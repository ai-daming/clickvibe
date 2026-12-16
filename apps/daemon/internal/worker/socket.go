package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
)

// The Unix socket transport carries one bounded JSON request and one
// bounded JSON response per connection. It is the primary control channel
// inside Codex workspaces; the file mailbox remains the sanctioned
// fallback when socket syscalls fail under the sandbox.
var dialUnix = func(ctx context.Context, path string) (net.Conn, error) {
	var dialer net.Dialer
	return dialer.DialContext(ctx, "unix", path)
}

const (
	socketDialTimeout = 2 * time.Second
	socketIODeadline  = 10 * time.Second
	socketRetryWindow = 10 * time.Second
)

// isMutation reports whether a command has side effects and therefore
// needs request-ID deduplication and unknown-outcome reporting.
func isMutation(op string) bool {
	switch op {
	case "spawn", "send", "abort", "close", recordOp, talkOp, artifactPutOp, nameOp, introOp, recommendOp, "decide":
		return true
	}
	return false
}

// fallbackError marks a socket-transport failure eligible for the file
// mailbox fallback: only permission failures observed before any request
// bytes were sent.
type fallbackError struct{ cause error }

func (e *fallbackError) Error() string { return e.cause.Error() }
func (e *fallbackError) Unwrap() error { return e.cause }

var errRecapReplyLost = errors.New("reply recap publication outcome unknown")

// post delivers one CLI request. Reads and stable-ID mutations share one
// aggregate bounded budget: the caller's deadline clamped to 10s (so a
// longer caller deadline never extends the retry window) with saturating
// backoff 100/200/500/1000ms across transport retries, mailbox fallback,
// and daemon-restart busy responses. The underlying
// error cause and the exact sent state are preserved: once request bytes
// for a mutation were submitted, the final error reports an unknown
// outcome. Only a permission failure observed before any bytes were sent
// falls back from the socket to the mailbox. CI diagnostics carry this
// deadline into the daemon and stop retrying once a request is submitted.
func post(ctx context.Context, req Request) (Response, error) {
	if req.RequestID == "" {
		req.RequestID = uuid.NewString()
	}
	bounded := ctx
	if deadline, ok := ctx.Deadline(); !ok || deadline.Sub(time.Now()) > retryWindow {
		var cancel context.CancelFunc
		bounded, cancel = context.WithTimeout(ctx, retryWindow)
		defer cancel()
	}
	budget := time.Now().Add(retryWindow)
	if req.Op == ciDiagnoseOp {
		deadline, _ := bounded.Deadline()
		req.DeadlineMS = deadline.UnixMilli()
	}
	sentAny := false
	final := func(resp Response, err error) (Response, error) {
		if err == nil && resp.Retryable {
			// The last attempt was a definitive busy reply, so the outcome is
			// known: keep the busy reason and attach only the cancellation or
			// budget cause, unless a prior transport already submitted request
			// bytes for a mutation (sentAny), in which transportOutcome reports
			// the unknown outcome.
			err = errors.New(resp.Error)
			if cerr := bounded.Err(); cerr != nil {
				err = errors.Join(err, cerr)
			} else if !time.Now().Before(budget) {
				err = errors.Join(err, context.DeadlineExceeded)
			}
			return Response{}, transportOutcome(req, sentAny, err)
		}
		if err == nil {
			return resp, nil
		}
		// Keep the exact context cause observable: a cancelled caller stays
		// context.Canceled (never misreported as DeadlineExceeded), and the
		// transport error plus the bounded budget expiry all stay matched
		// by errors.Is.
		if cerr := bounded.Err(); cerr != nil {
			err = errors.Join(err, cerr)
		} else if !time.Now().Before(budget) {
			err = errors.Join(err, context.DeadlineExceeded)
		}
		if req.Op == ciDiagnoseOp && sentAny {
			return Response{}, fmt.Errorf("worker: CI diagnostics reply unavailable: %w", err)
		}
		if req.Op == replyRecapOp && sentAny {
			return Response{}, errors.Join(errRecapReplyLost, err)
		}
		return Response{}, transportOutcome(req, sentAny, err)
	}
	for attempt := 0; ; attempt++ {
		resp, err, sent := postOnce(bounded, req)
		// A definitive non-error reply (including a busy one) proves no
		// mutation was admitted even if request bytes were written, so only
		// failed attempts accumulate the sent state.
		if err != nil {
			sentAny = sentAny || sent
		}
		if err == nil && !resp.Retryable {
			return resp, nil
		}
		if bounded.Err() != nil || !time.Now().Before(budget) || (sentAny && (req.Op == ciDiagnoseOp || req.Op == replyRecapOp)) {
			return final(resp, err)
		}
		// Retry only transient transport failures and busy responses;
		// anything else is final.
		if err != nil && !isTransientError(err) {
			var fb *fallbackError
			if !errors.As(err, &fb) {
				return final(resp, err)
			}
		}
		wait := postBackoffs[len(postBackoffs)-1]
		if attempt < len(postBackoffs) {
			wait = postBackoffs[attempt]
		}
		if remaining := time.Until(budget); wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-bounded.Done():
			timer.Stop()
			return final(resp, err)
		case <-timer.C:
		}
	}
}

// postOnce delivers one request over the best available transport. The
// bounded caller context covers everything, including the mailbox
// fallback, so a cancelled CLI never waits on a dead endpoint; legacy
// standalone mailbox callers keep their own cancellation via postTo
// directly.
func postOnce(ctx context.Context, req Request) (Response, error, bool) {
	socket := os.Getenv(envSocket)
	if socket != "" {
		resp, err, sent := postSocket(ctx, socket, os.Getenv(envToken), req)
		if err == nil {
			return resp, nil, sent
		}
		var fb *fallbackError
		if errors.As(err, &fb) && os.Getenv(envEndpoint) != "" {
			mailResp, mailErr, mailSent := postToAttempt(ctx, os.Getenv(envEndpoint), os.Getenv(envToken), req)
			// The mailbox error stays raw here: post's final outcome phrasing
			// is added exactly once above. The sent state is the union of both
			// transports, so a mutation published to the mailbox after a socket
			// EPERM fallback still reports an unknown outcome.
			return mailResp, mailErr, sent || mailSent
		}
		return Response{}, err, sent
	}
	if req.Op == ciDiagnoseOp || req.Op == replyRecapOp || req.Op == recordOp || req.Op == talkOp || req.Op == teamOp || personalOp(req.Op) || req.Op == recommendOp {
		return postToAttempt(ctx, os.Getenv(envEndpoint), os.Getenv(envToken), req)
	}
	resp, err := postTo(ctx, os.Getenv(envEndpoint), os.Getenv(envToken), req)
	return resp, err, false
}

// postSocket performs one socket attempt. A permission failure observed
// before any request bytes were sent is reported as a fallback error so
// the mailbox transport can take over; every other failure is returned
// with its exact cause and sent state for the caller's retry policy.
func postSocket(ctx context.Context, path, token string, req Request) (Response, error, bool) {
	if token == "" {
		return Response{}, fmt.Errorf("worker: %s is not set", envToken), false
	}
	if !isRequestID(req.RequestID) {
		return Response{}, errors.New("worker: request id must be a UUID"), false
	}
	resp, err, sent := postSocketOnce(ctx, path, token, req)
	if err != nil && !sent && isPermissionError(err) {
		if req.Op == replyRecapOp {
			return Response{}, &fallbackError{err}, sent
		}
		return Response{}, &fallbackError{fmt.Errorf("worker: dial worker socket %s: %s", path, redactToken(err.Error(), token))}, sent
	}
	return resp, err, sent
}

func postSocketOnce(ctx context.Context, path, token string, req Request) (resp Response, err error, sent bool) {
	dialCtx, cancel := context.WithTimeout(ctx, socketDialTimeout)
	conn, err := dialUnix(dialCtx, path)
	cancel()
	if err != nil {
		return Response{}, err, false
	}
	// Context cancellation must tear down a blocked connection.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		stop()
		_ = conn.Close()
	}()
	data, err := json.Marshal(requestEnvelope{Context: recordContext(token, req), Request: req})
	if err != nil {
		return Response{}, err, false
	}
	if len(data) > requestFileMax {
		return Response{}, errors.New("worker request exceeds 32 MiB"), false
	}
	_ = conn.SetWriteDeadline(socketDeadline(ctx))
	var wrote int
	wrote, err = conn.Write(data)
	if wrote > 0 {
		sent = true
	}
	if err != nil {
		return Response{}, err, sent
	}
	// Signal the end of the request body so the server's bounded read
	// observes EOF instead of blocking on a second message.
	if unix, ok := conn.(*net.UnixConn); ok {
		_ = unix.CloseWrite()
	}
	_ = conn.SetReadDeadline(socketDeadline(ctx))
	data, err = io.ReadAll(io.LimitReader(conn, maxResponseBytes+1))
	if int64(len(data)) > maxResponseBytes {
		return Response{}, errors.New("worker response exceeds the transport limit"), sent
	}
	if err != nil {
		// A disconnect with an empty body is retryable with the same
		// request ID, but a timeout is kept as-is so the caller still sees
		// the deadline cause (os.ErrDeadlineExceeded matches
		// context.DeadlineExceeded via errors.Is).
		if len(data) == 0 && !isTimeoutError(err) {
			err = io.EOF
		} else if len(data) > 0 {
			// Keep the transport cause alongside the truncated-body marker.
			err = errors.Join(fmt.Errorf("%w after %d bytes", io.ErrUnexpectedEOF, len(data)), err)
		}
		return Response{}, err, sent
	}
	if len(data) == 0 {
		return Response{}, io.EOF, sent
	}
	if err = json.Unmarshal(data, &resp); err != nil {
		return Response{}, fmt.Errorf("worker: unreadable response: %w", err), sent
	}
	return resp, nil, sent
}

func socketDeadline(ctx context.Context) time.Time {
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(time.Now().Add(socketIODeadline)) {
		return deadline
	}
	return time.Now().Add(socketIODeadline)
}

func isPermissionError(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES)
}

func isTransientError(err error) bool {
	return errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.Is(err, context.DeadlineExceeded) ||
		isTimeoutError(err)
}

func isTimeoutError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// The retry window and schedule are variables so tests can shrink them;
// the last backoff saturates instead of wrapping around.
var (
	retryWindow  = socketRetryWindow
	postBackoffs = []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 500 * time.Millisecond, time.Second}
)

// serveSocket accepts bounded one-request connections until ctx ends.
// Cancellation closes the listener and waits for every connection
// goroutine, so blocked reads never outlive the endpoint.
func serveSocket(ctx context.Context, listener *net.UnixListener, auth taskAuthorization, dispatch func(context.Context, string, Request) Response) error {
	var wg sync.WaitGroup
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer func() {
		stop()
		wg.Wait()
	}()
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			if isTransientError(err) {
				continue
			}
			return fmt.Errorf("worker: accept socket connection: %w", err)
		}
		connCtx, cancel := context.WithCancel(ctx)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer cancel()
			handleSocketConn(connCtx, conn, auth, dispatch)
		}()
	}
}

func handleSocketConn(ctx context.Context, conn *net.UnixConn, auth taskAuthorization, dispatch func(context.Context, string, Request) Response) {
	// Cancellation (including server shutdown) closes a blocked read.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		stop()
		_ = conn.Close()
	}()
	deadline := socketDeadline(ctx)
	_ = conn.SetReadDeadline(deadline)
	data, err := io.ReadAll(io.LimitReader(conn, requestFileMax+1))
	if int64(len(data)) > requestFileMax {
		respondSocket(conn, Response{Error: "worker request exceeds the transport limit"})
		return
	}
	if err != nil && len(data) == 0 {
		return // the client already sees the transport failure
	}
	var env requestEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		respondSocket(conn, Response{Error: "worker request is not valid JSON"})
		return
	}
	// Authentication precedes any journal inspection or dispatch.
	ctx, authorized := auth.authenticate(ctx, env, env.Request.RequestID)
	if !authorized {
		respondSocket(conn, Response{Error: errUnauthorized.Error()})
		return
	}
	// Socket writes require an explicit strict request ID; the mailbox
	// keeps boot compatibility by deriving the ID from the file name.
	if !isRequestID(env.Request.RequestID) {
		respondSocket(conn, Response{Error: "worker request id must be a UUID"})
		return
	}
	resp := dispatch(ctx, env.Request.RequestID, env.Request)
	respondSocket(conn, resp)
}

func respondSocket(conn *net.UnixConn, resp Response) {
	data, err := json.Marshal(resp)
	if err != nil || len(data) > maxResponseBytes {
		data = []byte(`{"error":"worker response exceeds the transport limit; request fewer log entries"}`)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(socketIODeadline))
	_, _ = conn.Write(data)
}
