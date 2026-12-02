// Package daemonclient is the HTTP + SSE client for the ClickVibe Daemon
// Control API (docs/contracts/daemon-api.openapi.yaml). It is used by the
// feishu-bridge to talk to one or more apps/daemon nodes:
//
//   - discovery: NodeInfo / Discover build the owner/repo -> node routing map;
//   - snapshot:  Snapshot / Task mirror the task store for resync;
//   - mutations: Scan / Reply / Steer / Action carry Idempotency-Key headers
//     and are never retried by this client (callers own stable keys);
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
	// (approve_merge, resume, resolve_unmerged, cancel).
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

// Client talks to a single daemon node.
type Client struct {
	nodeID string
	base   string
	token  string
	http   *http.Client

	// initErr is set by New when the base URL is unusable; every request
	// deterministically fails with it instead of panicking.
	initErr error
}

// New creates a client for the daemon node identified by nodeID. baseURL may
// include a custom base path (e.g. "https://host/daemon"); endpoint paths are
// appended to it. httpClient is optional; when nil a fresh client without a
// global timeout is used (JSON requests are bounded by a short context
// deadline instead, so SSE streams can stay hot indefinitely). The returned
// client never follows cross-origin redirects.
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
	return c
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

// doJSON performs exactly one JSON round trip — mutations are never retried
// here; idempotency is the caller's job via stable keys. A short deadline is
// applied when ctx carries none.
func (c *Client) doJSON(ctx context.Context, method, path string, payload []byte, out any) error {
	return c.doJSONKey(ctx, method, path, payload, out, "")
}

// doJSONKey is doJSON with an optional idempotency key attached to the
// request. Mutations (Scan / Reply / Steer / Action) pass their caller's
// stable key; reads pass the empty string.
func (c *Client) doJSONKey(ctx context.Context, method, path string, payload []byte, out any, key string) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultJSONTimeout)
		defer cancel()
	}
	resp, err := c.send(ctx, method, path, payload, key)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONResponse+1))
	if err != nil {
		return fmt.Errorf("daemonclient: %s %s: read response: %w", method, path, err)
	}
	if len(body) > maxJSONResponse {
		return fmt.Errorf("daemonclient: %s %s: response exceeds %d bytes", method, path, maxJSONResponse)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeErrorResponse(resp.StatusCode, body)
	}
	if out == nil || len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("daemonclient: %s %s: decode response: %w", method, path, err)
	}
	return nil
}

// send performs a single HTTP round trip with bounded transport errors.
func (c *Client) send(ctx context.Context, method, path string, payload []byte, key string) (*http.Response, error) {
	req, err := c.newRequest(ctx, method, path, payload)
	if err != nil {
		return nil, err
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := c.http.Do(req)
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
// back to a bounded snippet so nothing unbounded is retained.
func decodeErrorResponse(status int, body []byte) error {
	apiErr := &Error{
		Status:  status,
		Code:    "http_error",
		Message: strings.TrimSpace(strconv.Itoa(status) + " " + http.StatusText(status)),
	}
	var wire struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &wire); err == nil && wire.Error.Code != "" {
		apiErr.Code = wire.Error.Code
		if wire.Error.Message != "" {
			apiErr.Message = wire.Error.Message
		}
		return apiErr
	}
	if snippet := strings.TrimSpace(string(body)); snippet != "" {
		if len(snippet) > maxErrorSnippet {
			snippet = snippet[:maxErrorSnippet]
		}
		apiErr.Message = snippet
	}
	return apiErr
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

// Steer serves POST /api/v1/tasks/{id}/steer.
func (c *Client) Steer(ctx context.Context, id, key string, command Command) error {
	return c.taskMutation(ctx, id, steerPath, key, command)
}

// Action serves POST /api/v1/tasks/{id}/actions/{action}; only the contract
// action names are accepted (approve_merge, resume, resolve_unmerged, cancel).
func (c *Client) Action(ctx context.Context, id, action, key string, command Command) error {
	if !allowedActions[action] {
		return fmt.Errorf("%w: %q", ErrUnsupportedAction, action)
	}
	return c.taskMutation(ctx, id, actionsPath+action, key, command)
}

// taskMutation posts a Command to a task endpoint with the idempotency key.
func (c *Client) taskMutation(ctx context.Context, id, suffix, key string, command Command) error {
	if id == "" {
		return fmt.Errorf("%w: empty task id", ErrInvalidArgument)
	}
	payload, err := json.Marshal(command)
	if err != nil {
		return fmt.Errorf("daemonclient: encode command: %w", err)
	}
	return c.mutate(ctx, http.MethodPost, taskPath+url.PathEscape(id)+suffix, key, payload)
}

// mutate performs exactly one mutation request, carrying the caller's stable
// Idempotency-Key. No retry happens at this layer.
func (c *Client) mutate(ctx context.Context, method, path, key string, payload []byte) error {
	if key == "" {
		return ErrMissingKey
	}
	return c.doJSONKey(ctx, method, path, payload, nil, key)
}

// allowedActions mirrors the contract enum for
// POST /api/v1/tasks/{id}/actions/{action}.
var allowedActions = map[string]bool{
	"approve_merge":    true,
	"resume":           true,
	"resolve_unmerged": true,
	"cancel":           true,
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
