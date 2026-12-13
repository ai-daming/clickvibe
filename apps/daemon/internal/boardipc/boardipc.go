// Package boardipc implements the local file IPC transport and the cv-board
// CLI for ClickVibe issue #447. The daemon side (Server.Open) owns a private
// endpoint directory; the CLI side (Run) exchanges JSON envelopes through
// request and reply files under an os.Root, so no path ever escapes the
// endpoint and symlinks, FIFOs and hardlinks are rejected.
//
// The request file omits the session token. Each request carries an
// HMAC-SHA256 proof over the request ID and exact payload, so a proof
// cannot authorize another call. Replay suppression is memory-only and
// bounded: only the most recent 64 accepted request IDs per endpoint
// suppress duplicate replays.
package boardipc

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
	"github.com/google/uuid"
)

// Environment variables wiring the CLI to its endpoint and credential.
const (
	EnvEndpoint = "CLICKVIBE_BOARD_ENDPOINT"
	EnvToken    = "CLICKVIBE_BOARD_TOKEN"
)

const (
	pollInterval = 50 * time.Millisecond
	requestMax   = 512 << 10 // request envelope limit
	replyMax     = 50 << 20
	stdinMax     = 64 << 10 // post body limit
	callTimeout  = 5 * time.Second
)

type rawRequest struct {
	Op       string  `json:"op"`
	Mine     bool    `json:"mine,omitempty"`
	Worker   string  `json:"worker,omitempty"`
	Body     string  `json:"body,omitempty"`
	QuoteIDs []int64 `json:"quote_ids,omitempty"`
	Repo     string  `json:"repo,omitempty"`
	Issue    int     `json:"issue,omitempty"`
	Query    string  `json:"query,omitempty"`
	Limit    int     `json:"limit,omitempty"`
	Before   int64   `json:"before,omitempty"`
}

// envelope wraps the plain request with its per-request proof.
type envelope struct {
	Proof   string          `json:"proof"`
	Request json.RawMessage `json:"request"`
}

// replayWindow bounds the recent accepted request IDs kept per endpoint to
// reject simple duplicate replays. IDs are in-memory only.
const replayWindow = 64

var errBadProof = errors.New("request proof is not valid")

// reply is the wire envelope for one answer: exactly one of result/error.
// Result stays raw so numeric values keep full precision end to end.
type reply struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func names(id string) (request, claim, response string) {
	return "req-" + id + ".json", "claimed-" + id + ".json", "res-" + id + ".json"
}

// Server owns one shared polling loop for all board endpoints. The server
// lock guards only the endpoint registrations; each endpoint serializes its
// own batches so a slow handler on one endpoint cannot block another.
type Server struct {
	mu        sync.Mutex
	endpoints map[string]*boardEndpoint // nil after shutdown starts
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// boardEndpoint is one private 0700 request directory plus its in-memory state.
type boardEndpoint struct {
	path    string
	root    *os.Root
	token   string
	handler func(context.Context, string, json.RawMessage) (any, error)
	ctx     context.Context
	cancel  context.CancelFunc

	closeOnce sync.Once
	mu        sync.Mutex
	closed    bool
	done      chan struct{} // non-nil while a batch is in flight
	seen      []string      // recent accepted request IDs, bounded by replayWindow

	// Idle gating: lastMod is the directory mtime sampled before the last
	// successful scan's ReadDir; a batch only starts when it changed, or the
	// bounded fallback elapsed since the last scan started.
	lastMod  time.Time
	lastScan time.Time
}

// idleRescan bounds how long an endpoint with an unchanged directory mtime
// may skip rescanning. It is a safety net for filesystems or corner cases
// where mtime does not move; requests may then wait up to this long.
const idleRescan = time.Second

// NewServer starts the shared polling loop that discovers requests in every
// registered endpoint until Close.
func NewServer() *Server {
	s := &Server{endpoints: make(map[string]*boardEndpoint), stop: make(chan struct{}), done: make(chan struct{})}
	go s.serve()
	return s
}

// serve polls all registered endpoints. It snapshots the registrations so
// endpoint work never runs under the server lock.
func (s *Server) serve() {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	defer close(s.done)
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
		}
		s.mu.Lock()
		snapshot := make([]*boardEndpoint, 0, len(s.endpoints))
		for _, ep := range s.endpoints {
			snapshot = append(snapshot, ep)
		}
		s.mu.Unlock()
		for _, ep := range snapshot {
			ep.scan()
		}
	}
}

// scan dispatches one batch for the endpoint unless it is closed or already
// has an active batch. At most one batch runs per endpoint at any time.
func (ep *boardEndpoint) scan() {
	ep.mu.Lock()
	if ep.closed || ep.done != nil {
		ep.mu.Unlock()
		return
	}
	info, err := ep.root.Stat(".")
	if err != nil {
		ep.mu.Unlock()
		return
	}
	mod := info.ModTime()
	if mod.Equal(ep.lastMod) && time.Since(ep.lastScan) < idleRescan {
		ep.mu.Unlock()
		return
	}
	done := make(chan struct{})
	ep.done = done
	ep.mu.Unlock()
	go ep.batch(done, mod)
}

// batch claims pending request files via an atomic
// rename. ctx cancellation (through Close) stops further dispatch. The mod
// timestamp was sampled before the ReadDir below; it is recorded only after a
// successful directory read, so mtime changes racing the scan still trigger a
// rescan on the next tick.
func (ep *boardEndpoint) batch(done chan struct{}, mod time.Time) {
	defer func() {
		ep.mu.Lock()
		ep.done = nil
		ep.mu.Unlock()
		close(done)
	}()
	entries, err := fs.ReadDir(ep.root.FS(), ".")
	if err != nil {
		return // leave lastMod stale so the next tick retries the scan
	}
	ep.mu.Lock()
	ep.lastMod = mod
	ep.lastScan = time.Now()
	ep.mu.Unlock()
	for _, entry := range entries {
		id, ok := requestID(entry.Name())
		if !ok || ep.ctx.Err() != nil {
			continue
		}
		request, claim, response := names(id)
		if err := ep.root.Rename(request, claim); err != nil {
			continue // someone else claimed it
		}
		ep.handle(ep.ctx, id, claim, response)
	}
}

// requestProof signs the canonical request ID and exact JSON payload.
func requestProof(token, id string, payload json.RawMessage) string {
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte(id))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// accept records the request ID and reports whether it is a duplicate of a
// recent accepted request. The window is bounded and memory-only.
func (ep *boardEndpoint) accept(id string) bool {
	for _, seen := range ep.seen {
		if seen == id {
			return false
		}
	}
	ep.seen = append(ep.seen, id)
	if len(ep.seen) > replayWindow {
		ep.seen = ep.seen[len(ep.seen)-replayWindow:]
	}
	return true
}

// handle verifies the proof before the callback, then dispatches to the
// handler with the token from daemon memory. The reply is sanitized so the
// session token cannot leak back through a handler failure.
func (ep *boardEndpoint) handle(ctx context.Context, id, claim, response string) {
	defer ep.root.Remove(claim)
	data, err := readRegular(ep.root, claim, requestMax)
	var env envelope
	if err == nil {
		if err = json.Unmarshal(data, &env); err != nil {
			err = errors.New("request is not valid JSON")
		}
	}
	var result any
	if err == nil {
		if !hmac.Equal([]byte(env.Proof), []byte(requestProof(ep.token, id, env.Request))) {
			err = errBadProof
		} else if !ep.accept(id) {
			err = errors.New("request is a duplicate replay")
		}
	}
	if err == nil && ctx.Err() == nil {
		requestCtx, cancel := context.WithTimeout(ctx, callTimeout)
		result, err = ep.handler(requestCtx, ep.token, env.Request)
		cancel()
	}
	resp := reply{}
	if err != nil {
		// Sanitize before the reply ever reaches the wire so the caller's
		// session token cannot leak back through a handler failure.
		resp = reply{Error: github.SummarizeDiagnostic(redact(err.Error(), ep.token))}
	} else {
		encoded, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			resp = reply{Error: marshalErr.Error()}
		} else {
			resp = reply{Result: encoded}
		}
	}
	data, err = json.Marshal(resp)
	overLimit := err != nil || len(data) > replyMax
	if overLimit {
		data = []byte(`{"error":"reply exceeds the transport limit"}`)
	}
	if err := writeAtomic(ep.root, response, data); err != nil || overLimit || resp.Result == nil {
		return
	}
	if delivery, ok := result.(interface{ Delivered() }); ok {
		delivery.Delivered()
	}
}

// Open creates a private 0700 endpoint directory inside dir and registers it
// with the server's shared polling loop. Requests authenticate with
// their per-request HMAC proof. The returned
// cleanup is idempotent and removes only that endpoint (including any
// cv-board alias placed inside).
func (s *Server) Open(dir, token string, handler func(context.Context, string, json.RawMessage) (any, error)) (endpoint string, cleanup func(), err error) {
	base, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, fmt.Errorf("boardipc endpoint create: %w", err)
	}
	if base, err = filepath.EvalSymlinks(base); err != nil {
		return "", nil, fmt.Errorf("boardipc endpoint create: %w", err)
	}
	endpoint, err = os.MkdirTemp(base, "cv-board-")
	if err != nil {
		return "", nil, fmt.Errorf("boardipc endpoint create: %w", err)
	}
	root, err := os.OpenRoot(endpoint)
	if err != nil {
		_ = os.Remove(endpoint)
		return "", nil, fmt.Errorf("boardipc endpoint open: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ep := &boardEndpoint{
		path:    endpoint,
		root:    root,
		token:   token,
		handler: handler,
		ctx:     ctx,
		cancel:  cancel,
	}
	s.mu.Lock()
	if s.endpoints == nil {
		s.mu.Unlock()
		ep.close()
		return "", nil, errors.New("boardipc endpoint create: server is closed")
	}
	s.endpoints[endpoint] = ep
	s.mu.Unlock()
	cleanup = func() {
		ep.close()
		s.mu.Lock()
		delete(s.endpoints, endpoint)
		s.mu.Unlock()
	}
	return endpoint, cleanup, nil
}

// close cancels the endpoint context outside its lock, waits for any active
// handler batch, then closes the root and removes the private path. The
// sync.Once joins simultaneous callers (Server.Close and the per-endpoint
// cleanup) onto one actual teardown. Idempotent.
func (ep *boardEndpoint) close() {
	ep.closeOnce.Do(func() {
		ep.mu.Lock()
		ep.closed = true
		done := ep.done
		ep.mu.Unlock()
		ep.cancel()
		if done != nil {
			<-done
		}
		_ = ep.root.Close()
		_ = os.RemoveAll(ep.path)
	})
}

// Close stops new registrations, stops the polling loop, then cleans every
// current endpoint. Idempotent.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		endpoints := s.endpoints
		s.endpoints = nil
		close(s.stop)
		s.mu.Unlock()
		<-s.done
		for _, ep := range endpoints {
			ep.close()
		}
	})
}

func requestID(name string) (string, bool) {
	id, ok := strings.CutPrefix(name, "req-")
	if !ok {
		return "", false
	}
	id, ok = strings.CutSuffix(id, ".json")
	if !ok {
		return "", false
	}
	parsed, err := uuid.Parse(id)
	return id, err == nil && parsed.String() == id
}

func writeAtomic(root *os.Root, name string, data []byte) error {
	tmp := ".tmp-" + uuid.NewString()
	file, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	n, writeErr := file.Write(data)
	if n != len(data) && writeErr == nil {
		writeErr = io.ErrShortWrite
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

func readRegular(root *os.Root, name string, limit int64) ([]byte, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, errors.New("entry is not a private regular file")
	}
	file, err := sysproc.OpenReadNoFollow(root, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, info) || !info.Mode().IsRegular() || !sysproc.HasSingleLink(info) {
		return nil, errors.New("entry is not a private regular file")
	}
	if info.Size() > limit {
		return nil, errors.New("entry exceeds the byte limit")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("entry exceeds the byte limit")
	}
	return data, err
}

// sanitizedError carries a redacted, single-line message while keeping the
// underlying cause reachable through Unwrap for errors.Is checks.
type sanitizedError struct {
	msg   string
	cause error
}

func (e *sanitizedError) Error() string { return e.msg }
func (e *sanitizedError) Unwrap() error { return e.cause }

// Run is the cv-board CLI entry point. It never writes to stderr: the
// returned error is a single redacted, bounded line whose Unwrap keeps the
// original cause (for example context.Canceled) identifiable.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, _ io.Writer) error {
	err := run(ctx, args, stdin, stdout)
	if err == nil {
		return nil
	}
	// Strip the token before bounding the message.
	return &sanitizedError{
		msg:   github.SummarizeDiagnostic(redact(err.Error(), os.Getenv(EnvToken))),
		cause: err,
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 || (args[0] != "read" && args[0] != "post") {
		return errors.New("boardipc flags: usage: cv-board read|post [--help]")
	}
	cmd := args[0]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var repo, query, worker string
	var mine bool
	var issue, limit int
	var before int64
	var quoteIDs []int64
	var parseErr error
	switch cmd {
	case "read":
		fs.BoolVar(&mine, "mine", false, "only my posts")
		fs.StringVar(&worker, "worker", "", "public posts by Worker identity")
		fs.StringVar(&repo, "repo", "", "repository name")
		fs.IntVar(&issue, "issue", 0, "issue number")
		fs.StringVar(&query, "query", "", "search query")
		fs.IntVar(&limit, "limit", 0, "maximum number of results")
		fs.Int64Var(&before, "before", 0, "only entries before this cursor ID")
		parseErr = parseArgs(fs, args[1:])
		if parseErr != nil && parseErr != errHelpRequest {
			return parseErr
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("boardipc flags: unexpected argument %q", fs.Arg(0))
		}
	case "post":
		fs.Func("quote", "existing post ID", func(value string) error {
			source, err := strconv.ParseInt(value, 10, 64)
			if err != nil || source <= 0 {
				return errors.New("quote requires a positive post ID")
			}
			quoteIDs = append(quoteIDs, source)
			return nil
		})
		parseErr = parseArgs(fs, args[1:])
		if parseErr != nil && parseErr != errHelpRequest {
			return parseErr
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("boardipc flags: post accepts no positional arguments, got %q", fs.Arg(0))
		}
	}
	if issue < 0 || limit < 0 || before < 0 {
		return errors.New("boardipc flags: --issue, --limit and --before must be non-negative")
	}
	if parseErr == errHelpRequest {
		if _, err := fmt.Fprint(stdout, helpText); err != nil {
			return fmt.Errorf("boardipc help: %w", err)
		}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	endpoint := os.Getenv(EnvEndpoint)
	if endpoint == "" {
		return fmt.Errorf("boardipc environment: %s is not set", EnvEndpoint)
	}
	token := os.Getenv(EnvToken)
	if token == "" {
		return fmt.Errorf("boardipc environment: %s is not set", EnvToken)
	}
	req := rawRequest{Op: cmd, Mine: mine, Worker: worker, Repo: repo, Issue: issue, Query: query, Limit: limit, Before: before}
	if cmd == "post" {
		data, err := io.ReadAll(io.LimitReader(stdin, stdinMax+1))
		if err != nil {
			return fmt.Errorf("boardipc stdin: %w", err)
		}
		if int64(len(data)) > stdinMax {
			return fmt.Errorf("boardipc stdin: post body exceeds %d bytes", stdinMax)
		}
		if !utf8.Valid(data) {
			return errors.New("boardipc stdin: post body is not valid UTF-8")
		}
		req.Body = string(data)
		req.QuoteIDs = quoteIDs
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return call(ctx, endpoint, token, req, stdout)
}

// parseArgs parses CLI flags, treating the flag package's built-in --help
// interception as a valid help request.
func parseArgs(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return errHelpRequest
		}
		return fmt.Errorf("boardipc flags: %w", err)
	}
	return nil
}

var errHelpRequest = errors.New("help requested")

// call publishes one request under the endpoint root and waits, always
// bounded by a 5 second deadline, for its uniquely named reply.
func call(ctx context.Context, endpoint, token string, req rawRequest, stdout io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if !filepath.IsAbs(endpoint) || filepath.Clean(endpoint) != endpoint {
		return errors.New("boardipc connect: endpoint must be a canonical absolute directory")
	}
	info, err := os.Lstat(endpoint)
	if err != nil {
		return fmt.Errorf("boardipc connect: %w", err)
	}
	root, err := os.OpenRoot(endpoint)
	if err != nil {
		return fmt.Errorf("boardipc connect: %w", err)
	}
	defer root.Close()
	if opened, err := root.Stat("."); err != nil || !os.SameFile(info, opened) || !opened.IsDir() || opened.Mode().Perm() != 0o700 {
		return errors.New("boardipc connect: endpoint must be a private 0700 directory")
	}
	data, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("boardipc request: %w", err)
	}
	// The request ID is generated before the envelope so the proof can bind
	// the canonical UUID to the exact payload. The token never enters the
	// envelope: it only keys the per-request HMAC proof.
	id := uuid.NewString()
	wire, err := json.Marshal(envelope{Proof: requestProof(token, id, data), Request: data})
	if err != nil {
		return fmt.Errorf("boardipc request: %w", err)
	}
	if len(wire) > requestMax {
		return fmt.Errorf("boardipc request: envelope exceeds %d bytes", requestMax)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("boardipc request: %w", err)
	}
	request, _, response := names(id)
	if err := writeAtomic(root, request, wire); err != nil {
		return fmt.Errorf("boardipc request: %w", err)
	}
	defer func() {
		_ = root.Remove(request)
		_ = root.Remove(response)
	}()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		data, err := readRegular(root, response, replyMax)
		if err == nil {
			var resp reply
			if err := json.Unmarshal(data, &resp); err != nil {
				return fmt.Errorf("boardipc reply: %w", err)
			}
			if resp.Error != "" {
				return fmt.Errorf("boardipc reply: %s", resp.Error)
			}
			if _, err := stdout.Write(append(resp.Result, '\n')); err != nil {
				return fmt.Errorf("boardipc reply: %w", err)
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("boardipc reply: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("boardipc reply: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// redact produces a single-line, token-free diagnostic.
func redact(msg, token string) string {
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "[redacted]")
	}
	return strings.ReplaceAll(msg, "\n", " ")
}

const helpText = `cv-board — ClickVibe message board

Usage:
  cv-board read [--mine | --worker ID] [--repo OWNER/REPO] [--issue N] [--query TEXT] [--limit N] [--before ID]
  cv-board post [--quote ID ...] < notes.txt
  cv-board read|post --help

read lists matching posts from newest to oldest. Use author_display for the
author name or its ID when no label is available. post reads the UTF-8 body
from standard input, preserving newlines, up to 64 KiB. Both return JSON.

Post flag (optional):
  --quote ID   reference an existing post, including your own or another managed
               project's. Repeat in order, up to 20: --quote 33 --quote 34.
               Reads show one level of excerpts; quoting sends no notification.

Read flags (all optional):
  --repo OWNER/REPO   managed repository (default: current repository)
  --issue N           issue number within that repository
  --query TEXT        literal substring to find in the post body
  --mine              only my posts, including earlier assignments under my Worker identity
  --worker ID         Lead: public posts by a Worker in this project, by permanent ID
  --limit N           page size (default: 20, maximum: 100)
  --before ID         next_before from the previous page, with the same filters
`
