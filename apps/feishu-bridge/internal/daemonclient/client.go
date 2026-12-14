// Package daemonclient is the HTTP + SSE client for the ClickVibe Daemon
// Control API (docs/contracts/daemon-api.openapi.yaml). It is used by the
// feishu-bridge to talk to one or more apps/daemon nodes:
//
//   - discovery: NodeInfo / Discover build the owner/repo -> node routing map;
//   - snapshot:  Snapshot / Task mirror the task store for resync;
//   - mutations: Scan / Reply / Steer / Action carry Idempotency-Key headers
//     and are never retried by this client (callers own stable keys). They
//     never follow redirects and their bodies are sent non-rewindable so
//     net/http's transport cannot silently replay them on a reused
//     connection;
//   - streaming: Stream subscribes to GET /api/v1/events/stream with
//     Last-Event-ID resume support; cursor bookkeeping stays with the caller.
//
// All requests carry the opaque Bearer token. Cross-origin redirects are
// rejected so the token can never be forwarded to another host. The token is
// never logged or embedded in error values.
package daemonclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// API endpoint paths (relative to the daemon base URL, possibly behind a
// custom base path that is part of the configured base URL).
const (
	nodeInfoPath     = "/api/v1/node/info"
	listTasksPath    = "/api/v1/tasks"
	taskPath         = "/api/v1/tasks/" // + escaped id
	scanPath         = "/api/v1/discovery/scan"
	replyPath        = "/reply"    // + taskPath
	steerPath        = "/steer"    // + taskPath
	actionsPath      = "/actions/" // + taskPath + action
	eventsStreamPath = "/api/v1/events/stream"
)

// defaultJSONTimeout bounds JSON API requests when the caller passes a
// context without a deadline. Streaming (Stream) deliberately never gets a
// duration-based timeout: it stays hot until the context is done or the
// server closes the stream.
var defaultJSONTimeout = 10 * time.Second

// defaultResponseHeaderTimeout bounds how long the default transport waits
// for response headers (connect + write + first byte). It never caps the
// body of a response, so SSE streams are unaffected.
const defaultResponseHeaderTimeout = 10 * time.Second

const (
	// maxJSONResponse bounds JSON API response bodies.
	maxJSONResponse = 16 << 20
	// maxErrorBody bounds error response bodies kept for error messages.
	maxErrorBody = 64 << 10
	// maxErrorSnippet bounds non-JSON error bodies embedded in messages.
	maxErrorSnippet = 256
	// maxErrorMessage bounds daemon-provided JSON error messages kept in
	// *Error. Both bounds count runes of the sanitized (single-line,
	// redacted) text.
	maxErrorMessage = 512
	// maxErrorCode bounds daemon-provided JSON error codes kept in *Error,
	// counted the same way (sanitized runes). Codes are short by contract;
	// the bound only guards against a misbehaving daemon.
	maxErrorCode = 64
	// maxRedirects bounds same-origin redirect chains.
	maxRedirects = 5
)

// Sentinels for deterministic client-side rejection. Callers can match them
// with errors.Is without parsing error strings.
var (
	// ErrInvalidArgument reports a malformed argument rejected before any
	// request is sent (empty task id, malformed repo key, ...).
	ErrInvalidArgument = errors.New("daemonclient: invalid argument")
	// ErrMissingKey reports a mutation invoked with an empty idempotency key.
	ErrMissingKey = errors.New("daemonclient: missing idempotency key")
	// ErrUnsupportedAction reports an action outside the contract enum
	// (approve_merge, resume, resolve_unmerged, cancel, retry_now, continue).
	ErrUnsupportedAction = errors.New("daemonclient: unsupported action")
	// ErrInvalidCursor reports a stream cursor that is not a non-negative
	// int64 decimal string.
	ErrInvalidCursor = errors.New("daemonclient: invalid cursor")
	// ErrNodeMismatch reports a node whose /node/info response carries a
	// different node id than the client was configured with.
	ErrNodeMismatch = errors.New("daemonclient: node id mismatch")
	// ErrRepoOwnership reports two different nodes claiming the same
	// owner/repo during Discover.
	ErrRepoOwnership = errors.New("daemonclient: conflicting repo ownership")
	// ErrInvalidRepo reports a malformed owner/repo key seen during Discover.
	ErrInvalidRepo = errors.New("daemonclient: invalid repo key")
)

// Error is a structured Control API failure. It is returned for every
// non-2xx response so callers can use errors.As and distinguish conflicts
// (Status == 409, e.g. CAS revision mismatch or idempotency key reuse) from
// other failures.
type Error struct {
	Status  int
	Code    string
	Message string
}

// Error implements the error interface.
func (e *Error) Error() string {
	return fmt.Sprintf("daemonclient: daemon status %d (%s): %s", e.Status, e.Code, e.Message)
}

// IsIdempotencyConflict distinguishes an occupied key from a state conflict.
func (e *Error) IsIdempotencyConflict() bool {
	return e.Status == http.StatusConflict && e.Code == "idempotency_key_conflict"
}

// IsContinueUnavailable distinguishes the typed refusal of a continue
// action (issue #478 continued rounds): the daemon only wakes a merged
// partial delivery, so any other state is refused with this code instead
// of the generic conflict.
func (e *Error) IsContinueUnavailable() bool {
	return e.Status == http.StatusConflict && e.Code == "continue_unavailable"
}

// Client talks to a single daemon node.
type Client struct {
	nodeID  string
	base    string
	token   string
	http    *http.Client
	mutHTTP *http.Client // mutations: never follows redirects

	// initErr is set by New when the base URL is unusable; every request
	// deterministically fails with it instead of panicking.
	initErr error
}

// New creates a client for the daemon node identified by nodeID. baseURL may
// include a custom base path (e.g. "https://host/daemon"); endpoint paths are
// appended to it. httpClient is optional; when nil a fresh client without a
// global timeout is used (JSON requests are bounded by a short context
// deadline instead, so SSE streams can stay hot indefinitely). The returned
// client never follows cross-origin redirects. Mutation requests
// additionally never follow any redirect (a 3xx is surfaced as a typed
// error) and carry a non-rewindable body so the transport cannot replay
// them.
func New(nodeID, baseURL, token string, httpClient *http.Client) *Client {
	c := &Client{nodeID: nodeID, token: token}
	base := strings.TrimSuffix(baseURL, "/")
	u, err := url.Parse(base)
	switch {
	case err != nil:
		// Never wrap the url.Parse error or echo the rejected URL: parse
		// errors embed the raw URL, which may contain credentials.
		c.initErr = fmt.Errorf("daemonclient: node %q: invalid base URL", nodeID)
	case u.Scheme != "http" && u.Scheme != "https":
		c.initErr = fmt.Errorf("daemonclient: node %q: base URL must be http(s)", nodeID)
	case u.Host == "":
		c.initErr = fmt.Errorf("daemonclient: node %q: base URL missing host", nodeID)
	case u.User != nil:
		c.initErr = fmt.Errorf("daemonclient: node %q: base URL must not carry credentials", nodeID)
	case u.RawQuery != "" || u.Fragment != "" || u.RawFragment != "":
		c.initErr = fmt.Errorf("daemonclient: node %q: base URL must not carry query or fragment", nodeID)
	default:
		c.base = base
	}
	c.http = redirectSafeClient(httpClient)
	c.mutHTTP = noRedirectClient(c.http)
	return c
}

// noRedirectClient derives a mutation client from hc (sharing its transport
// and settings) that hands every 3xx straight back to the caller instead of
// following it: a followed 307/308 would re-send the mutation body to the
// redirect target, applying the same mutation twice — something this client
// must never do.
func noRedirectClient(hc *http.Client) *http.Client {
	return &http.Client{
		Transport: hc.Transport,
		Jar:       hc.Jar,
		Timeout:   hc.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// redirectSafeClient wraps an injected http.Client (or a default one),
// keeping its transport/timeout settings but enforcing that redirects stay
// on the origin of the original request. Cross-origin redirects — the classic
// way an Authorization bearer token leaks to a different host — are refused
// before the redirected request is sent.
func redirectSafeClient(hc *http.Client) *http.Client {
	if hc == nil {
		hc = &http.Client{}
	}
	transport := hc.Transport
	if transport == nil {
		// Clone http.DefaultTransport so requests get sane defaults without
		// mutating the package-level transport. ResponseHeaderTimeout bounds
		// how long we wait for response headers; there is deliberately no
		// total-duration timeout so SSE streams can stay hot indefinitely.
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = defaultResponseHeaderTimeout
		transport = tr
	}
	return &http.Client{
		Transport: transport,
		Jar:       hc.Jar,
		Timeout:   hc.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) == 0 {
				return nil
			}
			if len(via) >= maxRedirects {
				return fmt.Errorf("daemonclient: stopped after %d redirects", maxRedirects)
			}
			origin := via[0].URL
			if req.URL.Scheme != origin.Scheme || req.URL.Host != origin.Host {
				return fmt.Errorf("daemonclient: refusing cross-origin redirect to %s", originRedirect(req))
			}
			return nil
		},
	}
}

// originRedirect renders a redirect target without credentials or query.
func originRedirect(req *http.Request) string {
	u := *req.URL
	u.User = nil
	u.RawQuery = ""
	return u.Redacted()
}

// ID returns the node id this client was configured with.
func (c *Client) ID() string { return c.nodeID }

// ErrorSummary bounds and redacts an error before rendering it outside the
// client. This also covers transport errors without a daemon Error envelope.
func (c *Client) ErrorSummary(err error) string {
	return sanitizeErrorText(c.token, err.Error(), maxErrorMessage+maxErrorCode+64)
}

// newRequest builds an authenticated request for an endpoint path appended to
// the configured base URL.
func (c *Client) newRequest(ctx context.Context, method, path string, body []byte) (*http.Request, error) {
	if err := c.initErr; err != nil {
		return nil, err
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rdr)
	if err != nil {
		return nil, fmt.Errorf("daemonclient: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// doJSON performs exactly one JSON round trip for a read: same-origin
// redirects are followed, cross-origin refused. A short deadline is applied
// when ctx carries none.
func (c *Client) doJSON(ctx context.Context, method, path string, payload []byte, out any) error {
	return c.roundTripJSON(ctx, false, method, path, payload, out, "")
}

// doMutationJSON performs exactly one mutation round trip. Mutations are
// never retried here (idempotency is the caller's job via stable keys),
// never follow redirects (a 3xx comes back as a typed error instead) and are
// sent with a non-rewindable body so net/http's transport cannot replay them
// on a reused connection.
func (c *Client) doMutationJSON(ctx context.Context, method, path string, payload []byte, out any, key string) error {
	return c.roundTripJSON(ctx, true, method, path, payload, out, key)
}

// doMutationRaw performs exactly one mutation round trip with a raw body and
// a caller-set request content type (intake-material uploads carry the
// material's own media type, never JSON). The same single-write guarantees
// as doMutationJSON apply: no retries, no redirect following, non-rewindable
// body.
func (c *Client) doMutationRaw(ctx context.Context, method, path, contentType string, body []byte, out any, key string) error {
	return c.roundTrip(ctx, true, method, path, contentType, body, out, key)
}

// roundTripJSON performs one HTTP round trip via the read or mutation path
// and decodes the JSON response.
func (c *Client) roundTripJSON(ctx context.Context, mutation bool, method, path string, payload []byte, out any, key string) error {
	contentType := ""
	if payload != nil {
		contentType = "application/json"
	}
	return c.roundTrip(ctx, mutation, method, path, contentType, payload, out, key)
}

// roundTrip performs one HTTP round trip via the read or mutation path with
// an explicit request content type and decodes the JSON response.
func (c *Client) roundTrip(ctx context.Context, mutation bool, method, path, contentType string, payload []byte, out any, key string) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultJSONTimeout)
		defer cancel()
	}
	resp, err := c.send(mutation, ctx, method, path, contentType, payload, key)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if mutation && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		// No-follow semantics handed the 3xx straight back: classify it so
		// callers see a deterministic redirect refusal with actionable
		// context, not a bare 30x (the daemon must not advertise new
		// mutation targets after the fact).
		return &Error{
			Status:  resp.StatusCode,
			Code:    "redirect_not_followed",
			Message: strconv.Itoa(resp.StatusCode) + " " + http.StatusText(resp.StatusCode),
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponse+1))
	if err != nil {
		return fmt.Errorf("daemonclient: %s %s: read response: %w", method, path, err)
	}
	if len(body) > maxJSONResponse {
		return fmt.Errorf("daemonclient: %s %s: response exceeds %d bytes", method, path, maxJSONResponse)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return c.decodeErrorResponse(resp.StatusCode, body)
	}
	if out == nil || len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("daemonclient: %s %s: decode response: %w", method, path, err)
	}
	return nil
}

// send performs a single HTTP round trip with bounded transport errors,
// via the mutation client (no redirects, non-rewindable body) when mutation
// is set, and via the regular read client otherwise. A non-empty
// contentType overrides the JSON default request content type.
func (c *Client) send(mutation bool, ctx context.Context, method, path, contentType string, payload []byte, key string) (*http.Response, error) {
	req, err := c.newRequest(ctx, method, path, payload)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if mutation {
		// The stable key stays on the wire for the daemon's idempotency
		// journal, but the body must not be rewindable: net/http treats a
		// request carrying Idempotency-Key with a GetBody-rewindable body
		// as replayable and silently re-POSTs it when a reused connection
		// fails before any bytes are written. Clearing GetBody (plus the
		// JSON body this client always sends, which makes the request
		// non-idempotent to the transport) keeps the replay decision
		// client-owned: this client never retries a mutation.
		req.GetBody = nil
	}
	hc := c.http
	if mutation {
		hc = c.mutHTTP
	}
	resp, err := hc.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("daemonclient: node %q: %s %s: %w", c.nodeID, method, path, err)
	}
	return resp, nil
}

// decodeErrorResponse converts a non-2xx response into *Error following the
// contract's Error schema {"error":{"code","message"}}; non-JSON bodies fall
// back to a bounded snippet so nothing unbounded is retained. Whatever text
// is surfaced (daemon code, daemon message or raw snippet) is sanitized: the
// configured daemon token and common credential formats are redacted, the
// result is flattened onto a single line and bounded in length (truncation
// keeps an ellipsis so cut diagnostics stay recognizable).
func (c *Client) decodeErrorResponse(status int, body []byte) error {
	apiErr := &Error{
		Status:  status,
		Code:    "http_error",
		Message: strconv.Itoa(status) + " " + http.StatusText(status),
	}
	var wire struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &wire); err == nil && wire.Error.Code != "" {
		apiErr.Code = sanitizeErrorText(c.token, wire.Error.Code, maxErrorCode)
		if wire.Error.Message != "" {
			apiErr.Message = sanitizeErrorText(c.token, wire.Error.Message, maxErrorMessage)
		}
		return apiErr
	}
	if snippet := strings.TrimSpace(string(body)); snippet != "" {
		apiErr.Message = sanitizeErrorText(c.token, snippet, maxErrorSnippet)
	}
	return apiErr
}

// redactedPlaceholder replaces every detected secret.
const redactedPlaceholder = "[REDACTED]"

// secretPattern pairs one common credential shape with its fixed redaction.
type secretPattern struct {
	re   *regexp.Regexp
	repl string
}

// secretPatterns covers the credential shapes most likely to appear in a
// misbehaving daemon's error output: bearer headers (including overlapping
// "Authorization: Bearer ...", "Bearer:..." and "Bearer=..." renderings),
// GitHub PATs, AWS access keys, Slack, OpenAI-style and Google API keys, plus
// key=value / JSON "key":"value" pairs whose name looks credential-bearing.
// The bearer rule runs before the key=value rule so the credential value is
// consumed first and can never be re-emitted as part of a pair match. This is
// a best effort net under the no-token-logging invariant, not a parser.
var secretPatterns = []secretPattern{
	{regexp.MustCompile(`(?i)\bbearer[\s:=]+[A-Za-z0-9._~+/=-]{6,}`), "Bearer " + redactedPlaceholder},
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{16,}\b`), redactedPlaceholder},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{16,}\b`), redactedPlaceholder},
	{regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), redactedPlaceholder},
	{regexp.MustCompile(`\bxox[a-z]-[A-Za-z0-9-]{8,}\b`), redactedPlaceholder},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`), redactedPlaceholder},
	{regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}\b`), redactedPlaceholder},
	{regexp.MustCompile(`(?i)\b(token|secret|password|passwd|api_?key|access_?key|access_?token|authorization)["']?\s*[:=]\s*("[^"]*"|[^\s,;&}]+)`), `$1=` + redactedPlaceholder},
}

// sanitizeErrorText redacts the configured daemon token (exact match first,
// when non-empty) and the common credential shapes, flattens the text onto a
// single line and bounds it to max runes (the final rune becomes an
// ellipsis when truncated). It is the single gate for credential-bearing
// daemon error text reaching callers.
func sanitizeErrorText(token, s string, max int) string {
	if token != "" {
		s = strings.ReplaceAll(s, token, redactedPlaceholder)
	}
	for _, sp := range secretPatterns {
		s = sp.re.ReplaceAllString(s, sp.repl)
	}
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > max {
		runes = append(runes[:max-1], '…')
		s = string(runes)
	}
	return s
}

// NodeInfo serves GET /api/v1/node/info.
func (c *Client) NodeInfo(ctx context.Context) (NodeInfo, error) {
	var info NodeInfo
	if err := c.doJSON(ctx, http.MethodGet, nodeInfoPath, nil, &info); err != nil {
		return NodeInfo{}, err
	}
	return info, nil
}

// Snapshot serves GET /api/v1/tasks. Cursor mirrors the wire stream_cursor
// (a non-negative int64 decimal string); it is kept as a string and only
// interpreted by the daemon.
func (c *Client) Snapshot(ctx context.Context) (Snapshot, error) {
	var snap Snapshot
	if err := c.doJSON(ctx, http.MethodGet, listTasksPath, nil, &snap); err != nil {
		return Snapshot{}, err
	}
	if snap.Cursor != "" && !validCursor(snap.Cursor) {
		return Snapshot{}, fmt.Errorf("%w: snapshot cursor %q", ErrInvalidCursor, snap.Cursor)
	}
	return snap, nil
}

// Task serves GET /api/v1/tasks/{id} (task detail with the pending
// attention, if any).
func (c *Client) Task(ctx context.Context, id string) (TaskDetail, error) {
	var detail TaskDetail
	if id == "" {
		return TaskDetail{}, fmt.Errorf("%w: empty task id", ErrInvalidArgument)
	}
	if err := c.doJSON(ctx, http.MethodGet, taskPath+url.PathEscape(id), nil, &detail); err != nil {
		return TaskDetail{}, err
	}
	return detail, nil
}

// ApprovalPaths serves GET /api/v1/tasks/{id}/approval-paths/{revision}?
// start={start}: a contiguous page of at most 20 saved protected-path
// literals beginning at the 1-based file index start, plus the approval's
// total count. Read-only; errors propagate for caller-owned retry policy.
func (c *Client) ApprovalPaths(ctx context.Context, id string, revision int64, start int) (ApprovalPaths, error) {
	var page ApprovalPaths
	switch {
	case id == "":
		return ApprovalPaths{}, fmt.Errorf("%w: empty task id", ErrInvalidArgument)
	case revision <= 0:
		return ApprovalPaths{}, fmt.Errorf("%w: revision %d must be positive", ErrInvalidArgument, revision)
	case start <= 0:
		return ApprovalPaths{}, fmt.Errorf("%w: start %d must be a positive 1-based file index", ErrInvalidArgument, start)
	}
	path := taskPath + url.PathEscape(id) + "/approval-paths/" + strconv.FormatInt(revision, 10) + "?start=" + strconv.Itoa(start)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &page); err != nil {
		return ApprovalPaths{}, err
	}
	return page, nil
}

// Scan serves POST /api/v1/discovery/scan with the caller's stable key as
// Idempotency-Key. An empty repo scans all configured repos (per contract).
func (c *Client) Scan(ctx context.Context, repo, key string) error {
	if key == "" {
		return ErrMissingKey
	}
	if repo != "" && !validRepoKey(repo) {
		return fmt.Errorf("%w: scan repo %q must be owner/repo", ErrInvalidArgument, repo)
	}
	payload, err := json.Marshal(map[string]string{"repo": repo})
	if err != nil {
		return fmt.Errorf("daemonclient: encode scan body: %w", err)
	}
	return c.mutate(ctx, http.MethodPost, scanPath, key, payload)
}

// Reply serves POST /api/v1/tasks/{id}/reply.
func (c *Client) Reply(ctx context.Context, id, key string, command Command) error {
	return c.taskMutation(ctx, id, replyPath, key, command)
}

// ReplyTask is Reply with the daemon's {task: ...} success envelope decoded,
// so callers can acknowledge from the response without a follow-up read.
// Exactly one POST is sent: the mutation is transactional and its
// idempotency journal row commits atomically server-side, so this client
// never retries and never back-fills the result with an extra GET (a caller
// that needs more freshness may do a bounded read itself). An empty 2xx
// body (or a missing/null task field) yields the zero Task and nil error.
func (c *Client) ReplyTask(ctx context.Context, id, key string, command Command) (Task, error) {
	return c.taskMutationTask(ctx, id, replyPath, key, command)
}

// Steer serves POST /api/v1/tasks/{id}/steer.
func (c *Client) Steer(ctx context.Context, id, key string, command Command) error {
	return c.taskMutation(ctx, id, steerPath, key, command)
}

// SteerTask is Steer with envelope decoding; see ReplyTask for the exact
// single-POST / no-retry / empty-body semantics.
func (c *Client) SteerTask(ctx context.Context, id, key string, command Command) (Task, error) {
	return c.taskMutationTask(ctx, id, steerPath, key, command)
}

// Action serves POST /api/v1/tasks/{id}/actions/{action}; only the contract
// action names are accepted (approve_merge, resume, resolve_unmerged,
// cancel, retry_now, continue).
func (c *Client) Action(ctx context.Context, id, action, key string, command Command) error {
	if !allowedActions[action] {
		return fmt.Errorf("%w: %q", ErrUnsupportedAction, action)
	}
	return c.taskMutation(ctx, id, actionsPath+action, key, command)
}

// ActionTask is Action with envelope decoding; see ReplyTask for the exact
// single-POST / no-retry / empty-body semantics.
func (c *Client) ActionTask(ctx context.Context, id, action, key string, command Command) (Task, error) {
	if !allowedActions[action] {
		return Task{}, fmt.Errorf("%w: %q", ErrUnsupportedAction, action)
	}
	return c.taskMutationTask(ctx, id, actionsPath+action, key, command)
}

// validateMutationTask applies the client-side validation shared by every
// task mutation variant and encodes the command payload, so the plain and
// envelope variants stay wire-identical by construction.
func validateMutationTask(id, suffix, key string, command Command) ([]byte, error) {
	if id == "" {
		return nil, fmt.Errorf("%w: empty task id", ErrInvalidArgument)
	}
	if key == "" {
		return nil, ErrMissingKey
	}
	body := struct {
		Command
		ReplySource string `json:"reply_source,omitempty"`
	}{Command: command}
	if suffix == replyPath {
		body.ReplySource = "feishu"
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("daemonclient: encode command: %w", err)
	}
	return payload, nil
}

// taskMutation posts a Command to a task endpoint with the idempotency key.
func (c *Client) taskMutation(ctx context.Context, id, suffix, key string, command Command) error {
	payload, err := validateMutationTask(id, suffix, key, command)
	if err != nil {
		return err
	}
	return c.mutate(ctx, http.MethodPost, taskPath+url.PathEscape(id)+suffix, key, payload)
}

// taskMutationTask is taskMutation with the success envelope decoded into a
// Task (see ReplyTask). It shares validateMutationTask with taskMutation and
// takes the same no-redirect, no-replay mutation path.
func (c *Client) taskMutationTask(ctx context.Context, id, suffix, key string, command Command) (Task, error) {
	payload, err := validateMutationTask(id, suffix, key, command)
	if err != nil {
		return Task{}, err
	}
	var envelope struct {
		Task Task `json:"task"`
	}
	if err := c.doMutationJSON(ctx, http.MethodPost, taskPath+url.PathEscape(id)+suffix, payload, &envelope, key); err != nil {
		return Task{}, err
	}
	return envelope.Task, nil
}

// mutate performs exactly one mutation request, carrying the caller's stable
// Idempotency-Key. No retry happens at this layer.
func (c *Client) mutate(ctx context.Context, method, path, key string, payload []byte) error {
	if key == "" {
		return ErrMissingKey
	}
	return c.doMutationJSON(ctx, method, path, payload, nil, key)
}

// allowedActions mirrors the contract enum for
// POST /api/v1/tasks/{id}/actions/{action}.
var allowedActions = map[string]bool{
	"approve_merge":    true,
	"resume":           true,
	"resolve_unmerged": true,
	"cancel":           true,
	// Issue #454/#455: retry-now advances one externally waiting task's
	// next attempt to now. Same authorization class as every other task
	// action: any authenticated Control API caller, no recovery consent.
	"retry_now": true,
	// Issue #478 continued rounds: continue starts the next round of a
	// merged partial delivery. Same authorization class as every other
	// task action; the daemon refuses every other state with the typed
	// continue_unavailable conflict.
	"continue": true,
}

// validRepoKey enforces owner/repo form (matching the daemon's own check).
func validRepoKey(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")
	return ok && owner != "" && name != "" && !strings.Contains(name, "/")
}

// validCursor reports whether s is a non-negative int64 decimal string
// (canonical digits only; the daemon accepts the same value via
// strconv.ParseInt with a non-negativity check).
func validCursor(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

// Discover probes every client's NodeInfo and builds the owner/repo ->
// client routing map. Repo keys are lowercased (routing is case-insensitive
// per design). It rejects, deterministically (clients visited in sorted node
// id order, repos sorted within a node):
//
//   - a node reporting a node id different from the client's ID (ErrNodeMismatch);
//   - two different nodes claiming the same repo (ErrRepoOwnership);
//   - malformed repo keys in a node's listing (ErrInvalidRepo).
func Discover(ctx context.Context, clients map[string]*Client) (map[string]*Client, error) {
	routing := make(map[string]*Client, len(clients))
	ids := make([]string, 0, len(clients))
	for id := range clients {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		c := clients[id]
		if c == nil {
			return nil, fmt.Errorf("daemonclient: nil client registered for node %q", id)
		}
		info, err := c.NodeInfo(ctx)
		if err != nil {
			return nil, fmt.Errorf("daemonclient: discover node %q: %w", id, err)
		}
		if info.NodeID != c.ID() {
			return nil, fmt.Errorf("%w: node %q reported node id %q", ErrNodeMismatch, id, info.NodeID)
		}
		repos := append([]string(nil), info.Repos...)
		sort.Strings(repos)
		for _, repo := range repos {
			key := strings.ToLower(repo)
			if !validRepoKey(key) {
				return nil, fmt.Errorf("%w: node %q reported %q", ErrInvalidRepo, id, repo)
			}
			if prev, ok := routing[key]; ok {
				if prev == c {
					continue
				}
				first, second := prev.ID(), c.ID()
				if first > second {
					first, second = second, first
				}
				return nil, fmt.Errorf("%w: repo %q claimed by nodes %q and %q", ErrRepoOwnership, key, first, second)
			}
			routing[key] = c
		}
	}
	return routing, nil
}

// isEventStreamContentType checks the SSE response content type per contract.
func isEventStreamContentType(ct string) bool {
	mediaType, _, err := mime.ParseMediaType(ct)
	return err == nil && strings.EqualFold(mediaType, "text/event-stream")
}
