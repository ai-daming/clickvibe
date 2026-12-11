// Package boardipc implements the local file IPC transport and the cv-board
// CLI for ClickVibe issue #447. The daemon side (Open) owns a private
// endpoint directory; the CLI side (Run) exchanges JSON envelopes through
// request and reply files under an os.Root, so no path ever escapes the
// endpoint and symlinks, FIFOs and hardlinks are rejected.
package boardipc

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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
	replyMax     = 40 << 20  // reply envelope limit: 100 escaped 64 KiB posts
	stdinMax     = 64 << 10  // post body limit
	callTimeout  = 5 * time.Second
)

// rawRequest is the payload for one call. op and body travel as strings; the
// remaining fields are the read filters.
type rawRequest struct {
	Op     string `json:"op"`
	Body   string `json:"body,omitempty"`
	Repo   string `json:"repo,omitempty"`
	Issue  int    `json:"issue,omitempty"`
	Query  string `json:"query,omitempty"`
	Limit  int    `json:"limit,omitempty"`
	Before int64  `json:"before,omitempty"`
}

// envelope wraps one raw request with the caller credential on the wire.
type envelope struct {
	Token   string          `json:"token"`
	Request json.RawMessage `json:"request"`
}

// reply is the wire envelope for one answer: exactly one of result/error.
// Result stays raw so numeric values keep full precision end to end.
type reply struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func names(id string) (request, claim, response string) {
	return "req-" + id + ".json", "claimed-" + id + ".json", "res-" + id + ".json"
}

// Open creates a private 0700 endpoint directory inside dir and serves
// requests there until cleanup. Each request file is consumed exactly once
// by renaming it to a claim name before dispatch; replies use per-request
// UUID names so concurrent calls never cross. cleanup is idempotent and
// removes only that endpoint (including any cv-board alias placed inside).
func Open(dir string, handler func(context.Context, string, json.RawMessage) (any, error)) (endpoint string, cleanup func(), err error) {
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
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve(ctx, root, handler)
	}()
	var once sync.Once
	cleanup = func() {
		once.Do(func() {
			stop()
			<-done
			_ = root.Close()
			_ = os.RemoveAll(endpoint)
		})
	}
	return endpoint, cleanup, nil
}

// serve polls the endpoint until ctx is done, claiming each request exactly
// once via an atomic rename and handling claimed requests sequentially.
func serve(ctx context.Context, root *os.Root, handler func(context.Context, string, json.RawMessage) (any, error)) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		entries, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			return
		}
		for _, entry := range entries {
			id, ok := requestID(entry.Name())
			if !ok || ctx.Err() != nil {
				continue
			}
			request, claim, response := names(id)
			if err := root.Rename(request, claim); err != nil {
				continue // someone else claimed it
			}
			handle(ctx, root, claim, response, handler)
		}
	}
}

func handle(ctx context.Context, root *os.Root, claim, response string, handler func(context.Context, string, json.RawMessage) (any, error)) {
	defer root.Remove(claim)
	data, err := readRegular(root, claim, requestMax)
	var env envelope
	if err == nil {
		if err = json.Unmarshal(data, &env); err != nil {
			err = errors.New("request is not valid JSON")
		}
	}
	var result any
	if err == nil && ctx.Err() == nil {
		result, err = handler(ctx, env.Token, env.Request)
	}
	resp := reply{}
	if err != nil {
		// Sanitize before the reply ever reaches the wire so the caller's
		// session token cannot leak back through a handler failure.
		resp = reply{Error: github.SummarizeDiagnostic(redact(err.Error(), env.Token))}
	} else {
		encoded, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			resp = reply{Error: marshalErr.Error()}
		} else {
			resp = reply{Result: encoded}
		}
	}
	data, err = json.Marshal(resp)
	if err != nil || len(data) > replyMax {
		data = []byte(`{"error":"reply exceeds the transport limit"}`)
	}
	writeAtomic(root, response, data)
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
	var repo, query string
	var issue, limit int
	var before int64
	var parseErr error
	switch cmd {
	case "read":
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
	req := rawRequest{Op: cmd, Repo: repo, Issue: issue, Query: query, Limit: limit, Before: before}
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
	wire, err := json.Marshal(envelope{Token: token, Request: data})
	if err != nil {
		return fmt.Errorf("boardipc request: %w", err)
	}
	if len(wire) > requestMax {
		return fmt.Errorf("boardipc request: envelope exceeds %d bytes", requestMax)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("boardipc request: %w", err)
	}
	id := uuid.NewString()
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
  cv-board read [--repo OWNER/REPO] [--issue N] [--query TEXT] [--limit N] [--before ID]
  cv-board post < notes.txt
  cv-board read|post --help

read lists matching posts from newest to oldest. post reads the UTF-8 body
from standard input, preserving newlines, up to 64 KiB. Both return JSON.

Read flags (all optional):
  --repo OWNER/REPO   managed repository (default: current repository)
  --issue N           issue number within that repository
  --query TEXT        literal substring to find in the post body
  --limit N           page size (default: 20, maximum: 100)
  --before ID         next_before from the previous page, with the same filters
`
