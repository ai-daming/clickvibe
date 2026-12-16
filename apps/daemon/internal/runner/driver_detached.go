package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
	"github.com/google/uuid"
)

// shimTransport narrows *shim.Client to the control-plane primitives
// the detached driver needs (hot-upgrade.md §5.4). The interface keeps
// the replay engine unit-testable without a live shim process.
type shimTransport interface {
	Status(ctx context.Context) (shim.Status, error)
	Subscribe(ctx context.Context, fromSeq uint64, consume func(shim.Frame) error) (shim.Exit, error)
	WriteStdin(ctx context.Context, data []byte, closeStdin bool, anchor string) error
	Signal(ctx context.Context, signal syscall.Signal) error
	AckExit(ctx context.Context) error
	Close() error
}

// detachedTransport couples a stdioDriver to an M4 shim (KindDuplex):
// protocol writes ride Client.WriteStdin, child output is consumed
// from journaled frames, and the child identity comes from meta.json.
type detachedTransport struct {
	runtimeDir string
	binary     string
	identity   ShimIdentity
	childPath  string   // test override; resolved from the backend when empty
	childArgs  []string // test override for the child argv
	meta       shim.Meta
	client     shimTransport
}

// detachedSessions implements the handoff contract: fresh detached
// launches and re-attach to shims started by a previous daemon.
type detachedSessions struct {
	cli        CLI
	runtimeDir string
	binary     string
}

// NewDetachedSessions builds the M5 DetachedSessions entry points. New
// returns a driver whose Start launches the agent CLI behind a fresh
// shim.KindDuplex shim; Attach adopts a live shim (or replays it
// offline once it has exited) and reconstructs the protocol state from
// the journal before returning. turnID follows handoff semantics:
// empty attaches idle, non-empty rewinds the active turn from the
// matching meta TurnAnchors entry.
func NewDetachedSessions(cli CLI, runtimeDir, binary string) *DetachedSessions {
	s := &detachedSessions{cli: cli, runtimeDir: runtimeDir, binary: binary}
	return &DetachedSessions{
		New: func(id ShimIdentity) DetachableSession {
			d := newStdioDriver(cli, SessionConfig{}, nil)
			d.transport = &detachedTransport{runtimeDir: runtimeDir, binary: binary, identity: id}
			return d
		},
		Attach: s.attach,
	}
}

func (s *detachedSessions) attach(ctx context.Context, cfg SessionConfig, meta shim.Meta, turnID string) (DetachableSession, error) {
	if cfg.Role.Backend == "" {
		cfg.Role.Backend = meta.Role
	}
	proto, err := protocolForBackend(cfg)
	if err != nil {
		return nil, err
	}
	d := newStdioDriver(s.cli, cfg, proto)
	// Best-effort redaction inputs for shim diagnostics: the currently
	// selected credential and endpoint join the redaction set when they
	// resolve. A missing profile never blocks reattachment.
	if _, conn, value, err := s.cli.resolveConnection(cfg.Role); err == nil {
		d.secrets = []string{value, conn.BaseURL}
	}
	d.transport = &detachedTransport{
		runtimeDir: s.runtimeDir, binary: s.binary,
		identity: ShimIdentity{TaskID: meta.TaskID, ActorID: meta.ActorID, Role: meta.Role, RunID: meta.RunID},
		meta:     meta,
	}
	d.pid, d.marker = meta.ChildPID, meta.ChildStartTime
	anchorFloor, anchorErr := replayFloor(meta, turnID)
	if anchorErr != nil {
		return nil, anchorErr
	}

	client, cerr := shim.Attach(ctx, meta)
	if cerr != nil {
		// Branch B of recovery Startup: the shim may already be gone
		// while its files record a finished run — replay offline.
		if exit, rerr := shim.ReadExit(meta.Dir); rerr == nil {
			return s.attachOffline(ctx, d, meta, exit, turnID, anchorFloor)
		}
		return nil, fmt.Errorf("reattach %s shim %s at %s: %w (the child may have crashed without exit.json; use recovery)",
			cfg.Role.Backend, meta.ShimID, meta.SocketPath, cerr)
	}
	st, serr := client.Status(ctx)
	if serr != nil {
		_ = client.Close()
		return nil, fmt.Errorf("status of %s shim %s: %w", cfg.Role.Backend, meta.ShimID, serr)
	}
	d.transport.client = client
	floor := anchorFloor
	if turnID == "" {
		// Idle attach: everything recorded so far is historical state;
		// no historical turn events may reach this controller.
		floor = st.LastSeq + 1
	}
	d.emitFloor = floor
	d.beginSession()
	d.initReplayState(1, st.LastSeq)
	d.flushOnGate = true
	subCtx, cancel := context.WithCancel(context.Background())
	d.subCancel = cancel
	go d.pumpFrames(subCtx)
	select {
	case <-d.replayDone:
	case <-ctx.Done():
		return nil, d.abandonAttach(fmt.Errorf("reattach %s shim %s: %w", cfg.Role.Backend, meta.ShimID, ctx.Err()))
	}
	if err := d.takeSubErr(); err != nil {
		return nil, d.abandonAttach(fmt.Errorf("reattach %s shim %s: subscription failed before the replay watermark: %w", cfg.Role.Backend, meta.ShimID, err))
	}
	// The session identity recovered from the journal must match the
	// database handle; a mismatch is a replay error, never silence.
	d.mu.Lock()
	recovered := d.session
	d.mu.Unlock()
	if cfg.SessionID != "" && recovered != "" && recovered != cfg.SessionID {
		return nil, d.abandonAttach(fmt.Errorf("reattach %s shim %s: replay recovered session %q but %q was requested", cfg.Role.Backend, meta.ShimID, recovered, cfg.SessionID))
	}
	if cfg.SessionID != "" && recovered == "" {
		d.mu.Lock()
		d.session = cfg.SessionID
		d.mu.Unlock()
	}
	d.mu.Lock()
	if turns := d.piTurns(); turns != nil && d.turn != nil {
		d.turn.releasePi = turns.adopt()
	}
	d.mu.Unlock()
	return d, nil
}

// abandonAttach unwinds a failed attach: the subscription, the local
// transport handle and the event relay are torn down; the child is
// never signalled.
func (d *stdioDriver) abandonAttach(err error) error {
	// Mark detached before cancelling the subscription so the pump
	// unwinds locally and never synthesizes a terminal event for an
	// attach that never completed.
	d.detachedFlag.Store(true)
	d.lifecycleMu.Lock()
	cancel := d.subCancel
	d.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if t := d.transport; t != nil && t.client != nil {
		_ = t.client.Close()
	}
	d.stopRelay()
	return err
}

// maxStdinLineBytes bounds the per-chunk carry while reconstructing raw
// client NDJSON lines from stdin_attempt journal frames. Normal supported
// prompts are far larger than the 1 MiB stdout scanner limit (a
// JSON-escaped multi-megabyte worker prompt crosses several 8 MiB shim
// write_stdin chunks), so the stdin carry gets its own, much larger bound.
const maxStdinLineBytes = 32 << 20

// attachOffline reconstructs the session purely from the shim
// directory (ReadExit + Replay) after the shim itself disappeared.
// The child cannot come back, so every later Send fails closed and
// Close never signals anything.
func (s *detachedSessions) attachOffline(ctx context.Context, d *stdioDriver, meta shim.Meta, exit shim.Exit, turnID string, anchorFloor uint64) (*stdioDriver, error) {
	floor := anchorFloor
	if turnID == "" {
		floor = exit.LastSeq + 1
	}
	d.emitFloor = floor
	d.beginSession()
	d.initReplayState(1, exit.LastSeq)
	var lastSeq uint64
	rerr := shim.Replay(ctx, meta.Dir, 1, func(f shim.Frame) error {
		d.beginFrame(f)
		if ferr := d.onShimFrame(f); ferr != nil {
			d.failReplay(ferr)
			return ferr
		}
		d.endFrame(f)
		lastSeq = f.Seq
		return nil
	})
	if rerr != nil {
		// Local-only unwind: the relay started by beginSession must stop
		// before the error is surfaced.
		return nil, d.abandonAttach(fmt.Errorf("offline replay of %s shim %s: %w", d.config.Role.Backend, meta.ShimID, rerr))
	}
	if lastSeq != exit.LastSeq {
		return nil, d.abandonAttach(fmt.Errorf("offline replay of %s shim %s: journal ends at seq %d but exit.json records last_seq %d; frames are lost",
			d.config.Role.Backend, meta.ShimID, lastSeq, exit.LastSeq))
	}
	// A session identity mismatch between journal and database is a
	// replay error, never silently ignored.
	d.mu.Lock()
	recovered := d.session
	d.mu.Unlock()
	if d.config.SessionID != "" && recovered != "" && recovered != d.config.SessionID {
		return nil, d.abandonAttach(fmt.Errorf("offline replay of %s shim %s: replay recovered session %q but %q was requested", d.config.Role.Backend, meta.ShimID, recovered, d.config.SessionID))
	}
	if d.config.SessionID != "" && recovered == "" {
		d.mu.Lock()
		d.session = d.config.SessionID
		d.mu.Unlock()
	}
	d.finalizeDetached(exit, nil)
	return d, nil
}

// replayFloor resolves the emission floor for an active attach: the
// journal seq of the selected turn anchor. Older history is still
// replayed from seq 1, but only for internal state reconstruction. An
// idle attach (empty turn ID) resolves its floor from the snapshot
// watermark instead.
func replayFloor(meta shim.Meta, turnID string) (uint64, error) {
	if turnID == "" {
		return 0, nil
	}
	for _, anchor := range meta.TurnAnchors {
		if anchor.ID == turnID {
			return anchor.Seq, nil
		}
	}
	return 0, fmt.Errorf("reattach: meta.json of shim %s has no turn anchor %q", meta.ShimID, turnID)
}

func (d *stdioDriver) beginSession() {
	d.lifecycleMu.Lock()
	d.emit(SessionEvent{Kind: SessionProcessStarted})
	go d.deliverEvents()
	d.lifecycleMu.Unlock()
}

// initReplayState arms the watermark gate. watermark == 0 (fresh
// Start) means "no synchronous replay": the gate is pre-fired and the
// subscription only serves live replies. An Attach with a known
// LastSeq holds replaying suppression until the gate frame and keeps
// Attach synchronous until the journal is consumed through it.
func (d *stdioDriver) initReplayState(fromSeq, watermark uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.subFromSeq = fromSeq
	d.watermark = watermark
	d.replayDone = make(chan struct{})
	d.sentRequests = map[string]string{}
	d.replied = map[string]bool{}
	if watermark == 0 {
		d.gateFired = true
		close(d.replayDone)
	} else {
		d.replaying = true
	}
}

// launchDetached starts a fresh shim.KindDuplex shim for the agent CLI
// and switches the driver onto its transport before the handshake.
func (d *stdioDriver) launchDetached(ctx context.Context, childPath string, spec []string, env []string) error {
	t := d.transport
	if t.childPath != "" {
		childPath = t.childPath
	}
	if t.childArgs != nil {
		spec = t.childArgs
	}
	meta, err := shim.Launch(ctx, t.binary, t.runtimeDir, shim.LaunchSpec{
		// A fresh UUID per Launch: identity concatenations collide once
		// truncated (same actor retrying a UUID-suffixed task, or a
		// task-prefixed ActorID). Meta keeps the logical identity for
		// discovery; uniqueness lives in the shim id.
		ShimID:  shimIDFor(t.identity),
		TaskID:  t.identity.TaskID,
		RunID:   t.identity.RunID,
		ActorID: t.identity.ActorID,
		Role:    t.logicalRole(),
		Kind:    shim.KindDuplex,
		Path:    childPath,
		Dir:     d.config.WorkDir,
		Args:    spec,
		Env:     env,
	})
	if err != nil {
		return fmt.Errorf("launch detached %s session: %w", d.config.Role.Backend, err)
	}
	client, err := shim.Attach(ctx, meta)
	if err != nil {
		return fmt.Errorf("attach fresh %s shim %s: %w", d.config.Role.Backend, meta.ShimID, err)
	}
	t.meta, t.client = meta, client
	d.pid, d.marker = meta.ChildPID, meta.ChildStartTime
	d.lifecycleMu.Lock()
	d.emit(SessionEvent{Kind: SessionProcessStarted})
	go d.deliverEvents()
	d.initReplayState(1, 0)
	subCtx, cancel := context.WithCancel(context.Background())
	d.subCancel = cancel
	go d.pumpFrames(subCtx)
	d.lifecycleMu.Unlock()
	return d.initialize(ctx)
}

// pumpFrames is the single journal subscription: replay and live frames
// arrive in seq order on one goroutine, so the watermark switch inside
// the consumer is race-free. On detach it unwinds silently; on child
// exit it finalizes the session exactly like the direct readProcess.
func (d *stdioDriver) pumpFrames(ctx context.Context) {
	t := d.transport
	exit, err := t.client.Subscribe(ctx, d.subFromSeq, func(f shim.Frame) error {
		d.beginFrame(f)
		if ferr := d.onShimFrame(f); ferr != nil {
			d.failReplay(ferr)
			return ferr
		}
		d.endFrame(f)
		return nil
	})
	if err != nil {
		d.failReplay(err)
	}
	if d.detachedFlag.Load() {
		// Ownership released: keep files and child untouched, only
		// unblock local waiters.
		d.queueMu.Lock()
		d.drained = true
		d.queueMu.Unlock()
		close(d.done)
		return
	}
	d.finalizeDetached(exit, err)
}

// failReplay records the first replay/subscription failure and closes
// the watermark gate so a synchronous attach observes the real error
// instead of blocking or reporting success.
func (d *stdioDriver) failReplay(err error) {
	d.mu.Lock()
	if d.subErr == nil {
		d.subErr = err
	}
	fired := d.gateFired
	if !fired {
		d.gateFired = true
		d.replaying = false
	}
	d.mu.Unlock()
	if !fired {
		close(d.replayDone)
	}
}

// takeSubErr returns the replay-phase subscription failure, if any.
func (d *stdioDriver) takeSubErr() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.subErr
}

func (d *stdioDriver) beginFrame(f shim.Frame) {
	d.srcSeq.Store(f.Seq)
	d.srcIdx.Store(0)
	d.mu.Lock()
	d.replaying = d.watermark > 0 && f.Seq <= d.watermark
	d.mu.Unlock()
}

// endFrame fires the replay/live watermark gate exactly once at the
// inclusive watermark frame (f.Seq == status.LastSeq). Pending canned
// replies to historical inbound server requests are flushed only when
// the gate belongs to a live attach, and only for requests that were
// never answered inside the journal snapshot.
func (d *stdioDriver) endFrame(f shim.Frame) {
	d.mu.Lock()
	if d.gateFired || f.Seq < d.watermark {
		d.mu.Unlock()
		return
	}
	d.gateFired = true
	pending := d.pendingReplies
	d.pendingReplies = nil
	flush := d.flushOnGate
	d.replaying = false
	d.mu.Unlock()
	close(d.replayDone)
	if !flush {
		return
	}
	if d.detachedFlag.Load() {
		return // abandoned attach: no reply attempt may reach the child
	}
	// Reordered journal frames can park the same historical request more
	// than once; the boundary flush attempts at most one reply per key.
	seen := make(map[string]bool, len(pending))
	for _, p := range pending {
		if seen[p.key] || d.replied[p.key] {
			continue // answered inside the snapshot: never reply twice
		}
		seen[p.key] = true
		p.send()
	}
}

// onShimFrame routes one journal frame; a parse-level failure (e.g. an
// oversized unterminated line) aborts the subscription with a causal
// error instead of silently dropping data.
func (d *stdioDriver) onShimFrame(f shim.Frame) error {
	switch f.Stream {
	case "stdout":
		return d.onBytes("stdout", f.Data, &d.carryOut, &d.carryOutTS, maxAgentLineBytes, d.onLine, f.TS)
	case "stderr":
		return d.onBytes("stderr", f.Data, &d.carryErr, &d.carryErrTS, maxAgentLineBytes, d.onStderr, f.TS)
	case "stdin_attempt":
		// stdin_attempt precedes child visibility of the bytes (stdin
		// acceptance may be journaled after a child reply), so outbound
		// reconstruction correlates on attempt frames keyed by WriteID.
		// The accepted stdin frame is never re-parsed, which rules out
		// double counting without resending anything.
		// Raw client NDJSON may cross several 8 MiB shim chunks.
		return d.onBytes("stdin", f.Data, &d.carryIn, &d.carryInTS, maxStdinLineBytes, d.onOutboundLine, f.TS)
	}
	return nil
}

// onBytes splits raw frame data into scanner-equivalent lines with a
// bounded per-stream carry across chunks, mirroring bufio.Scanner
// semantics (the final unterminated line is delivered on flush). ts is
// the trusted journal timestamp of the frame that delivered the data;
// every line completed here — including a carry completed by this frame
// or several lines sharing one frame — reports that original time, and
// the per-stream carry remembers it for an EOF flush.
func (d *stdioDriver) onBytes(stream string, data []byte, carry *[]byte, carryTS *time.Time, limit int, consume func([]byte), ts time.Time) error {
	*carry = append(*carry, data...)
	*carryTS = ts
	d.lineTS = ts
	for {
		idx := bytes.IndexByte(*carry, '\n')
		end := idx
		if idx < 0 {
			end = len(*carry)
		}
		reached := end
		// For output, exclude a trailing CR from the payload count,
		// including when its LF has yet to arrive. Keep stdin's existing
		// raw carry limit and apply it only to unterminated data.
		if stream != "stdin" && end > 0 && (*carry)[end-1] == '\r' {
			reached--
		}
		if reached > limit && (idx < 0 || stream != "stdin") {
			*carry = nil
			if stream == "stdin" {
				return fmt.Errorf("read agent stream: %s line reached %d bytes without a newline (limit %d)", stream, reached, limit)
			}
			return fmt.Errorf("read agent stream: %w", &outputLineOverflow{
				stream: stream, reached: reached, limit: limit, unterminated: idx < 0,
			})
		}
		if idx < 0 {
			return nil
		}
		line := bytes.Clone((*carry)[:reached])
		rest := bytes.Clone((*carry)[idx+1:])
		*carry = rest
		// Stable per-frame ordinal: one raw shim frame can carry several
		// NDJSON lines; incrementing before each consume keeps indices
		// deterministic across replays (emit derives SourceIndex from
		// this value; process/terminal events emitted outside onBytes do
		// not disturb it).
		d.srcIdx.Add(1)
		consume(line)
	}
}

func (d *stdioDriver) flushCarries() {
	if len(d.carryOut) != 0 {
		line := bytes.Clone(bytes.TrimSuffix(d.carryOut, []byte{'\r'}))
		d.carryOut = nil
		d.lineTS = d.carryOutTS
		d.onLine(line)
	}
	if len(d.carryErr) != 0 {
		line := bytes.Clone(bytes.TrimSuffix(d.carryErr, []byte{'\r'}))
		d.carryErr = nil
		d.lineTS = d.carryErrTS
		d.onStderr(line)
	}
	if len(d.carryIn) != 0 {
		line := bytes.Clone(d.carryIn)
		d.carryIn = nil
		d.onOutboundLine(line)
	}
}

// onOutboundLine reconstructs state from one raw line previously
// written to the child's stdin: the exact keys of responses already
// sent for inbound server requests, the next outbound id, and
// per-backend turn/protocol state (Codex/ACP request ids, Pi command
// replies, Claude pending user UUIDs and aborts).
func (d *stdioDriver) onOutboundLine(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var frame driverFrame
	if json.Unmarshal(line, &frame) != nil {
		return
	}
	// JSON-RPC response frames (our replies to inbound server
	// requests) share the id space with server requests; they never
	// advance the client's next outbound id. Pi command frames also
	// carry an id but are distinguished by their type field.
	responseFrame := len(frame.ID) != 0 && frame.Method == "" && frame.Type == ""
	if !responseFrame {
		d.trackOutboundID(frame.ID)
	}
	if frame.RequestID != "" && frame.Type == "control_request" {
		if n, err := strconv.ParseUint(frame.RequestID, 10, 64); err == nil {
			d.raiseNextID(n)
		}
	}
	key := outboundKey(frame)
	// One d.mu hold covers all reply-key bookkeeping and the (gated)
	// per-backend reconstruction.
	d.mu.Lock()
	defer d.mu.Unlock()
	// A previously sent response frame: record the exact key so the
	// matching historic inbound request is never answered twice.
	if responseFrame {
		d.replied[key] = true
	}
	if frame.Type == "control_response" {
		d.replied["ctrl:"+frame.Response.RequestID] = true
		return
	}
	// Reply-attempt keys above are recorded on live frames too, so late
	// replies to commands a previous daemon wrote still correlate. Turn
	// reconstruction (replayOpenTurnLocked, abort flags) is idempotent
	// and stays active on live frames as well: a post-watermark stdin
	// frame from the previous daemon must still open its turn, while a
	// live echo of this controller's own write no-ops onto the already
	// open turn. Only state that cannot be reconstructed idempotently —
	// Claude's pending UUID list (the live prompt already appended its
	// UUID; reconstructing it again duplicated pending entries and
	// stalled ordinary turns) and the protocol adapter's session
	// capture — is gated to replayed history.
	replaying := d.replaying
	switch d.config.Role.Backend {
	case "pi":
		if frame.Type != "" && key != "" {
			d.sentRequests[key] = frame.Type
			switch frame.Type {
			case "prompt":
				d.replayOpenTurnLocked()
			case "abort":
				if d.turn != nil {
					d.turn.abortPending = true
				}
			}
		}
	case "codex":
		if frame.Method != "" && key != "" {
			d.sentRequests[key] = frame.Method
			switch frame.Method {
			case "turn/start":
				d.replayOpenTurnLocked()
			case "turn/interrupt":
				if d.turn != nil {
					d.turn.abortPending = true
				}
			}
		}
	case "acp":
		if frame.Method != "" && key != "" {
			d.sentRequests[key] = frame.Method
			switch frame.Method {
			case "session/prompt":
				d.replayOpenTurnLocked()
			case "session/cancel":
				if d.turn != nil {
					d.turn.abortPending = true
				}
			}
		}
	case "claude":
		switch frame.Type {
		case "user":
			if p, ok := d.proto.(*claudeProtocol); ok {
				if p.sessionID == "" && frame.SessionRef != "" && replaying {
					p.sessionID = frame.SessionRef
				}
				if replaying {
					p.pending = append(p.pending, frame.UUID)
				}
			}
			d.setSessionLocked(frame.SessionRef)
			d.replayOpenTurnLocked()
		case "control_request":
			d.sentRequests["ctrl:"+frame.RequestID] = frame.Request.Subtype
			if frame.Request.Subtype == "interrupt" && d.turn != nil {
				d.turn.abortPending = true
			}
		}
	}
}

func outboundKey(frame driverFrame) string {
	return strings.Trim(string(frame.ID), `"`)
}

func (d *stdioDriver) raiseNextID(n uint64) {
	for {
		cur := d.nextID.Load()
		if n < cur {
			return
		}
		if d.nextID.CompareAndSwap(cur, n+1) {
			return
		}
	}
}

func (d *stdioDriver) trackOutboundID(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var num uint64
	if json.Unmarshal(raw, &num) == nil {
		d.raiseNextID(num)
		return
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if n, err := strconv.ParseUint(text, 10, 64); err == nil {
			d.raiseNextID(n)
		}
	}
}

// replayOpenTurnLocked synthesizes the turn a historical prompt write
// opened, so the following journal frames reconstruct its parse state.
func (d *stdioDriver) replayOpenTurnLocked() {
	if d.turn != nil {
		return
	}
	turn := &driverTurn{done: make(chan struct{}), parse: parseState{
		backend: d.config.Role.Backend, workDir: d.config.WorkDir,
	}}
	d.turn = turn
	d.markStarted(turn)
}

// pendingReply is a canned reply to a historical inbound server
// request that the snapshot may or may not have already answered.
type pendingReply struct {
	key  string // exact outbound key of the inbound request
	send func() // writeReply closure
}

func historicReplyKey(frame driverFrame) string {
	if frame.Type == "control_response" {
		return "ctrl:" + frame.Response.RequestID
	}
	return outboundKey(frame)
}

// takeHistoricCommandReply reports whether a replayed (or post-watermark)
// frame is the reply to a command a previous daemon sent. The mapping is
// processed regardless of the replaying watermark — a reply to a prior
// daemon request (especially ACP session/prompt) may arrive after the
// gate — and the entry is consumed exactly once. Live native waiter
// replies never reach here (they are routed to their waiter first, and
// the mapping entry is deleted there). The call runs under d.mu.
func (d *stdioDriver) takeHistoricCommandReply(frame driverFrame) (string, bool) {
	key := historicReplyKey(frame)
	cmd := d.sentRequests[key]
	if cmd == "" {
		return "", false
	}
	delete(d.sentRequests, key)
	return cmd, true
}

// deferServerReply swallows a replayed inbound JSON-RPC request that a
// previous daemon already answered, or parks the canned reply keyed by
// the exact request id. The gate rechecks the snapshot's answered set
// before emitting, so a request whose response appears later in the
// journal is never replied twice; unanswered ones flush exactly once at
// the live boundary and never offline. Returns true when the frame is
// fully handled.
func (d *stdioDriver) deferServerReply(frame driverFrame) bool {
	key := outboundKey(frame)
	if d.replied[key] {
		return true // already answered before the detach: never reply twice
	}
	if !d.replaying {
		return false
	}
	// Evaluate only live, unanswered requests. A historical submit_review
	// must not create a new receipt while replay is still scanning acknowledgments.
	d.pendingReplies = append(d.pendingReplies, pendingReply{key: key, send: func() { d.writeReply(d.serverRequestReply(frame)) }})
	return true
}

// deferClaudeReply mirrors deferServerReply for Claude control
// requests keyed by their request_id.
func (d *stdioDriver) deferClaudeReply(frame driverFrame) bool {
	key := "ctrl:" + frame.RequestID
	if d.replied[key] {
		return true
	}
	if !d.replaying {
		return false
	}
	reply := d.claudeRejectReply(frame)
	d.pendingReplies = append(d.pendingReplies, pendingReply{key: key, send: func() { d.writeReply(reply) }})
	return true
}

// applyHistoricReply reconstructs per-backend state from a suppressed
// historical command reply (called under d.mu): session handshakes,
// Codex/ACP turn request ids, ACP prompt completion, Pi command
// replies. Claude completion is driven by result frames instead. It
// runs regardless of the replaying watermark: the request mapping was
// consumed exactly once by takeHistoricCommandReply.
func (d *stdioDriver) applyHistoricReply(frame driverFrame, cmd string) {
	switch d.config.Role.Backend {
	case "codex":
		switch cmd {
		case "initialize", "thread/start", "thread/resume":
			var res codexThreadReply
			if json.Unmarshal(frame.Result, &res) == nil {
				id := res.Thread.ID
				d.setSessionLocked(id)
				if cmd == "initialize" || (len(frame.Error) != 0 && string(frame.Error) != "null") ||
					id == "" || id != d.session || (d.config.SessionID != "" && id != d.config.SessionID) {
					return
				}
				if model := wireModel(res.Model); model != "" {
					d.model = model
				}
			}
		case "turn/start":
			// A historically failed turn/start must causally finish the
			// reconstructed turn with the original protocol error instead
			// of leaving it stuck open forever.
			if len(frame.Error) != 0 && string(frame.Error) != "null" {
				if d.turn != nil {
					d.finish(d.turn, false, d.protocolErrorLocked("turn/start", terminalErrorMessage(frame.Error)))
				}
				return
			}
			var res struct {
				Turn struct {
					ID string `json:"id"`
				} `json:"turn"`
			}
			if json.Unmarshal(frame.Result, &res) == nil && d.turn != nil && res.Turn.ID != "" && d.turn.id == "" {
				d.turn.id = res.Turn.ID
			}
		}
	case "pi":
		switch cmd {
		case "get_state":
			var state struct {
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(frame.Data, &state) == nil {
				d.setSessionLocked(state.SessionID)
			}
		case "prompt":
			if d.turn == nil {
				return
			}
			// A historically failed prompt (Success=false) must finish the
			// reconstructed turn with the original protocol error.
			if !frame.Success {
				d.finish(d.turn, false, d.protocolErrorLocked("prompt", piDiagnostic(terminalErrorMessage(frame.Error))))
				return
			}
			var data struct {
				Disposition string `json:"disposition"`
			}
			if frame.Success && json.Unmarshal(frame.Data, &data) == nil && data.Disposition == "handled" {
				d.finish(d.turn, false, nil)
			}
		}
	case "acp":
		switch cmd {
		case "initialize":
			var init struct {
				AgentCapabilities struct {
					LoadSession bool `json:"loadSession"`
				} `json:"agentCapabilities"`
			}
			if json.Unmarshal(frame.Result, &init) == nil {
				if p, ok := d.proto.(*acpProtocol); ok {
					p.canLoad = init.AgentCapabilities.LoadSession
				}
			}
		case "session/new", "session/load":
			var session acpSessionConfig
			if json.Unmarshal(frame.Result, &session) == nil {
				d.setSessionLocked(session.SessionID)
			}
		case "session/prompt":
			if d.turn == nil {
				return
			}
			turn := d.turn
			turn.parse.text = turn.chunks.String()
			if len(frame.Error) != 0 && string(frame.Error) != "null" {
				d.finish(turn, false, d.protocolErrorLocked("session/prompt", terminalErrorMessage(frame.Error)))
				return
			}
			var result struct {
				StopReason string
				Usage      struct {
					InputTokens, OutputTokens int
				}
			}
			if err := json.Unmarshal(frame.Result, &result); err != nil {
				d.finish(turn, false, err)
				return
			}
			turn.parse.usage = Usage{In: result.Usage.InputTokens, Out: result.Usage.OutputTokens}
			switch result.StopReason {
			case "end_turn":
				d.finish(turn, false, nil)
			case "cancelled":
				d.finish(turn, true, nil)
			default:
				d.finish(turn, false, turn.parse.executionError(result.StopReason))
			}
		}
	}
}

// setSessionLocked records a recovered session identity without the
// wire round trip of setSession (callers hold d.mu).
func (d *stdioDriver) setSessionLocked(id string) {
	if id != "" && d.session == "" {
		d.session = id
	}
}

func (d *stdioDriver) protocolErrorLocked(method, detail string) error {
	state := parseState{backend: d.config.Role.Backend}
	return &driverProtocolError{method: method, cause: state.executionError(detail)}
}

// finalizeDetached mirrors readProcess's terminal path for the shim
// transport: flush carried partial lines, synthesize a terminal turn
// event only when the turn was still unfinished, and emit the exit.
func (d *stdioDriver) finalizeDetached(exit shim.Exit, err error) {
	d.closeBoard()
	d.flushCarries()
	reason := exitReason(d.config.Role.Backend, exit, err)
	d.srcSeq.Store(0)
	d.mu.Lock()
	d.terminal = true
	reason = d.piExitCause(reason)
	d.terminalCause = reason
	if d.turn != nil {
		// Synthesize a terminal event only for a genuinely unfinished
		// turn; normal protocol errors already finished it causally.
		turnErr := reason
		if turnErr == nil {
			turnErr = errors.New("agent turn did not complete before exit")
		}
		d.finish(d.turn, exit.Signal != "", turnErr)
	}
	session := d.session
	d.mu.Unlock()
	d.emit(SessionEvent{Kind: SessionExited, SessionID: session, Err: reason})
	d.queueMu.Lock()
	d.drained = true
	d.queueMu.Unlock()
	d.notifyRelay()
	close(d.done)
}

func exitReason(backend string, exit shim.Exit, err error) error {
	if err != nil {
		return fmt.Errorf("%s session: %w", backend, err)
	}
	if exit.Error != "" {
		return fmt.Errorf("%s session: %s", backend, exit.Error)
	}
	if exit.ExitCode != 0 || exit.Signal != "" {
		return fmt.Errorf("%s session exited: code %d signal %s", backend, exit.ExitCode, exit.Signal)
	}
	return nil
}

// SetTurnAnchor associates the next turn id with the first prompt
// write: the shim records a TurnAnchor (journal seq + byte offset)
// atomically with that write, which a later active Attach rewinds to.
// It may be called before Start; initialization and async protocol
// replies never consume the anchor.
func (d *stdioDriver) SetTurnAnchor(turnID string) {
	d.mu.Lock()
	d.anchorPending = turnID
	d.mu.Unlock()
}

// Detach releases this daemon's ownership: the subscription and the
// event relay close, but the child is never signalled, exit is never
// acknowledged, and the shim keeps serving the socket for the next
// daemon (hot-upgrade.md §6.1 step 3).
func (d *stdioDriver) Detach() error {
	if d.transport == nil {
		return errors.New("detach requires a detached shim transport")
	}
	first := false
	d.detachOnce.Do(func() { first = true })
	if !first {
		return nil
	}
	d.detachedFlag.Store(true)
	d.lifecycleMu.Lock()
	cancel := d.subCancel
	d.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if t := d.transport; t != nil && t.client != nil {
		_ = t.client.Close()
	}
	d.closeBoard()
	d.stopRelay()
	d.mu.Lock()
	d.releasePiTurn()
	d.mu.Unlock()
	return nil
}

// closeDetached is the explicit Close for a shim transport: signal the
// child safely, wait bounded for its exit, and acknowledge only once
// the exit was actually consumed. A detached (abandoned) driver is
// pure local cleanup.
func (d *stdioDriver) closeDetached() {
	defer func() {
		d.mu.Lock()
		d.releasePiTurn()
		d.mu.Unlock()
	}()
	d.stopRelay()
	if d.detachedFlag.Load() {
		return
	}
	t := d.transport
	if t == nil || t.client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), driverRequestTimeout)
	defer cancel()
	st, serr := t.client.Status(ctx)
	if serr != nil || !st.Exited {
		_ = t.client.Signal(ctx, syscall.SIGTERM)
		select {
		case <-d.done:
		case <-time.After(driverCloseGrace):
			killCtx, killCancel := context.WithTimeout(context.Background(), driverRequestTimeout)
			_ = t.client.Signal(killCtx, syscall.SIGKILL)
			killCancel()
			select {
			case <-d.done:
			case <-time.After(driverCloseGrace):
			}
		}
	}
	select {
	case <-d.done:
		// The subscription consumed raw.ndjson through the exit: ack so
		// the shim can shut down while its files stay on disk.
		ackCtx, ackCancel := context.WithTimeout(context.Background(), driverRequestTimeout)
		_ = t.client.AckExit(ackCtx)
		ackCancel()
	default:
	}
	_ = t.client.Close()
}

// Each retry must prove that the old child and shim exited before
// retiring their journal from adoption. Close already reaps direct children.
func (d *stdioDriver) verifyHandshakeCleanup(ctx context.Context) error {
	if d.transport == nil {
		return nil
	}
	meta := d.transport.meta
	if err := waitForShimExit(ctx, meta); err != nil {
		return fmt.Errorf("verify %s handshake teardown: shim %s: %w", d.config.Role.Backend, meta.ShimID, err)
	}
	if err := shim.MarkRetiredHandshake(meta); err != nil {
		return fmt.Errorf("verify %s handshake teardown: shim %s: %w", d.config.Role.Backend, meta.ShimID, err)
	}
	return nil
}

// waitForShimExit polls shimProcessesExited (which validates both process
// identities) within the teardown budget; the parent cause always wins over the
// poll budget's own deadline.
func waitForShimExit(ctx context.Context, meta shim.Meta) error {
	ctxStep, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		exited, err := shimProcessesExited(ctxStep, meta)
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if err != nil {
			return err
		}
		if exited {
			return nil
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-ctxStep.Done():
			return context.Cause(ctxStep)
		case <-ticker.C:
		}
	}
}

func shimProcessesExited(ctx context.Context, meta shim.Meta) (bool, error) {
	if meta.ShimPID <= 0 || meta.ShimStartTime == "" || meta.ChildPID <= 0 || meta.ChildStartTime == "" {
		return false, fmt.Errorf("runner: incomplete process identities for shim %s", meta.ShimID)
	}
	shimLive, err := sysproc.ProcessMatches(ctx, meta.ShimPID, meta.ShimStartTime)
	if err != nil || shimLive {
		return false, err
	}
	childLive, err := sysproc.ProcessMatches(ctx, meta.ChildPID, meta.ChildStartTime)
	return !childLive && err == nil, err
}

// detachedMeta exposes the transport's published shim meta (used by
// callers persisting the re-attach handle and by tests). The in-memory
// launch snapshot never sees anchors the shim appended later, so the
// current meta.json from disk wins when it is readable.
func (d *stdioDriver) detachedMeta() (shim.Meta, bool) {
	if d.transport == nil || d.transport.client == nil {
		return shim.Meta{}, false
	}
	if fresh, err := shim.ReadMeta(d.transport.meta.Dir); err == nil {
		return fresh, true
	}
	return d.transport.meta, true
}

// protocolForBackend resolves the native protocol adapter without the
// launch side effects of sessionProtocol (attach never spawns a CLI).
func protocolForBackend(cfg SessionConfig) (driverProtocol, error) {
	switch cfg.Role.Backend {
	case "pi":
		return piProtocol{}, nil
	case "codex":
		return &codexProtocol{}, nil
	case "claude":
		return &claudeProtocol{sessionID: cfg.SessionID}, nil
	case "acp":
		return &acpProtocol{}, nil
	default:
		return nil, fmt.Errorf("unsupported agent backend %q", cfg.Role.Backend)
	}
}

// logicalRole is the shim's published Meta.Role: the logical role
// carried by ShimIdentity, not the wire backend (which Attach receives
// through cfg and New receives through the protocol adapter).
func (t *detachedTransport) logicalRole() string {
	return t.identity.Role
}

// shimIDFor derives a valid shim directory id: a fresh random UUID
// per Launch. The logical identity stays in shim.Meta for discovery;
// reusing it (concatenated/truncated) collides across a UUID task
// plus task-prefixed ActorIDs and same-actor retries.
func shimIDFor(id ShimIdentity) string {
	_ = id
	return uuid.NewString()
}

// feedReplay drives hand-crafted journal frames through the same
// reconstruction path the subscription uses (unit tests). A parse-level
// failure is returned as a causal error.
func (d *stdioDriver) feedReplay(frames []shim.Frame) error {
	for _, f := range frames {
		d.beginFrame(f)
		if err := d.onShimFrame(f); err != nil {
			return err
		}
		d.endFrame(f)
	}
	return nil
}

var _ = shim.KindDuplex // transport always launches duplex shims
