// Package node handles the execution protocol and process lifetime.
// No package in this dependency tree needs the project store or SQLite.
package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

var errLeaseExpired = errors.New("execution lease expired")

// heartbeatGrace bounds the Runner's claim-renewal window, the tick
// attempt, and the send loop's default time-since-contact bound.
const heartbeatGrace = 50 * time.Second

type revokedError struct{}

func (*revokedError) Error() string       { return "server revoked execution claim" }
func (*revokedError) WriteRejected() bool { return true }

var ErrRevoked = &revokedError{}

var errRestart = errors.New("server restart marker")

// Keep the bounded diagnostic for the Team and its typed retry decision.
// A remote HTTP body is never suitable for a process log.
type serverFailure struct {
	msg       string
	status    int
	transient bool
	// eventIDConflict is the typed fact decided from the exact trimmed
	// response body before any formatting: the archive endpoint answers
	// the body "event ID conflict" and nothing else for a colliding event
	// ID. Sanitization and the diagnostic bound may alter msg afterwards,
	// never this fact; a truncated or unreadable body carries no fact.
	eventIDConflict bool
}

func (e *serverFailure) Error() string   { return e.msg }
func (e *serverFailure) Transient() bool { return e.transient }

// WriteRejected distinguishes a response that definitively refused the write
// before applying it from a transport failure whose outcome is unknown. A
// 4xx response (other than 408) means the Server answered and kept nothing.
func (e *serverFailure) WriteRejected() bool {
	return e.status >= 400 && e.status < 500 && e.status != http.StatusRequestTimeout
}
func (e *serverFailure) LogValue() slog.Value {
	return slog.StringValue(fmt.Sprintf("HTTP %d", e.status))
}

// attemptTimeout reports a single request attempt's own client-side
// deadline firing while the caller's parent context stayed alive (#1110).
// doOnce builds the typed value at the two sources where the child
// context can end the attempt — the HTTP round trip and the body read of
// a successful response — so only the real per-attempt deadline ever
// classifies this way; a transport-internal os.ErrDeadlineExceeded under
// a live child context is a foreign deadline and keeps its existing
// transport handling.
type attemptTimeout struct{ cause error }

func (e *attemptTimeout) Error() string { return e.cause.Error() }
func (e *attemptTimeout) Unwrap() error { return e.cause }

// attemptDeadlineFired reports that the per-attempt child context expired
// of its own deadline while the parent context stayed live.
func attemptDeadlineFired(parent, child context.Context) bool {
	return child.Err() == context.DeadlineExceeded && parent.Err() == nil
}

// readTimeoutError is one of the three idempotent project-state reads
// (comments, issue, base) whose bounded attempts all timed out
// client-side. The typed transient marker routes it to the Team's
// existing auto-wait recovery; a read never claims a write was attempted,
// and WriteWasAttempted stays false by construction (#1110).
type readTimeoutError struct{ msg string }

func (e *readTimeoutError) Error() string   { return e.msg }
func (e *readTimeoutError) Transient() bool { return true }

// timedOutRead reports an exhausted per-attempt deadline on one of the
// three idempotent project-state reads. A timed-out write is never
// replayed, so only these operations gain the bounded timeout retry and
// the typed transient marker (#1110).
func timedOutRead(op string, err error) bool {
	if _, ok := err.(*attemptTimeout); !ok {
		return false
	}
	switch opName(op) {
	case "comments", "issue", "base":
		return true
	}
	return false
}

type Client struct {
	runnerID        string
	runnerName      string
	goBuildCache    string     // this installation's managed Go build cache path; feeds the claim-poll environment observation
	envObsMu        sync.Mutex // serializes the claim-poll environment observation memo
	envObs          p.EnvObservation
	envObsAt        time.Time
	observeOverride func() p.EnvObservation // test hook; nil in production
	storageAt       time.Time               // advanced only by the serial storage reporter
	// capsRouteUnsupported marks an older Server's definitive refusal of
	// the capability heartbeat route (#1064); a transport-level unknown
	// outcome never sets it. It is no longer sticky for the Runner's whole
	// lifetime: after a short backoff the capabilities route is retried, so
	// a Server upgraded mid-lifecycle is picked up without a restart.
	capsRouteUnsupported atomic.Bool
	// capsRouteRetryAt is the unix-nano instant when the capabilities
	// route may be retried after a definitive 404; zero while the route is
	// trusted. Written only next to capsRouteUnsupported.
	capsRouteRetryAt atomic.Int64
	// capProbe memoizes the platform-verify entry observation (#1064),
	// re-probed at most once per TTL so the heartbeat loop never launches
	// a probe process every beat.
	// attemptTimeout, retryWindow: focused-test seams, private to this
	// package. attemptTimeout overrides the ordinary per-attempt request
	// bound in doOnce; retryWindow overrides the send loop's
	// time-since-contact bound. Zero means the production default, and
	// production code never writes either field (#1110).
	attemptTimeout time.Duration
	retryWindow    time.Duration

	capProbeMu     sync.Mutex
	capProbeState  string
	capProbeReason string
	capProbeAt     time.Time
	// models is this Runner's configured model command selection, the
	// exact argv source the Team launch uses; the capability probe reads
	// it to find the real native CLI it may observe (#1064).
	models p.Models
	// cliProbe holds the latest completed #1079 AI CLI / custom path probe
	// pass, published by its own goroutine; the heartbeat reads it
	// atomically, so a slow pass never delays a beat.
	cliProbe atomic.Pointer[cliProbeResult]
	// pathsCfg holds the Server's current pushed-path configuration
	// (#1082), the authoritative downlink this Runner probes and reports
	// against; pathsProbe holds the latest completed probe pass for it.
	// Both publish atomically, so a slow remote probe never delays a beat,
	// and a pass that outlives its revision is discarded instead of
	// overwriting a newer configuration. pathsMu binds configuration
	// installation and result publication into single atomic steps: a
	// pass's liveness check and its store happen under the same lock as a
	// newer revision's install, so a paused late pass can never overwrite
	// a newer pass's result with a stale one — the stale revision would
	// then shadow the current one forever and never be re-probed.
	pathsCfg   atomic.Pointer[p.ExpectedPathConfig]
	pathsProbe atomic.Pointer[pathsProbeResult]
	pathsMu    sync.Mutex
	// pathsPublishDirty records that the last Runner→Team live publication
	// (#1198) failed and the file still holds the previous publication. A
	// later beat or the resend of the owned revision repairs it, so a
	// failed write never leaves a since-revoked directory list in effect
	// indefinitely.
	pathsPublishDirty atomic.Bool
	// toolchainPaths is this Runner's local toolchain_paths declarations
	// (#1198), the second source of the development-tool directory snapshot
	// published to the active Teams beside the pushed configuration.
	toolchainPaths []string
	// pathsRouteUnsupported marks an older Server's definitive refusal of
	// the heartbeat-paths route (#1082); after the same short backoff the
	// route is retried, so a Server upgraded mid-lifecycle starts
	// receiving the path-push fields again without a Runner restart.
	pathsRouteUnsupported atomic.Bool
	pathsRouteRetryAt     atomic.Int64
	// cliReasonSupport records that the Server has proven — via the
	// heartbeat-paths downlink marker (#1132) — that its reason allowlist
	// accepts CLIReasonRuntimeMissing. Until proven, and again whenever a
	// definitive Server answer lacks the marker, every uplink capability
	// block degrades runtime-missing to the conservative sandbox-refused.
	// A transport-level unknown outcome never changes it, and a Client
	// restart starts unproven, so the first beat after a reconnect is
	// degraded and re-proven from the Server's own answer.
	cliReasonSupport atomic.Bool
	// beatNow coalesces at most one prompt-beat request; a completed
	// probe asks for an immediate report instead of waiting the interval.
	beatNow                 chan struct{}
	server, token, key, dir string
	http                    *http.Client
	git                     *claimGit
	logs                    sync.Mutex
	progressMu              sync.Mutex
	progressConfigured      bool
	progressRef             string
	progressExpected        string
	progressFormat          string
	progressClaimed         *p.JobProgress
	progressSaved           *p.JobProgress // last confirmed uploaded progress snapshot
	progressParallel        bool
	snapMu                  sync.Mutex // serializes the tick sampler registration
	teamSample              func() *p.TeamSnapshot
	// bgLog receives the background failures that never reach an error
	// return. NewClient seeds it with the process default; only Execute
	// replaces it, before the client is shared with any goroutine.
	bgLog *slog.Logger
	// selection is the negotiated credential-selection transport capability
	// (#1194): the peer's bootstrap answer and its definite private-ingress
	// refusal decide whether the private kind rides the wire. See
	// selection_transport.go.
	selection   selectionPeer
	reportFault func(string, error)
}

func NewClient(url, token, claim, dir string) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// Each POST dials a fresh connection so a stale idle socket cannot lose a write during shutdown.
	tr.DisableKeepAlives = true
	return &Client{server: strings.TrimSuffix(url, "/"), token: token, key: claim, dir: dir, beatNow: make(chan struct{}, 1), bgLog: slog.Default(), http: &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *Client) post(ctx context.Context, op string, in, out any) error {
	return c.send(ctx, op, in, out, true)
}

// opName strips an operation's query suffix so retry and timeout
// classification sees the route, not its parameters.
func opName(op string) string {
	name, _, _ := strings.Cut(op, "?")
	return name
}

// canRetry permits retries only for transport-level EOF/reset/refused/broken-pipe
// errors that match a retry-safe operation class: reads, claim renewal, and
// the event write (deduplicated by its request ID). A dial failure retries
// for every operation — nothing was written — while ambiguous writes
// (spec, propose, review, result) are never replayed.
func canRetry(op string, err error) bool {
	// An observed attempt deadline is exclusive of the legacy transport
	// replay: its cause may be EOF/reset/refused/dial-shaped (Unwrap
	// exposes it), but the attempt already consumed its own bounded
	// window, so only timedOutRead may ever route it again (#1110).
	if _, deadline := err.(*attemptTimeout); deadline {
		return false
	}
	transport := errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) ||
		platformTransportError(err)
	if !transport {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true // connection never established: nothing was written
	}
	switch opName(op) {
	case "base", "feedback", "comments", "platforms", "issue", "proposal", "reviews", "tick", "event", "board",
		"platform-verify/receipt", "runner-capabilities":
		return true // reads, claim renewal, and dedup-ID-guarded writes
	}
	return false // ambiguous writes must never be replayed
}

func (c *Client) send(ctx context.Context, op string, in, out any, wait bool) error {
	return c.sendWithCapability(ctx, op, in, out, wait, false)
}

func (c *Client) sendWithCapability(ctx context.Context, op string, in, out any, wait, supportsParallelProgress bool) error {
	data, err := json.Marshal(in)
	if op == "tick" && (err != nil || len(data) > p.MaxSnapshotBytes) {
		data, err = []byte("null"), nil
	}
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	// Cap only the waiting-to-reconnect window: the server may drain ~30min before
	// admitting us; once admitted, doOnce applies its own full 31-min timeout.
	deadline := time.Now().Add(31 * time.Minute)
	lastContact := time.Now()
	if opName(op) == "tick" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, heartbeatGrace)
		defer cancel()
	}
	recovered := false
	for delay := 100 * time.Millisecond; ; delay = min(delay*2, time.Second) {
		err = c.doOnce(ctx, op, data, out, supportsParallelProgress)
		if err == errLeaseExpired {
			// A project request may wake before the heartbeat goroutine.
			// The Server explicitly refused it before executing it, so it
			// is safe to repeat the exact payload after a successful tick.
			if recovered || opName(op) == "tick" {
				return ErrRevoked
			}
			if err := c.tick(ctx); err != nil {
				return err
			}
			recovered = true
			continue
		}
		if err == nil || err == ErrRevoked || err == p.ErrIssueUnavailable {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The server refused the request before dispatch and still serves renewals.
		if err == errRestart {
			lastContact = time.Now()
		}
		if !wait || time.Since(lastContact) >= c.sendGrace() ||
			(err != errRestart && !canRetry(op, err) && !timedOutRead(op, err)) || time.Now().After(deadline) {
			// The final failure is the sanitized, bounded message that keeps
			// both ends — the op at the head and the real cause at the tail —
			// inside the shared diagnostic bound. The token is redacted here,
			// before the shared helper sees any text, in the same order as
			// cleanFailure: the claim-shaped path pattern keeps its generic
			// masking, and a hex shared token contains a 48-hex run it would
			// otherwise partially consume, so the token can never wait for the
			// helper's own explicit-secret pass (#1110).
			//
			// The claim never survives in a failure either. Only a real
			// claim-shaped key is passed as an explicit secret, so a short
			// claim like a test's "id" can never mangle arbitrary words in
			// the cause.
			cause := err.Error()
			if c.token != "" {
				cause = strings.ReplaceAll(cause, c.token, "[redacted]")
			}
			var secrets []string
			if validClaimName(c.key) {
				secrets = append(secrets, c.key)
			}
			msg := fmt.Sprintf("%s: %s", op, p.ExecutionDiagnosticSummary(cause, 400-len([]rune(op))-2, secrets...))
			if failure, ok := err.(*serverFailure); ok {
				failure.msg = msg
				return failure
			}
			// #1110: the three idempotent project-state reads whose bounded
			// attempts all hit their own client-side deadline carry the typed
			// transient marker, so the Team's existing auto-wait recovery runs
			// instead of a hard failure. A read never claims a write was
			// attempted; any other operation keeps the plain failure.
			if timedOutRead(op, err) {
				return &readTimeoutError{msg: msg}
			}
			return errors.New(msg)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// setRunner is called before publishing the client to its goroutines.
func (c *Client) setRunner(cfg Config) {
	c.runnerID = RunnerID(cfg.Runtime)
	c.runnerName = p.RunnerName(cfg.Name, c.token, c.key)
	c.goBuildCache = cfg.GoBuildCache
	c.models = cfg.Models
	c.toolchainPaths = cfg.ToolchainPaths
}

// defaultAttemptTimeout is the ordinary request's per-attempt bound in
// doOnce; the private per-Client attemptTimeout field can shrink it for
// a focused regression in this package (#1110).
const defaultAttemptTimeout = 30 * time.Second

// sendGrace is the send loop's effective time-since-contact bound: the
// per-Client test seam when set, the heartbeatGrace constant otherwise.
func (c *Client) sendGrace() time.Duration {
	if c.retryWindow > 0 {
		return c.retryWindow
	}
	return heartbeatGrace
}

func (c *Client) doOnce(ctx context.Context, op string, data []byte, out any, supportsParallelProgress bool) error {
	restricted := op == p.ClaimQueue || op == p.ClaimWork
	claim := op == p.ClaimAny || restricted
	timeout := defaultAttemptTimeout
	if c.attemptTimeout > 0 {
		timeout = c.attemptTimeout
	}
	switch {
	case claim:
		timeout = 120 * time.Second
	case opName(op) == "result":
		timeout = 31 * time.Minute
	}
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, e := http.NewRequestWithContext(attemptCtx, http.MethodPost, c.server+"/api/v1/exec/"+op, bytes.NewReader(data))
	if e != nil {
		return e
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-ClickVibe-Claim", c.key)
	if supportsParallelProgress && (op == p.ClaimAny || op == p.ClaimWork) {
		req.Header.Set(p.ProgressCapabilityHeader, p.ProgressFormatV2)
	}
	// #1022: every claim poll declares the Runner process's actual runtime
	// platform so the Server can skip machines that cannot run the work.
	// Older Servers ignore the unknown header; the standalone platform-verify
	// protocol keeps its own host_os/host_arch body declaration.
	if claim {
		req.Header.Set(p.ClaimPlatformHeader, p.RunnerPlatform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}.String())
	}
	// The heartbeat-paths route (#1082) binds the body's runner id to the
	// header's: without the header the Server answers 422 and the pushed
	// configuration never lands.
	if c.runnerID != "" && (claim || opName(op) == "tick" || op == "diagnostic" || op == "runner-capabilities" || op == "heartbeat-paths") {
		req.Header.Set("X-ClickVibe-Runner-ID", c.runnerID)
		req.Header.Set("X-ClickVibe-Runner-Name", c.runnerName)
	}
	resp, e := c.http.Do(req)
	if e != nil {
		// #1110: mark the attempt only when this attempt's own deadline
		// ended it and the caller's context stayed live; a cancelled or
		// expired parent, or a foreign transport deadline under a live
		// child, keeps the plain transport error.
		if attemptDeadlineFired(ctx, attemptCtx) {
			return &attemptTimeout{cause: e}
		}
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode == 409 {
		if c.runnerID != "" && resp.Header.Get("X-ClickVibe-Lease-Expired") == "1" {
			return errLeaseExpired
		}
		return ErrRevoked
	}
	if op == "issue" && resp.StatusCode == http.StatusNotFound {
		return p.ErrIssueUnavailable
	}
	// Older Servers do not offer Lead withdrawal. Keep their existing decision flow.
	if op == "proposal" && resp.StatusCode == http.StatusNotFound {
		return nil
	}
	// Older Servers cannot restrict a claim. Wait until both slot types
	// are available before using their mixed endpoint.
	if resp.StatusCode == http.StatusNotFound && restricted {
		return nil
	}
	if resp.StatusCode == http.StatusNoContent && claim {
		return nil
	}
	if resp.StatusCode == 503 && resp.Header.Get("X-ClickVibe-Restart") == "1" {
		return errRestart
	}
	// Only the three project-state reads, only on the Server's own signal:
	// the restart marker above keeps its priority, every other op and every
	// other status keeps the plain failure semantics.
	if resp.StatusCode != http.StatusOK {
		// One extra byte proves truncation: only a fully read body whose
		// exact trimmed text is the conflict diagnostic carries the typed
		// fact. The message keeps the raw bounded bytes for the log; the
		// classification never runs on formatted or sanitized text.
		const failureBodyMax = 512
		b, readErr := io.ReadAll(io.LimitReader(resp.Body, failureBodyMax+1))
		failure := &serverFailure{
			status: resp.StatusCode,
			transient: resp.StatusCode == 503 && resp.Header.Get("X-ClickVibe-Transient") == "1" &&
				(op == "issue" || op == "base" || op == "comments"),
		}
		if readErr == nil && len(b) <= failureBodyMax {
			// The typed conflict fact belongs to the event endpoint alone:
			// a tick answering the same text during a lease-expired recovery
			// (sendWithCapability, transferArtifact) is not a refusal of the
			// pending entry the caller is replaying, so it stays transient
			// and keeps the entry durably pending.
			failure.eventIDConflict = opName(op) == "event" &&
				resp.StatusCode == http.StatusUnprocessableEntity &&
				strings.TrimSpace(string(b)) == "event ID conflict"
		}
		failure.msg = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, b)
		return failure
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, 16<<20+1))
	if e != nil {
		// The second source of an attempt deadline: the Server answered
		// 200 but the body read hit this attempt's own bound (#1110).
		if attemptDeadlineFired(ctx, attemptCtx) {
			return &attemptTimeout{cause: e}
		}
		return e
	}
	if len(b) > 16<<20 {
		return errors.New("response exceeds 16 MiB")
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// Claim polls for work using one of the protocol Claim operations. Enable
// supportsParallelProgress only when the job consumer can recover v2 sources.
// Queue-only polls never advertise the capability.
func (c *Client) Claim(ctx context.Context, op string, supportsParallelProgress bool) (job p.Job, err error) {
	switch op {
	case p.ClaimAny, p.ClaimWork, p.ClaimQueue:
		// #1025: every claim poll optionally carries the Runner's bounded
		// local environment observation (real probed host tool versions and
		// a digest token of the managed cache's published releases). An older
		// Server ignores the unknown JSON body; poll semantics are unchanged.
		body := c.claimPollBody()
		err = c.sendWithCapability(ctx, op, body, &job, true, supportsParallelProgress)
	default:
		err = errors.New("invalid claim operation")
	}
	return
}

// claim is the Runner's ordinary claim path. The Node and its Team recover v2
// development progress, so ordinary claims advertise that support; queue-only
// polls never carry the capability header (Claim gates it to ClaimAny/Work).
func (c *Client) claim(ctx context.Context, op string) (p.Job, error) {
	return c.Claim(ctx, op, true)
}

// SetTeamSnapshot registers (fn non-nil) or withdraws (nil) the sampler the
// tick loop calls for the optional TeamSnapshot body. The Team registers it
// when a run starts and withdraws it when the run exits; the swap must be
// safe against concurrent ticks.
func (c *Client) SetTeamSnapshot(fn func() *p.TeamSnapshot) {
	c.snapMu.Lock()
	c.teamSample = fn
	c.snapMu.Unlock()
}

// teamSnapshot samples the registered sampler once. Any sampling failure —
// a nil result or a panic — degrades to no snapshot: a lease renewal never
// depends on observability, and the tick loop never crashes on a sampler.
func (c *Client) teamSnapshot() (snap *p.TeamSnapshot) {
	c.snapMu.Lock()
	fn := c.teamSample
	c.snapMu.Unlock()
	if fn == nil {
		return nil
	}
	defer func() { _ = recover() }()
	return fn()
}

// tick renews the lease, encoding the optional snapshot body once. A nil,
// unencodable or oversized sample falls back to the plain nil renewal, so
// any Server — old or new — decodes it unchanged.
func (c *Client) tick(ctx context.Context) error {
	return c.post(ctx, "tick", c.teamSnapshot(), nil)
}

// SyncSnapshot performs one lease renewal carrying an explicit snapshot,
// outside the 12-second tick loop. The team calls it at member-registration
// points, before any session of the registered members starts, so the
// Server's board identity binding is established before a member can act;
// the caller supplies the sample so a busy team lock can never silently
// yield no roster at exactly the point where the binding must exist. Unlike
// the best-effort periodic tick it never degrades to a plain renewal: a nil
// sample, absent member list, or oversized body is an error, because a
// renewal without the roster would leave the binding unestablished.
func (c *Client) SyncSnapshot(ctx context.Context, get func() *p.TeamSnapshot) error {
	var snap *p.TeamSnapshot
	if get != nil {
		snap = get()
	}
	if snap == nil {
		return errors.New("team snapshot unavailable")
	}
	if len(snap.Members) == 0 {
		return errors.New("team snapshot has no members")
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("encode team snapshot: %w", err)
	}
	if len(b) > p.MaxSnapshotBytes {
		return errors.New("team snapshot exceeds size bound")
	}
	return c.post(ctx, "tick?bind=1", snap, nil)
}

func (c *Client) Base(ctx context.Context) (string, error) {
	var tip string
	if err := c.post(ctx, "base", nil, &tip); err != nil {
		return "", err
	}
	return tip, c.syncGit(ctx, tip)
}
func (c *Client) Feedback(ctx context.Context) (string, error) {
	var fb string
	err := c.post(ctx, "feedback", nil, &fb)
	return fb, err
}
func (c *Client) Comments(ctx context.Context) (out []p.Comment, err error) {
	err = c.post(ctx, "comments", nil, &out)
	return
}

// Issue reads the platform's current issue state for this claim, so the Team
// can detect an edit that arrived after the claim. Servers older than the
// issue endpoint answer 404 during a rolling upgrade: the Team then skips
// the check and the Server's delivery-time verification stays authoritative.
// Only the endpoint's own 404 means an old Server; a 422 whose diagnostic
// quotes an upstream "HTTP 404" keeps the original failure so the run never
// continues on a stale issue version.
func (c *Client) Issue(ctx context.Context) (iss p.Issue, err error) {
	if err = c.post(ctx, "issue", nil, &iss); err != nil {
		return p.Issue{}, err
	}
	return iss, nil
}

// RunnerPlatforms refreshes the dispatch snapshot before escalation.
func (c *Client) RunnerPlatforms(ctx context.Context) ([]string, error) {
	var values []string
	err := c.post(ctx, "platforms", nil, &values)
	return values, err
}

func (c *Client) Comment(ctx context.Context, cm p.Comment) error {
	// Older Servers strictly decode the body. During a rolling upgrade they
	// can ignore the optional signal and still deliver the question.
	op := "comment"
	if cm.NeedsInput {
		op += "?needs_input=1"
	}
	return c.post(ctx, op, cm, nil)
}

// Spec records the Lead's implementation plan on the claim together with
// the digest of the issue version the Lead actually saw. The version
// travels as a query parameter: servers older than versioned specs ignore
// it and keep binding to the claimed version. The write result is
// authoritative: an ambiguous transport failure is never replayed, so a
// lost plan fails the run and the next claim re-records it.
func (c *Client) Spec(ctx context.Context, digest, spec string) error {
	op := "spec"
	if digest != "" {
		op += "?digest=" + url.QueryEscape(digest)
	}
	return c.post(ctx, op, spec, nil)
}

// Propose records the Lead's body-change proposal on the claim. Like Spec,
// an ambiguous transport failure is never replayed: the ask must exist as a
// verifiable proposal before the question reaches the proposer.
func (c *Client) Propose(ctx context.Context, prop p.Proposal) error {
	return c.post(ctx, "propose", prop, nil)
}

func (c *Client) PendingProposal(ctx context.Context) (prop p.Proposal, err error) {
	err = c.post(ctx, "proposal", nil, &prop)
	return
}

func (c *Client) WithdrawProposal(ctx context.Context, id string) error {
	return c.post(ctx, "withdraw-proposal", id, nil)
}

// RecordReview persists one formal review round on the claim while the run
// continues, so an interrupted run never loses what the reviewer already
// concluded. Like Spec and Propose it is an ambiguous write: a transport
// failure after dispatch is never replayed here. The Team checks the
// authoritative history (ReviewRounds) before adopting the record or
// re-submitting the exact same round, and an unconfirmed record stays a
// visible gap: an approval whose record did not land is never published and
// never carried.
func (c *Client) RecordReview(ctx context.Context, r p.Review) error {
	if r.ObjectDigest != "" {
		if err := c.flush(ctx); err != nil {
			return err
		}
	}
	return c.post(ctx, "review", r, nil)
}

// ReviewRounds reads the issue's recorded formal review history under the
// live claim. It is the authoritative fact the Team checks after a review
// write whose outcome is unknown, before deciding whether the record landed
// or the exact same record may be re-submitted.
func (c *Client) ReviewRounds(ctx context.Context) (out []p.Review, err error) {
	err = c.post(ctx, "reviews", nil, &out)
	return out, err
}
func (c *Client) Board(ctx context.Context, r p.BoardRequest) (out []p.Post, e error) {
	e = c.post(ctx, "board", r, &out)
	return
}
func store(path string, v any) error {
	// The one shared atomic-save mechanism: the write holds a marked temp
	// directory under its own flock until the rename commits, so a crash
	// leaves provable residue the sweep reclaims (24h, no writer) instead
	// of a half-written file.
	return tempwrite.Save(path, filepath.Dir(path), 0o600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(v)
	})
}
func load(path string, v any) error {
	b, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	return json.Unmarshal(b, v)
}
func (c *Client) Log(ctx context.Context, event p.Event) error {
	c.logs.Lock()
	defer c.logs.Unlock()
	if event.Time == "" {
		event.Time = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if event.ID == "" {
		return errors.New("missing log event ID")
	}
	path := filepath.Join(c.dir, fmt.Sprintf("pending-%020d.json", time.Now().UnixNano()))
	if err := store(path, event); err != nil {
		return err
	}
	return c.tryLogs(ctx)
}

func (c *Client) tryLogs(ctx context.Context) error {
	// Log is durable already. Only wait for reconnection on final flush.
	if err := c.sendLogs(ctx, false); err != nil {
		if errors.Is(err, ErrRevoked) {
			return err
		}
		c.bgLog.Warn("log archive pending", "err", c.localFailure(err))
	}
	return nil
}
func (c *Client) flush(ctx context.Context) error {
	c.logs.Lock()
	defer c.logs.Unlock()
	return c.localFailure(c.sendLogs(ctx, true))
}
func (c *Client) sendLogs(ctx context.Context, wait bool) error {
	files, e := os.ReadDir(c.dir)
	if e != nil {
		return e
	}
	// A permanently refused entry must not hold the queue, and retrying it
	// can never succeed: the Server states the refusal is final — the claim
	// is revoked (ErrRevoked) or the event ID collides with a different
	// stored event (the typed 422 "event ID conflict" fact). Such an entry
	// leaves the retry queue; the retirement is logged once, with a fixed
	// sanitized reason and without the entry's own name (a pending entry's
	// basename may carry arbitrary tokens). A retired conflict does not
	// resurface as an "archive pending" failure — nothing is pending about
	// it — and refusals are never joined, so any number of them stays one
	// bounded signal. An active revocation keeps its own signal: ErrRevoked
	// is returned to the caller after the pass. Every transient failure
	// still keeps its entry durably pending for the next drain.
	var revoked bool
	for _, f := range files {
		if !pendingEntry(f.Name()) {
			continue
		}
		path := filepath.Join(c.dir, f.Name())
		var event p.Event
		publish := strings.HasSuffix(f.Name(), pendingArtifactSuffix)
		record := path
		if publish {
			if !f.IsDir() {
				return errors.New("invalid pending artifact entry")
			}
			record = filepath.Join(path, "event.json")
		}
		if err := load(record, &event); err != nil {
			return err
		}
		retire := func(err error) error {
			// The entry leaves the queue first: a failed removal keeps it
			// durably pending for the next drain, never silently dropped.
			if err := retirePendingEntry(c.dir, path, publish); err != nil {
				return err
			}
			if errors.Is(err, ErrRevoked) {
				revoked = true
			}
			c.bgLog.Warn("pending entry retired after permanent server refusal",
				"reason", refusalReason(err), "err", c.localFailure(err))
			return nil
		}
		if publish {
			if privateTransport(path) && !c.selectionPeerCapable() {
				// #1194: the peer does not accept the private ingress, so the
				// private bytes must not ride either ingress kind. The entry
				// stays durably pending per the private retention semantics —
				// never retired, never downgraded to the ordinary kind — and
				// the absence of the selection evidence is logged once per
				// not-capable state. Ordinary entries behind it still publish.
				c.noteSelectionSkip()
				continue
			}
			if err := c.uploadArtifact(ctx, event, path, wait); err != nil {
				var unsupported errPrivateUnsupported
				if errors.As(err, &unsupported) {
					// #1194: a definite old-peer rejection of the private kind.
					// Downgrade the negotiated capability, keep the entry
					// durably pending for recovery on peer upgrade, and let the
					// pass continue so ordinary work is never blocked behind it.
					c.downgradeSelectionPeer()
					c.noteSelectionSkip()
					continue
				}
				if permanentRefusal(err) {
					if err := retire(err); err != nil {
						return err
					}
					continue
				}
				return err
			}
		}
		var err = c.send(ctx, "event", event, nil, wait)
		if permanentRefusal(err) {
			if err := retire(err); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if publish && event.Kind == "artifact" {
			if err := confirmArtifactUpload(c.dir, event.To); err != nil {
				return err
			}
		}
		// Retire the queue entry in a single rename; a crash cannot leave
		// half of an acknowledged publish in the pending queue.
		if publish {
			if err := removePendingArtifact(c.dir, path); err != nil {
				return err
			}
		} else if err := os.Remove(path); err != nil {
			return err
		}
	}
	if revoked {
		return ErrRevoked
	}
	return nil
}

func (c *Client) retryPendingLogs(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if c.logs.TryLock() {
				attempt, cancel := context.WithTimeout(ctx, p.ArtifactTimeout)
				_ = c.tryLogs(attempt)
				cancel()
				c.logs.Unlock()
			}
		}
	}
}
