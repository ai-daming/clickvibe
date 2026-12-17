package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

type SendMode string

const (
	SendSteer     SendMode = "steer"
	SendQueue     SendMode = "queue"
	SendInterrupt SendMode = "interrupt"
)

const (
	SessionProcessStarted = "process_started"
	SessionTurnStarted    = "turn_started"
	SessionActivity       = "activity"
	SessionTurnFinished   = "turn_finished"
	SessionExited         = "exited"

	driverRequestTimeout = 15 * time.Second
	driverCloseGrace     = time.Second
)

var (
	ErrSteerUnsupported = errors.New("backend cannot steer an active turn")
	ErrSessionIdle      = errors.New("session turn is no longer running")
	errSessionClosed    = errors.New("agent session is closed")
)

type SessionConfig = AgentRequest

type SessionEvent struct {
	// leadSubmission is the formal result of an in-process Lead driver. CLI
	// drivers submit through the authenticated turn-specific worker channel.
	// Never populate it from assistant text or deserialize it from CLI output.
	leadSubmission string
	Kind           string
	Text           string
	SessionID      string
	Usage          Usage
	// Model is the backend-reported model actually in effect for the
	// turn's events. It is empty until a backend reports one; a reported
	// literal "default" is ignored in favour of a later real name.
	Model string
	// PiModelRef is the provider-qualified companion of Model captured
	// from Pi assistant events ("provider/" + raw ID, joined verbatim).
	// It stays empty until an observation validates completely, so the
	// bare Model keeps driving attribution, notably standalone runs.
	PiModelRef string
	Err        error
	Aborted    bool
	Trace      runlog.Entry
	// SourceSeq is the shim journal seq of the raw frame the event was
	// derived from (hot-upgrade.md §5.5). It is zero for direct pipes
	// and lets the database dedup events re-emitted by a replay.
	SourceSeq uint64
	// EmittedAt is stamped when this driver queues the event. During journal
	// replay it describes the new emission, independent of the original frame.
	EmittedAt time.Time
	// SourceIndex is the stable zero-based ordinal of the parsed line
	// inside that raw frame, paired with SourceSeq. It is computed as
	// lineOrdinal*4 plus an event-category code (activity=0,
	// turn_started=1, turn_finished=2), so an activity and the final
	// result derived from the same raw line never collide, and replaying
	// the same journal always assigns identical indices. Synthetic
	// events unrelated to a parsed line (process started/exited,
	// synthesized terminals) carry SourceSeq 0 and no index.
	SourceIndex uint32
}

type SessionDriver interface {
	Start(context.Context, SessionConfig) error
	Send(context.Context, string, SendMode) error
	Abort(context.Context) error
	Close() error
	Events() <-chan SessionEvent
	SessionID() string
	ProcessInfo() (int, string)
}

type driverTurn struct {
	codexStartRequest string
	releasePi         func()
	done              chan struct{}
	started           bool
	id                string
	model             string
	modelRef          string // provider-qualified Pi ref, joined from one validated frame
	parse             parseState
	chunks            strings.Builder
	abortPending      bool
	followUp          []string
}

type driverProtocol interface {
	init(context.Context, *stdioDriver) error
	prompt(context.Context, *stdioDriver, *driverTurn, string) error
	steer(context.Context, *stdioDriver, *driverTurn, string, SendMode) error
	abort(context.Context, *stdioDriver, *driverTurn) error
	// consume runs on the stdout reader while the current turn is locked.
	consume(*stdioDriver, *driverTurn, driverFrame, json.RawMessage)
}

type stdioDriver struct {
	cli           CLI
	config        SessionConfig
	proto         driverProtocol
	cmd           *exec.Cmd
	input         *os.File
	output        *os.File
	stderr        *os.File
	pid           int
	marker        string
	opMu          sync.Mutex
	lifecycleMu   sync.Mutex
	writeMu       sync.Mutex
	mu            sync.Mutex
	turn          *driverTurn
	session       string
	model         string
	modelObserved bool
	waiting       map[string]chan driverFrame
	// startupError carries a bounded, redacted startup stderr diagnostic.
	startupError string
	lastStderr   string
	// secrets carries the selected provider credential values so CLI
	// diagnostics can be redacted before they are recorded. Set once at
	// launch, before any reader goroutine observes it. The board token
	// joins it without displacing any provider secret.
	secrets []string
	// boardHintSent marks that the one neutral cv-board help line has
	// already been appended to a delivered prompt.
	boardHintSent bool
	// boardActive marks that a board session handle was acquired and its
	// cleanup registered; it gates the one-time prompt hint.
	boardActive bool
	// boardMu guards the board cleanup registration; boardCleanup is the
	// release callback and boardClosed marks the session released.
	boardMu         sync.Mutex
	boardCleanup    func()
	boardClosed     bool
	terminal        bool
	terminalCause   error
	cancelAdmission context.CancelFunc
	nextID          atomic.Uint64

	// Detached transport (hot-upgrade.md §5/§6): when transport is set
	// the child runs behind an M4 shim and all I/O flows through its
	// control protocol instead of local pipes.
	transport     *detachedTransport
	detachedFlag  atomic.Bool
	detachOnce    sync.Once
	stopOnce      sync.Once
	subCancel     context.CancelFunc
	anchorPending string
	anchorArmed   bool
	srcSeq        atomic.Uint64
	srcIdx        atomic.Uint32
	emitFloor     uint64 // journal seq floor below which replayed events are suppressed

	// Replay state, guarded by mu and touched only by the single
	// subscription goroutine plus attach-time readers.
	subFromSeq     uint64
	watermark      uint64
	gateFired      bool
	replayDone     chan struct{}
	replaying      bool
	flushOnGate    bool
	subErr         error
	sentRequests   map[string]string
	replied        map[string]bool
	pendingReplies []pendingReply
	carryOut       []byte
	carryErr       []byte
	carryIn        []byte
	// carryOutTS/carryErrTS/carryInTS keep the trusted journal timestamp
	// of the frame that last appended to each per-stream line carry, so a
	// line completed by a later frame or flushed at EOF still reports the
	// original evidence time. lineTS mirrors the trusted journal
	// timestamp of the frame data currently being split into lines; the
	// single subscription goroutine writes and consumes it, and direct
	// pipe readers never set it, so their stderr keeps arrival time.
	carryOutTS time.Time
	carryErrTS time.Time
	carryInTS  time.Time
	lineTS     time.Time

	done      chan struct{}
	stop      chan struct{}
	closeOnce sync.Once
	events    chan SessionEvent
	wake      chan struct{}
	queueMu   sync.Mutex
	queue     []SessionEvent
	drained   bool
}

func NewSessionDriver(controlTokenEnv string) SessionDriver {
	return NewSessionDriverWithCLI(CLI{ControlTokenEnv: controlTokenEnv})
}

func NewSessionDriverWithCLI(cli CLI) SessionDriver {
	return newStdioDriver(cli, SessionConfig{}, nil)
}

func newStdioDriver(cli CLI, cfg SessionConfig, proto driverProtocol) *stdioDriver {
	return &stdioDriver{
		cli: cli, config: cfg, proto: proto,
		waiting: make(map[string]chan driverFrame),
		done:    make(chan struct{}), stop: make(chan struct{}), events: make(chan SessionEvent),
		wake: make(chan struct{}, 1),
	}
}

func (d *stdioDriver) Start(ctx context.Context, cfg SessionConfig) error {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	if d.cmd != nil || d.transport != nil && d.transport.client != nil {
		return errors.New("agent session already started")
	}
	select {
	case <-d.stop:
		return errSessionClosed
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg.managed = managedPaths{}
	if d.cli.StateDir != "" {
		paths, workDir, err := d.cli.prepareManagedPaths(ctx, cfg.WorkDir)
		if err != nil {
			return err
		}
		cfg.managed, cfg.WorkDir = paths, workDir
	}
	d.config = cfg
	connName, conn, credValue, err := d.cli.resolveConnection(cfg.Role)
	if err != nil {
		return err
	}
	if conn.CredentialEnv != "" {
		credentialEnv, err := d.cli.applyConnection(&cfg, connName, conn, credValue)
		if err != nil {
			return err
		}
		cfg.credentialEnv = credentialEnv
		// The endpoint joins the credential as a redaction input: provider
		// diagnostics may embed the private route even when the key is
		// already replaced.
		d.secrets = []string{credValue, conn.BaseURL}
	}
	// The board handle is fail-open: any failure here disables the board
	// for this session only. It is acquired after the provider setup so a
	// board token joins the redaction list without being displaced by the
	// provider secret assignment above.
	boardStarted := true
	if board := acquireBoardSession(ctx, d.cli, cfg); board != nil {
		closeFn := board.Close
		if closeFn == nil {
			closeFn = func() {}
		}
		if d.installBoardCleanup(closeFn) {
			cfg.board = board
			d.config = cfg
			d.boardActive = true
			if token := strings.TrimSpace(board.Env[boardTokenEnv]); token != "" {
				d.secrets = append(d.secrets, token)
			}
			boardStarted = false
			defer func() {
				if !boardStarted {
					d.closeBoard()
				}
			}()
		}
	}
	spec, protocol, err := d.cli.sessionProtocol(ctx, cfg)
	if err != nil {
		return err
	}
	d.proto = protocol
	env, err := d.cli.childEnv(cfg)
	if err != nil {
		return err
	}
	child := executable(cfg.Role.Backend)
	if cfg.Role.Backend == "pi" && d.cli.PiInferenceRetry {
		path, err := exec.LookPath(child)
		if err != nil {
			return fmt.Errorf("find Pi executable: %w", err)
		}
		var fallback piFallbackPlan
		if d.cli.PiTurns != nil {
			if ref := strings.TrimSpace(cfg.Role.FallbackModel); ref != "" {
				fallback = piFallbackPlan{
					primary:  sessionModel(cfg),
					fallback: ref,
					cooldown: d.cli.PiTurns.piCooldown(d.cli.StateDir).path(),
					ttl:      piCooldownTTL,
				}
			}
		}
		managedChild, managedSpec, runtimeErr := piRuntime(path, spec, fallback)
		if runtimeErr != nil {
			// Choose the legacy executable before starting a process or
			// dispatching a prompt. Pi retains its native retry policy.
			slog.Warn("runner: starting direct Pi RPC without managed inference retries", "cause", runtimeErr)
			child = path
		} else {
			child, spec = managedChild, managedSpec
		}
	}
	if d.transport != nil {
		if err := d.launchDetached(ctx, child, spec, env); err != nil {
			return err
		}
		boardStarted = true
		d.emitAgentSelection(connName)
		return nil
	}
	cmd := exec.Command(child, spec...)
	cmd.Dir, cmd.Env = cfg.WorkDir, env
	sysproc.SetProcessGroup(cmd)
	if err := d.launch(ctx, cmd); err != nil {
		return err
	}
	boardStarted = true
	d.emitAgentSelection(connName)
	return nil
}

// installBoardCleanup registers fn as the board release callback. When
// the session was already closed the callback runs instead (outside the
// lock) and false is returned; otherwise it is stored and true returned.
func (d *stdioDriver) installBoardCleanup(fn func()) bool {
	d.boardMu.Lock()
	if d.boardClosed {
		d.boardMu.Unlock()
		if fn != nil {
			fn()
		}
		return false
	}
	d.boardCleanup = fn
	d.boardMu.Unlock()
	return true
}

// closeBoard releases the board session handle exactly once. It is safe
// to call from every terminal path: Start failure, raw process exit,
// detached finalization, Detach and Close.
func (d *stdioDriver) closeBoard() {
	d.boardMu.Lock()
	d.boardClosed = true
	fn := d.boardCleanup
	d.boardCleanup = nil
	d.boardMu.Unlock()
	if fn != nil {
		fn()
	}
}

// emitAgentSelection records the selected provider profile and configured
// model as one sanitized trace entry. Only explicit selections are logged;
// legacy roles keep their original traces. The Detail map survives the
// runlog JSON (Action does not); it names the route, never its values.
func (d *stdioDriver) emitAgentSelection(provider string) {
	if provider == "" {
		return
	}
	detail := map[string]string{
		"backend":          d.config.Role.Backend,
		"provider":         provider,
		"configured_model": strings.TrimSpace(d.config.Role.Model),
	}
	if reported := strings.TrimSpace(reportedSessionModel(d)); reported != "" {
		detail["reported_model"] = reported
	}
	d.emitLocal(SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{
		TS: time.Now(), Type: "agent_selection", Detail: detail,
		Action: fmt.Sprintf("provider=%s backend=%s model=%s", provider, d.config.Role.Backend, strings.TrimSpace(d.config.Role.Model)),
	}})
}

// observeReportedModel records a sanitized correction when a named
// connection reports a model that differs from the configured alias. The configured
// alias is preserved; the observation is bounded to the two names and
// never carries endpoint or credential material. Callers hold d.mu.
func (d *stdioDriver) observeReportedModel(model string) {
	reported := strings.TrimSpace(model)
	configured := strings.TrimSpace(d.config.Role.Model)
	if d.config.Role.Provider == "" || reported == "" || reported == configured || d.modelObserved {
		return
	}
	d.modelObserved = true
	d.emitLocal(SessionEvent{Kind: SessionActivity, SessionID: d.session, Model: reported, Trace: runlog.Entry{
		TS: time.Now(), Type: "model_observation",
		Detail: map[string]string{"configured_model": configured, "reported_model": reported},
	}})
}

// redactSecrets replaces selected credential values in diagnostics before
// they are recorded anywhere.
func (d *stdioDriver) redactSecrets(text string) string {
	for _, secret := range d.secrets {
		if strings.TrimSpace(secret) != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	return text
}

func (d *stdioDriver) launch(ctx context.Context, cmd *exec.Cmd) error {
	stdin, input, err := os.Pipe()
	if err != nil {
		return err
	}
	output, stdout, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		_ = input.Close()
		return err
	}
	stderr, errorOutput, err := os.Pipe()
	if err != nil {
		for _, f := range []*os.File{stdin, input, output, stdout} {
			_ = f.Close()
		}
		return err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, errorOutput
	d.lifecycleMu.Lock()
	select {
	case <-d.stop:
		for _, f := range []*os.File{stdin, stdout, errorOutput, input, output, stderr} {
			_ = f.Close()
		}
		d.lifecycleMu.Unlock()
		return errSessionClosed
	default:
	}
	err = cmd.Start()
	for _, f := range []*os.File{stdin, stdout, errorOutput} {
		_ = f.Close()
	}
	if err != nil {
		for _, f := range []*os.File{input, output, stderr} {
			_ = f.Close()
		}
		d.lifecycleMu.Unlock()
		return fmt.Errorf("start %s session: %w", d.config.Role.Backend, err)
	}
	d.cmd, d.input, d.output, d.stderr = cmd, input, output, stderr
	d.pid = cmd.Process.Pid
	marker, identityErr := sysproc.ProcessMarker(ctx, d.pid)
	d.marker = marker
	if identityErr != nil && !errors.Is(identityErr, sysproc.ErrProcessAbsent) {
		// Only an ambiguous identity inspection preempts startup. A known
		// zombie or absent child still delivers its stderr and EOF through
		// the normal protocol path, which produces the usual diagnostics.
		// The reader/reaper must start before Close: Close waits on d.done,
		// which only readProcess can close, so closing first would hang
		// forever on the SIGTERM grace wait.
		go d.deliverEvents()
		go d.readProcess()
		d.lifecycleMu.Unlock()
		_ = d.Close()
		return fmt.Errorf("identify %s session: %w", d.config.Role.Backend, identityErr)
	}
	d.emit(SessionEvent{Kind: SessionProcessStarted})
	go d.deliverEvents()
	go d.readProcess()
	d.lifecycleMu.Unlock()
	return d.initialize(ctx)
}

// initialize runs the protocol handshake over whatever transport the
// driver uses (local pipes or shim write_stdin).
func (d *stdioDriver) initialize(ctx context.Context) error {
	// The Codex protocol owns its own timed handshake budgets (split per
	// phase, reported as *codexHandshakeError); wrapping it in the generic
	// driverRequestTimeout would cut those budgets short, so only the other
	// backends get the outer deadline here.
	if _, codex := d.proto.(*codexProtocol); !codex {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, driverRequestTimeout)
		defer cancel()
	}
	if err := d.proto.init(ctx, d); err != nil {
		if errors.Is(err, ErrHotDetach) || errors.Is(context.Cause(ctx), ErrHotDetach) {
			if d.transport != nil {
				_ = d.Detach()
			} else {
				_ = d.Close()
			}
			return ErrHotDetach
		}
		_ = d.Close()
		d.mu.Lock()
		detail := d.startupError
		d.mu.Unlock()
		if detail != "" {
			state := parseState{backend: d.config.Role.Backend}
			return fmt.Errorf("initialize %s session: %w (%v)", d.config.Role.Backend, err, state.executionError(detail))
		}
		return fmt.Errorf("initialize %s session: %w", d.config.Role.Backend, err)
	}
	return nil
}

func (d *stdioDriver) ProcessInfo() (int, string) {
	d.lifecycleMu.Lock()
	defer d.lifecycleMu.Unlock()
	return d.pid, d.marker
}

func (d *stdioDriver) SessionID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.session
}

func (d *stdioDriver) setSession(id string) error {
	if id == "" {
		return errors.New("backend omitted the session identity")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session != "" && d.session != id || d.config.SessionID != "" && d.config.SessionID != id {
		return errors.New("backend switched the session identity")
	}
	d.session = id
	return nil
}

func (d *stdioDriver) Events() <-chan SessionEvent { return d.events }

func (d *stdioDriver) emit(ev SessionEvent) {
	if d.transport != nil {
		seq := d.srcSeq.Load()
		if seq != 0 && seq < d.emitFloor {
			// Pre-floor replayed history: processed for internal state
			// reconstruction only, never re-emitted into this controller.
			return
		}
		ev.SourceSeq = seq
		if seq != 0 {
			if category, ok := sourceIndexCategory(ev.Kind); ok {
				line := d.srcIdx.Load()
				if line > 0 {
					line--
				}
				ev.SourceIndex = line*4 + category
			} else {
				// Synthetic events unrelated to a parsed line carry no index.
				ev.SourceSeq, ev.SourceIndex = 0, 0
			}
		}
	}
	d.emitLocal(ev)
}

// emitLocal queues an event with no source journal frame.
func (d *stdioDriver) emitLocal(ev SessionEvent) {
	ev.EmittedAt = time.Now()
	d.queueMu.Lock()
	d.queue = append(d.queue, ev)
	d.queueMu.Unlock()
	d.notifyRelay()
}

// sourceIndexCategory maps an event kind onto its category code within
// a parsed line's SourceIndex slot (lineOrdinal*4 + category).
func sourceIndexCategory(kind string) (uint32, bool) {
	switch kind {
	case SessionActivity:
		return 0, true
	case SessionTurnStarted:
		return 1, true
	case SessionTurnFinished:
		return 2, true
	}
	return 0, false
}

func (d *stdioDriver) notifyRelay() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *stdioDriver) deliverEvents() {
	defer close(d.events)
	defer func() {
		d.queueMu.Lock()
		d.queue = nil
		d.queueMu.Unlock()
	}()
	for {
		d.queueMu.Lock()
		if len(d.queue) == 0 {
			drained := d.drained
			d.queueMu.Unlock()
			if drained {
				return
			}
			select {
			case <-d.wake:
			case <-d.stop:
				return
			}
			continue
		}
		ev := d.queue[0]
		d.queue[0] = SessionEvent{}
		d.queue = d.queue[1:]
		d.queueMu.Unlock()
		select {
		case d.events <- ev:
		case <-d.stop:
			return
		}
	}
}

func (d *stdioDriver) Send(ctx context.Context, content string, mode SendMode) error {
	return d.send(ctx, content, mode, false)
}

// SendRunning preserves the mailbox's ownership of a delivery if the turn
// finishes while the controller is trying to steer it.
func (d *stdioDriver) SendRunning(ctx context.Context, content string, mode SendMode) error {
	return d.send(ctx, content, mode, true)
}

func (d *stdioDriver) send(ctx context.Context, content string, mode SendMode, runningOnly bool) error {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	if mode != SendSteer && mode != SendQueue && mode != SendInterrupt {
		return fmt.Errorf("unsupported session send mode %q", mode)
	}
	requestCtx, cancel := context.WithTimeout(ctx, driverRequestTimeout)
	defer cancel()
	if err := d.ready(requestCtx); err != nil {
		return err
	}
	d.mu.Lock()
	turn := d.turn
	d.mu.Unlock()
	if turn != nil {
		if mode == SendInterrupt {
			if err := d.abort(requestCtx, turn); err != nil {
				return err
			}
		} else {
			if err := issueWorkerPrompt(requestCtx); err != nil {
				return err
			}
			err := d.proto.steer(requestCtx, d, turn, content, mode)
			if mode == SendQueue && errors.Is(err, ErrSteerUnsupported) {
				if d.queueAfter(turn, content) {
					return nil
				}
				err = ErrSessionIdle
			}
			if !errors.Is(err, ErrSessionIdle) || runningOnly {
				return err
			}
			if err := d.waitTurn(requestCtx, turn); err != nil {
				return err
			}
		}
	} else if runningOnly {
		return ErrSessionIdle
	}
	if d.piTurns() == nil {
		return d.prompt(requestCtx, content)
	}
	return d.prompt(ctx, content)
}

func (d *stdioDriver) queueAfter(turn *driverTurn, content string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.turn != turn {
		return false
	}
	turn.followUp = append(turn.followUp, content)
	return true
}

func (d *stdioDriver) sendFollowUp(content []string) {
	ctx, cancel := context.WithTimeout(context.Background(), driverRequestTimeout)
	defer cancel()
	for _, message := range content {
		if err := d.Send(ctx, message, SendQueue); err != nil {
			return
		}
	}
}

func (d *stdioDriver) ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-d.stop:
		return errSessionClosed
	case <-d.done:
		return errSessionClosed
	default:
		if d.cmd == nil && d.transport == nil {
			return errors.New("agent session has not started")
		}
		return nil
	}
}

func (d *stdioDriver) prompt(ctx context.Context, content string) error {
	release, err := d.acquirePiTurn(ctx)
	if err != nil {
		return err
	}
	completed := false
	if release != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, driverRequestTimeout)
		defer cancel()
		// If no result can be observed after an uncertain prompt dispatch,
		// reap the session before making the slot available to another turn.
		defer func() {
			if !completed {
				_ = d.Close()
			}
		}()
	}
	// The one neutral board hint rides only the first prompt that is
	// actually delivered; boardHintSent is set only after a successful
	// dispatch so a failed dispatch retries it with the next one.
	var addedHint bool
	if d.boardActive {
		d.mu.Lock()
		if !d.boardHintSent {
			addedHint = true
			content += boardHintLine
		}
		d.mu.Unlock()
	}
	turn := &driverTurn{releasePi: release, done: make(chan struct{}), parse: parseState{
		backend: d.config.Role.Backend, workDir: d.config.WorkDir,
	}}
	d.mu.Lock()
	select {
	case <-d.stop:
		d.mu.Unlock()
		if release != nil {
			release()
		}
		completed = true
		return errSessionClosed
	default:
	}
	if d.terminal {
		d.mu.Unlock()
		if release != nil {
			release()
		}
		completed = true
		return errSessionClosed
	}
	d.lastStderr = ""
	// Arm the pending turn anchor so it rides exactly the first prompt
	// write (never initialization or async protocol replies).
	d.anchorArmed = true
	d.turn = turn
	d.mu.Unlock()
	if err := d.proto.prompt(ctx, d, turn, content); err != nil {
		d.mu.Lock()
		d.anchorArmed = false
		// The addedHint content was never delivered, so boardHintSent stays
		// unset and the hint retries with the next prompt.
		var rejected *driverProtocolError
		if d.turn == turn && (release == nil || errors.As(err, &rejected)) {
			d.releasePiTurn()
			d.turn = nil
			close(turn.done)
			completed = true
		}
		if release != nil && d.terminal {
			// The process reader already released the slot. Let its terminal
			// events drain while the caller handles the tracked exit.
			completed = true
			if d.terminalCause != nil && errors.Is(err, errSessionClosed) {
				err = d.terminalCause
			}
		}
		d.mu.Unlock()
		return err
	}
	d.mu.Lock()
	d.anchorArmed = false
	if addedHint {
		d.boardHintSent = true
	}
	if d.turn == turn {
		d.markStarted(turn)
	}
	d.mu.Unlock()
	completed = true
	return nil
}

func (d *stdioDriver) Abort(ctx context.Context) error {
	d.mu.Lock()
	if d.cancelAdmission != nil {
		d.cancelAdmission()
	}
	d.mu.Unlock()
	d.opMu.Lock()
	defer d.opMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, driverRequestTimeout)
	defer cancel()
	if err := d.ready(ctx); err != nil {
		return err
	}
	d.mu.Lock()
	turn := d.turn
	d.mu.Unlock()
	if turn == nil {
		return nil
	}
	return d.abort(ctx, turn)
}

func (d *stdioDriver) abort(ctx context.Context, turn *driverTurn) error {
	d.mu.Lock()
	if d.turn != turn {
		d.mu.Unlock()
		return nil
	}
	turn.abortPending = true
	turn.followUp = nil
	d.mu.Unlock()
	err := d.proto.abort(ctx, d, turn)
	if err != nil && !errors.Is(err, ErrSessionIdle) {
		d.mu.Lock()
		turn.abortPending = false
		d.mu.Unlock()
		return err
	}
	return d.waitTurn(ctx, turn)
}

func (d *stdioDriver) waitTurn(ctx context.Context, turn *driverTurn) error {
	select {
	case <-turn.done:
		return nil
	case <-d.done:
		return errSessionClosed
	case <-d.stop:
		return errSessionClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// turnModel resolves the model attribution for a turn's events: a
// capture from the turn's own protocol traffic (Pi reports it per
// assistant message) wins over the session-level model observed at the
// handshake (Codex thread/start, Claude system/init), which initializes
// every turn until a newer capture replaces it.
func (d *stdioDriver) turnModel(turn *driverTurn) string {
	if turn.model != "" {
		return turn.model
	}
	return d.model
}

// setSessionModel records a session-level model reported by the backend
// handshake. Callers already holding d.mu assign d.model directly.
func (d *stdioDriver) setSessionModel(model string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.model = model
}

// reportedSessionModel recovers a handshake observation if the first prompt
// fails before the driver can report it on a turn event. It resolves the
// selected concrete driver behind retry wrappers too.
func reportedSessionModel(driver SessionDriver) string {
	if d, _ := selectedStdioDriver(driver); d != nil {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.model
	}
	return ""
}

// markStarted and finish run while d.mu is held. The event is visible before
// the operation waiting for completion is allowed to start another turn.
func (d *stdioDriver) markStarted(turn *driverTurn) {
	if !turn.started {
		turn.started = true
		d.observeReportedModel(d.turnModel(turn))
		d.emit(SessionEvent{Kind: SessionTurnStarted, SessionID: d.session, Model: d.turnModel(turn), PiModelRef: turn.modelRef})
	}
}

func (d *stdioDriver) finish(turn *driverTurn, aborted bool, err error) {
	if d.turn != turn {
		return
	}
	d.markStarted(turn)
	d.observeReportedModel(d.turnModel(turn))
	d.emit(SessionEvent{
		Kind: SessionTurnFinished, Text: turn.parse.text, Usage: turn.parse.usage,
		SessionID: d.session, Model: d.turnModel(turn), PiModelRef: turn.modelRef, Err: err, Aborted: aborted,
	})
	d.releasePiTurn()
	d.turn = nil
	close(turn.done)
	if len(turn.followUp) != 0 && !aborted && err == nil {
		go d.sendFollowUp(turn.followUp)
	}
}

// stopRelay terminates the local event relay exactly once; both
// Detach and Close funnel through it.
func (d *stdioDriver) stopRelay() {
	d.stopOnce.Do(func() { close(d.stop) })
}

func (d *stdioDriver) Close() error {
	d.closeOnce.Do(func() {
		defer d.closeBoard()
		if d.transport != nil {
			d.closeDetached()
			return
		}
		d.lifecycleMu.Lock()
		d.stopRelay()
		if d.cmd == nil {
			close(d.events)
			d.lifecycleMu.Unlock()
			return
		}
		d.lifecycleMu.Unlock()
		_ = d.input.Close()
		select {
		case <-d.done:
			return
		default:
		}
		_ = sysproc.SignalGroup(d.pid, syscall.SIGTERM)
		timer := time.NewTimer(driverCloseGrace)
		defer timer.Stop()
		select {
		case <-d.done:
		case <-timer.C:
			_ = sysproc.SignalGroup(d.pid, syscall.SIGKILL)
			_ = d.output.Close()
			_ = d.stderr.Close()
			<-d.done
		}
	})
	return nil
}

func (d *stdioDriver) readProcess() {
	outputDone := make(chan error, 2)
	go func() { outputDone <- d.scan("stdout", d.output, d.onLine) }()
	go func() { outputDone <- d.scan("stderr", d.stderr, d.onStderr) }()
	wait := make(chan error, 1)
	go func() { wait <- d.cmd.Wait() }()
	var readErr, exitErr error
	for remaining := 2; remaining > 0; {
		select {
		case err := <-outputDone:
			remaining--
			if err != nil && readErr == nil {
				readErr = err
				_ = sysproc.SignalGroup(d.pid, syscall.SIGKILL)
			}
		case exitErr = <-wait:
			wait = nil
			// A tool that outlives the agent can still own an inherited pipe.
			_ = sysproc.SignalGroup(d.pid, syscall.SIGTERM)
			_ = d.output.SetReadDeadline(time.Now().Add(driverCloseGrace))
			_ = d.stderr.SetReadDeadline(time.Now().Add(driverCloseGrace))
		}
	}
	if wait != nil {
		exitErr = <-wait
	}
	_ = sysproc.SignalGroup(d.pid, syscall.SIGKILL)
	for _, file := range []*os.File{d.input, d.output, d.stderr} {
		_ = file.Close()
	}
	d.closeBoard()
	reason := readErr
	if reason == nil {
		reason = exitErr
	}
	if reason == nil {
		reason = errors.New("agent process exited")
	}
	d.mu.Lock()
	d.terminal = true
	reason = d.piExitCause(reason)
	d.terminalCause = reason
	if d.turn != nil {
		turnErr := reason
		if d.config.Role.Backend != "pi" {
			turnErr = fmt.Errorf("%s session: %w", d.config.Role.Backend, reason)
		}
		d.finish(d.turn, false, turnErr)
	}
	d.mu.Unlock()
	d.emit(SessionEvent{Kind: SessionExited, SessionID: d.SessionID(), Err: reason})
	d.queueMu.Lock()
	d.drained = true
	d.queueMu.Unlock()
	d.notifyRelay()
	close(d.done)
}

func (d *stdioDriver) scan(stream string, file *os.File, consume func([]byte)) error {
	scan := newAgentLineScanner(file, stream)
	for scan.Scan() {
		consume(scan.Bytes())
	}
	if err := scan.Err(); err != nil && !errors.Is(err, os.ErrClosed) && !errors.Is(err, os.ErrDeadlineExceeded) {
		return fmt.Errorf("read agent stream: %w", err)
	}
	return nil
}

func (d *stdioDriver) onStderr(line []byte) {
	detail := d.redactSecrets(d.cli.Proxy.RedactURLCredentials(string(line)))
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.config.Role.Backend == "pi" {
		kind := "stderr"
		if wait, ok := strings.CutPrefix(detail, "clickvibe-pi-cooldown: "); ok {
			if ref, cause, ok := piCooldownReport(wait); ok {
				// Journaled stderr replays its original evidence time, so a
				// report adopted after a daemon restart neither resurrects an
				// expired cooldown nor extends a live one; direct stderr
				// arrives in real time and keeps the full TTL.
				evidence := d.lineTS
				if evidence.IsZero() {
					evidence = time.Now()
				}
				if p := d.cli.PiTurns; p != nil && p.piCooldown(d.cli.StateDir).cool(ref, evidence.Add(piCooldownTTL), cause) && d.turn != nil {
					d.emit(SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{
						TS: time.Now(), Type: "waiting", Action: "cooling " + ref + " after " + cause,
					}})
				}
				return
			}
		}
		if wait, ok := strings.CutPrefix(detail, "clickvibe-pi-wait: "); ok {
			kind, detail = "waiting", wait
		}
		detail = piDiagnostic(detail)
		if detail == "" {
			return
		}
		if d.turn != nil {
			if kind == "stderr" {
				d.lastStderr = detail
			}
			d.emit(SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{
				TS: time.Now(), Type: kind, Action: detail,
			}})
			return
		}
	}
	if d.turn != nil {
		d.emit(SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{
			TS: time.Now(), Type: "stderr", Detail: detail,
		}})
	} else if d.session == "" {
		// Blank startup lines carry no diagnostic value; the bounded,
		// redacted detail is preserved only when it says something.
		if strings.TrimSpace(detail) != "" {
			d.startupError = detail
		}
	}
}

func (cli CLI) RunSession(ctx context.Context, req AgentRequest, hooks Hooks) (Result, error) {
	driver := NewSessionDriverWithCLI(cli)
	if req.Role.Backend == "codex" {
		driver = newCodexRetryDriver(driver.(*stdioDriver))
	}
	defer driver.Close()
	if err := driver.Start(ctx, req); err != nil {
		return Result{}, err
	}
	if hooks.Started != nil {
		pid, marker := driver.ProcessInfo()
		if err := hooks.Started(pid, marker); err != nil {
			return Result{}, err
		}
	}
	if hooks.Session != nil && driver.SessionID() != "" {
		if err := hooks.Session(driver.SessionID()); err != nil {
			return Result{}, err
		}
	}
	if err := driver.Send(ctx, req.Prompt, SendSteer); err != nil {
		return Result{SessionID: driver.SessionID(), Model: reportedSessionModel(driver)}, err
	}
	return waitSingleTurn(ctx, driver, hooks, req.reviewDecisionFile != "")
}

// waitSingleTurn drains one turn's events until it finishes (or the
// session exits). It is usable both after Send on a fresh session and
// after attaching to a live one whose turn is already running.
// terminalTurnError identifies a settled turn with no usable result. Caller-side
// persistence, cancellation and transport errors keep their own recovery paths.
type terminalTurnError struct{ error }

func (e terminalTurnError) Unwrap() error { return e.error }

func waitSingleTurn(ctx context.Context, driver SessionDriver, hooks Hooks, hasDecisionFile bool) (Result, error) {
	var model string
	for {
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case event, ok := <-driver.Events():
			if !ok {
				return Result{}, io.ErrUnexpectedEOF
			}
			reported := strings.TrimSpace(event.Model)
			if model == "" && reported != "" && reported != "default" {
				if hooks.Model != nil {
					if err := hooks.Model(event.SessionID, reported); err != nil {
						return Result{}, err
					}
				}
				model = reported
			}
			switch event.Kind {
			case SessionActivity:
				if hooks.Trace != nil {
					entry := event.Trace
					entry.SourceSeq = event.SourceSeq
					entry.SourceIndex = event.SourceIndex
					if err := hooks.Trace(entry); err != nil {
						return Result{}, err
					}
				}
				if hooks.Progress != nil {
					p, err := json.Marshal(map[string]string{"type": event.Trace.Type})
					if err != nil {
						return Result{}, err
					}
					if err := hooks.Progress(p); err != nil {
						return Result{}, err
					}
				}
			case SessionTurnFinished:
				res := Result{Text: event.Text, SessionID: event.SessionID, Usage: event.Usage, Model: model}
				if event.Err != nil {
					if event.Aborted {
						return res, event.Err
					}
					// Providers can fail after emitting an ordinary assistant
					// message. A failed turn cannot deliver a final result.
					return res, terminalTurnError{event.Err}
				}
				if event.Aborted {
					return res, errors.New("agent turn aborted")
				}
				if !hasDecisionFile && strings.TrimSpace(res.Text) == "" {
					return res, terminalTurnError{errors.New("agent did not return a final result")}
				}
				if hooks.Trace != nil {
					entry := runlog.Entry{
						TS: time.Now(), Type: "result",
						Detail:   map[string]string{"text": res.Text, "session_id": res.SessionID},
						TokensIn: res.Usage.In, TokensOut: res.Usage.Out,
					}
					entry.SourceSeq = event.SourceSeq
					entry.SourceIndex = event.SourceIndex
					if err := hooks.Trace(entry); err != nil {
						return res, err
					}
				}
				return res, nil
			case SessionExited:
				if event.Err == nil {
					return Result{}, terminalTurnError{errors.New("agent session exited cleanly before producing a result")}
				}
				return Result{}, terminalTurnError{event.Err}
			}
		}
	}
}
