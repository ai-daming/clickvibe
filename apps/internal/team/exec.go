package team

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// runCmd executes argv in dir with the stdin payload. CV_* and CLICKVIBE_*
// environment variables are stripped so no project credential leaks into a
// model or git subprocess. On timeout the whole process group is killed
// (Setpgid plus a Cancel that signals -pgid), so descendants die too.
// Errors are bounded and redacted: the raw argv is never included.
func runCmd(ctx context.Context, argv []string, dir, stdin string) (string, error) {
	return runCommand(ctx, argv, dir, stdin, nil)
}
func runCommand(ctx context.Context, argv []string, dir, stdin string, env []string) (string, error) {
	return runCommandNotify(ctx, argv, dir, stdin, env, nil, nil)
}

// runCommandNotify additionally reports the spawned process's pid once it
// has started, so the caller can record the process group for crash
// recovery, and taps every stdout/stderr write so the member watchdog sees
// streaming output as progress. The child runs in its own group (Setpgid),
// so its pid is the group id its whole subtree lives in. stdout is kept
// whole (callers bind it to contracts); stderr is kept only as a bounded
// tail for diagnosis, never an unbounded buffer.
func runCommandNotify(ctx context.Context, argv []string, dir, stdin string, env []string, notify func(pid int), onOutput func()) (string, error) {
	return runCommandWithStdout(ctx, argv, dir, stdin, env, nil, notify, onOutput)
}

// modelCommandError wraps a model CLI failure with its structured provider
// classification. Transient() reports whether the failure is waitable so
// protocol.IsTransient continues to govern auto-wait without treating billing
// refusals as waitable outages.
type modelCommandError struct {
	err     error
	failure protocol.ModelFailure
}

func (e *modelCommandError) Error() string                       { return e.err.Error() }
func (e *modelCommandError) Unwrap() error                       { return e.err }
func (e *modelCommandError) Transient() bool                     { return e.failure.Waitable() }
func (e *modelCommandError) ModelFailure() protocol.ModelFailure { return e.failure }

func modelFailureOf(err error) (protocol.ModelFailure, bool) {
	var me *modelCommandError
	if errors.As(err, &me) {
		return me.failure, true
	}
	return protocol.ModelFailure{}, false
}

func runCommandWithStdout(ctx context.Context, argv []string, dir, stdin string, env []string, stdoutW io.Writer, notify func(pid int), onOutput func()) (string, error) {
	return runModelCommandWithStdout(ctx, argv, nil, dir, stdin, env, stdoutW, nil, notify, onOutput)
}

func runModelCommandWithStdout(ctx context.Context, argv, rawArgv []string, dir, stdin string, env []string, stdoutW io.Writer, capture *launchCapture, notify func(pid int), onOutput func()) (string, error) {
	return runDuplex(ctx, argv, rawArgv, dir, stdin, env, stdoutW, capture, notify, onOutput, nil)
}

// runDuplex is the single command body behind every trusted-host model
// launch: the command is built here and the shared runDuplexCmd body runs
// it. With send == nil it is the one-shot path: the whole stdin string is
// fed at Start. With send != nil the caller streams input batches from its
// own goroutine; stdin is half-closed when send returns nil, and a send
// error tears the process group down so nothing can hang on a full pipe.
func runDuplex(ctx context.Context, argv, rawArgv []string, dir, stdin string, env []string, stdoutW io.Writer, capture *launchCapture, notify func(pid int), onOutput func(), send func(context.Context, io.Writer) error) (string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return "", fmt.Errorf("empty argv")
	}
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := newCommand(dctx, argv, dir, env)
	return runDuplexCmd(dctx, cancel, cmd, nil, argv, rawArgv, stdin, stdoutW, capture, notify, onOutput, send)
}

// runDuplexCmd is the shared launch body behind runDuplex and the isolated
// model entries: the command is already built for an already-derived
// context, and waitStarted — non-nil only on a constructed isolation entry —
// confirms the real inner command before anything observes the process.
// Until the confirmation lands there is no session notification and no
// duplex input; a failed confirmation cancels the derived context — tearing
// the whole tree down — and reclaims the Wait, so the caller sees the
// start-stage cause and nothing leaks. With send == nil it is the one-shot
// path: the whole stdin string is fed at Start. With send != nil the caller
// streams input batches from its own goroutine; stdin is half-closed when
// send returns nil, and a send error tears the process group down so
// nothing can hang on a full pipe.
func runDuplexCmd(dctx context.Context, cancel context.CancelFunc, cmd *exec.Cmd, waitStarted func() error, argv, rawArgv []string, stdin string, stdoutW io.Writer, capture *launchCapture, notify func(pid int), onOutput func(), send func(context.Context, io.Writer) error) (string, error) {
	diagArgv := diagArgvOf(cmd, argv)
	confirmStarted := func() error {
		if waitStarted == nil {
			return nil
		}
		err := waitStarted()
		if err == nil {
			return nil
		}
		// The inner command never started: the derived context tears the
		// whole tree down and Wait reclaims it, so the caller sees the
		// start-stage cause and nothing survives the failure.
		cancel()
		_ = cmd.Wait()
		return err
	}
	var stdout bytes.Buffer
	bounded := &boundedTail{max: textBound}
	stdoutTail := &boundedTail{max: textBound}
	var errW io.Writer = bounded
	out := stdoutW
	if out == nil {
		out = &stdout
	} else if send != nil {
		// The duplex parser still consumes the full stream; the bounded
		// tail keeps the diagnostic tail instead of an unbounded copy.
		out = io.MultiWriter(out, stdoutTail)
	}
	if capture != nil {
		// The launch journal sees the raw streams before any parsing or
		// bounding: the diagnosis stays bounded, the record keeps the
		// source, and the bound contracts keep their bytes.
		if stdoutW == nil {
			out = io.MultiWriter(&stdout, capture.stdoutTap())
		} else if send != nil {
			// The raw stdout is recorded into the capture ahead of the
			// parser and the bounded tail, so the journal keeps the source
			// even when a parser misbehaves mid-stream.
			out = &tappedLaunchWriter{w: out, cap: capture, stream: "stdout"}
		}
		errW = &tappedLaunchWriter{w: errW, cap: capture, stream: "stderr"}
	}
	// tail keeps the diagnostic output: the whole stdout on the one-shot
	// path, and the bounded stdout tail on the duplex path where
	// the parser (or the capture) owns the raw stream.
	tail := func() string {
		if stdoutW != nil && send != nil {
			return string(stdoutTail.bytes())
		}
		return stdout.String()
	}
	if onOutput != nil {
		out = &tappedWriter{w: out, tap: onOutput}
		errW = &tappedWriter{w: errW, tap: onOutput}
	}
	cmd.Stdout = out
	cmd.Stderr = errW
	if send == nil {
		cmd.Stdin = strings.NewReader(stdin)
		err := cmd.Start()
		if err == nil {
			if werr := confirmStarted(); werr != nil {
				return stdout.String(), classifyCommandFailure(diagArgv, rawArgv, werr, bounded.bytes(), stdin)
			}
			if notify != nil {
				notify(cmd.Process.Pid)
			}
			err = cmd.Wait()
		}
		if err != nil {
			ev, hasEv := claudeFailureFromWriter(stdoutW)
			return stdout.String(), classifyCommandFailureWithEvidence(diagArgv, rawArgv, err, bounded.bytes(), ev, hasEv, stdin)
		}
		return stdout.String(), nil
	}

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return "", fmt.Errorf("%s: stdin pipe: %s", filepath.Base(diagArgv[0]), redactSecrets(oneLine(err.Error())))
	}
	errc := make(chan error, 1)
	err = cmd.Start()
	if err != nil {
		return "", fmt.Errorf("start: %w", classifyCommandFailure(diagArgv, rawArgv, err, nil, stdin))
	}
	if werr := confirmStarted(); werr != nil {
		return "", fmt.Errorf("start: %w", classifyCommandFailure(diagArgv, rawArgv, werr, bounded.bytes(), stdin))
	}
	if notify != nil {
		notify(cmd.Process.Pid)
	}
	recorder := &stdinRecorder{w: stdinPipe, cap: capture}
	go func() {
		serr := send(dctx, recorder)
		if serr == nil {
			// Half-close stdin so the child sees a clean EOF; Wait closes
			// the pipe again after the process exits.
			_ = stdinPipe.Close()
		} else {
			// A stuck or failed writer must not keep the child alive: the
			// Cancel on the derived context kills the whole group.
			cancel()
		}
		errc <- serr
	}()
	err = cmd.Wait()
	cancel()
	sendErr := <-errc
	// A send error drives the kill that follows, so the write failure is
	// the real cause even when Wait reports the signal; a send error that
	// only wraps the derived context's own cancellation is not a write
	// failure.
	if sendErr != nil && !errors.Is(sendErr, context.Canceled) && !errors.Is(sendErr, context.DeadlineExceeded) {
		cause := redactSecrets(oneLine(sendErr.Error()))
		if err == nil {
			return tail(), fmt.Errorf("%s: stdin write: %s", filepath.Base(diagArgv[0]), cause)
		}
		return tail(), fmt.Errorf("stdin write: %s: %w", cause, classifyCommandFailure(diagArgv, rawArgv, err, bounded.bytes(), stdin))
	}
	if err != nil {
		// Flush a trailing partial NDJSON line into the parser before the
		// caller judges the stream; the one-shot path also consumes the
		// evidence directly in classification.
		if send != nil {
			_, _ = claudeFailureFromWriter(stdoutW)
		}
		return tail(), classifyCommandFailure(diagArgv, rawArgv, err, bounded.bytes(), stdin)
	}
	return tail(), nil
}

// classifyCommandFailure keeps the single judgment the one-shot path
// always made: the command's real cause decides, the kept message carries
// the stderr tail, and transient wording maps to a retryable failure.
func classifyCommandFailure(argv, rawArgv []string, err error, stderrTail []byte, stdin string) error {
	return classifyCommandFailureWithEvidence(argv, rawArgv, err, stderrTail, claudeFailureEvidence{}, false, stdin)
}

// stripStdinEcho removes the block that the CLI echoed back from the prompt
// it was given. codex exec writes the whole prompt to stderr as one block
// before its own records, so the echo is recognizable as a complete
// contiguous run of stderr lines equal, in order and byte for byte, to the
// prompt's lines — blank lines included — and that whole-block match runs
// first in every window, full or short. No prompt line may sync on its own:
// a stderr line that merely repeats prompt wording — including the real
// terminal error repeating what the task mentioned — is kept, because the
// full prompt block is absent.
// The caller passes the stderr tail only, so the process error line never
// participates in the removal. Only when the whole block is absent and the
// window fills the whole bound — so the tail was truncated and may begin
// somewhere inside the echoed block — does the longest suffix of the prompt
// that the window replays from its very first byte count as the echo. That
// one contiguous overlap is removed whether the cut fell mid-line or on a
// line boundary; nothing past it is matched and no residual line is ever
// inferred.
func stripStdinEcho(stdin, text string) string {
	if strings.TrimSpace(stdin) == "" || text == "" {
		return text
	}
	echo := strings.TrimSuffix(stdin, "\n")
	echoLines := strings.Split(echo, "\n")
	lines := strings.Split(text, "\n")
	if i := indexEchoBlock(echoLines, lines); i >= 0 {
		kept := make([]string, 0, len(lines))
		kept = append(kept, lines[:i]...)
		kept = append(kept, lines[i+len(echoLines):]...)
		return strings.Join(kept, "\n")
	}
	if len(text) >= textBound {
		n := min(len(echo), len(text))
		for l := n; l > 0; l-- {
			if text[:l] == echo[len(echo)-l:] {
				return text[l:]
			}
		}
	}
	return strings.Join(lines, "\n")
}

// indexEchoBlock returns the position of the complete contiguous prompt
// block (blank lines preserved) inside the stderr lines, or -1.
func indexEchoBlock(echo, lines []string) int {
	if len(echo) == 0 || len(lines) < len(echo) {
		return -1
	}
next:
	for i := 0; i+len(echo) <= len(lines); i++ {
		for k := range echo {
			if lines[i+k] != echo[k] {
				continue next
			}
		}
		return i
	}
	return -1
}

// classifyCommandFailureWithEvidence is the same single classification path
// with optional Claude structured stdout evidence: the raw evidence joins the
// classifier input before any display truncation, while the displayed cause
// is redacted before cutting and stays bounded and single-line. For the
// Codex CLI the known prompt is used to drop echoed task lines first, so
// neither the classification nor the user-facing diagnostic is decided by
// what the task text happens to contain.
func classifyCommandFailureWithEvidence(argv, rawArgv []string, err error, stderrTail []byte, ev claudeFailureEvidence, hasEv bool, stdin string) error {
	if ee, ok := err.(*exec.ExitError); ok {
		ee.Stderr = stderrTail
	}
	exitSource := err.Error()
	if len(stderrTail) > 0 {
		exitSource += "\n" + string(stderrTail)
	}
	causeSource := exitSource
	hasEvidence := hasEv && strings.TrimSpace(ev.Text) != ""
	if hasEvidence {
		causeSource += "\nclaude stdout " + string(ev.Source) + ": " + ev.Text
	}
	// Codex failure logs can mix echoed task text, nonfatal skill warnings,
	// reconnect progress and the terminal error. The known stdin removes the
	// echoed task block from the stderr tail only — the process error line
	// is not part of the echo removal — and classification and the
	// diagnostic then judge the same selected exit evidence. Other CLIs
	// classify the complete cause text.
	judgeSource := causeSource
	if isCodexCLI(rawArgv) {
		judgeSource = err.Error()
		if stripped := stripStdinEcho(stdin, string(stderrTail)); stripped != "" {
			judgeSource += "\n" + stripped
		}
		if hasEvidence {
			judgeSource += "\nclaude stdout " + string(ev.Source) + ": " + ev.Text
		}
	}
	evidenceSource := protocol.SelectModelFailureEvidence(rawArgv, judgeSource)
	label := filepath.Base(argv[0])
	if isCodexCLI(rawArgv) {
		label = filepath.Base(rawArgv[0])
	}
	var e error
	if authNote := codexAuthFailureNote(rawArgv, evidenceSource); authNote != "" {
		e = fmt.Errorf("%s: %s", label, authNote)
	} else if hasEvidence {
		e = fmt.Errorf("%s: %s", label, claudeFailureDiagnostic(exitSource, ev))
	} else if evidenceSource != judgeSource {
		display := evidenceSource
		if display == "" {
			display = err.Error()
		} else if !strings.Contains(display, err.Error()) {
			display = err.Error() + "\n" + display
		}
		e = fmt.Errorf("%s: %s", label, tailLine(redactSecrets(display)))
	} else if nativeCLIFor(rawArgv) == nativeCLIPi {
		e = fmt.Errorf("%s: %s", label, redactSecrets(tailLine(piFailureText(err.Error(), string(stderrTail)))))
	} else {
		e = fmt.Errorf("%s: %s", label, redactSecrets(tailLine(judgeSource)))
	}
	if len(rawArgv) > 0 {
		mf := protocol.ClassifyModelFailure(rawArgv, judgeSource, time.Now())
		if mf.Kind != protocol.ModelFailureNone && mf.Kind != protocol.ModelFailurePermanent {
			return &modelCommandError{err: e, failure: mf}
		}
		return e
	}
	if protocol.TransientWording(causeSource) {
		return &transientCommand{err: e}
	}
	return e
}

// stdinRecorder serializes concurrent writes into the child's stdin pipe
// and records the bytes that actually made it into the pipe — including
// partial writes — in the launch capture's stdin stream, so the raw
// inbound stream is attributable without mixing into the prompt input.
type stdinRecorder struct {
	w   io.Writer
	cap *launchCapture
	mu  sync.Mutex
}

func (r *stdinRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, err := r.w.Write(p)
	if n > 0 && r.cap != nil {
		r.cap.write("stdin", p[:n])
	}
	return n, err
}

// tappedWriter forwards every write and taps the activity callback, so a
// process streaming output counts as progress for the watchdog.
type tappedWriter struct {
	w   io.Writer
	tap func()
}

func (t *tappedWriter) Write(p []byte) (int, error) {
	t.tap()
	return t.w.Write(p)
}

func (t *tappedWriter) failureEvidence() (claudeFailureEvidence, bool) {
	return claudeFailureFromWriter(t.w)
}

// boundedTail keeps the last max bytes written to it: a diagnostic tail,
// never an unbounded buffer. Drops cut back to a UTF-8 character boundary,
// so a rune split across Write calls or across the drop point stays whole.
type boundedTail struct {
	buf []byte
	max int
}

func (b *boundedTail) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - b.max; over > 0 {
		// The byte at the drop point may sit inside a multibyte rune whose
		// head is already dropped: skip its orphaned continuation bytes too.
		for n := 0; over < len(b.buf) && isCont(b.buf[over]) && n < utf8.UTFMax; n++ {
			over++
		}
		b.buf = b.buf[over:]
	}
	return len(p), nil
}

// bytes returns the kept tail as valid UTF-8: malformed external bytes
// become U+FFFD (a trailing rune the stream cut off included), and the
// result is re-trimmed to the byte bound on a character boundary.
func (b *boundedTail) bytes() []byte {
	return []byte(tailCut(sanitizeUTF8(string(b.buf)), b.max))
}

func newCommand(ctx context.Context, argv []string, dir string, env []string) *exec.Cmd {
	cmd := commandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(scrubEnv(), env...)
	configureProcessGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// secretPattern matches credential-shaped values in arbitrary stderr, e.g.
// `Bearer <tok>`, `token: abc123`, `password=xyz`.
var secretPattern = regexp.MustCompile(`(?i)\b(bearer|token|password|passwd|secret|api[_-]?key)\b[":= ]*[A-Za-z0-9._~+/=-]{4,}`)

// redactSecrets replaces credential-shaped strings and the values of CV_* and
// CLICKVIBE_* environment variables with [redacted], so a leaked credential
// never survives in a bounded, one-line failure cause. Every configured
// credential value is an exact secret by variable name alone, whatever its
// length: a genuine credential may be any literal, including true/false/null.
//
// The known non-secret steer controls (CLICKVIBE_STEER, CV_STEER) are exempt
// by name: a suite runs inside a live worker environment whose ambient steer
// flags ("1", "0") travel in os.Environ(), and treating them as secrets
// would rewrite every digit or word of ordinary diagnostics and inflate the
// bounded causes past their limits. Every other credential value is redacted
// whatever literal it carries.
func redactSecrets(s string) string {
	s = secretPattern.ReplaceAllString(s, "$1 [redacted]")
	return redactConfiguredEnvValues(s)
}

// redactConfiguredEnvValues replaces the values of CV_* and CLICKVIBE_*
// environment variables with [redacted]. Shared by every redaction entry so
// the configured-credential pass stays one behavior with one source.
func redactConfiguredEnvValues(s string) string {
	for _, kv := range os.Environ() {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		k, v := envKey(kv[:i]), kv[i+1:]
		if v == "" || k == "CLICKVIBE_STEER" || k == "CV_STEER" {
			continue
		}
		if strings.HasPrefix(k, "CV_") || strings.HasPrefix(k, "CLICKVIBE_") {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	return s
}

// gitIsAncestor reports whether a is an ancestor of (or equal to) b.
func gitIsAncestor(ctx context.Context, repo, a, b string) (bool, error) {
	cmd := commandContext(ctx, "git", "-C", repo, "merge-base", "--is-ancestor", a, b)
	cmd.Env = scrubEnv()
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// revParse resolves a ref to a SHA, or "" when it does not exist.
func revParse(ctx context.Context, repo, ref string) (string, error) {
	cmd := commandContext(ctx, "git", "-C", repo, "rev-parse", "-q", "--verify", ref)
	cmd.Env = scrubEnv()
	out, err := cmd.Output()
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func scrubEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		k := envKey(kv[:i])
		if strings.HasPrefix(k, "CV_") || strings.HasPrefix(k, "CLICKVIBE_") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// sanitizeUTF8 replaces malformed byte sequences with U+FFFD, so external
// tool or model output that already contains illegal UTF-8 never reaches a
// prompt, an event or a model CLI stdin.
func sanitizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

func isCont(b byte) bool { return b&0xC0 == 0x80 }

// headCut keeps the first max bytes of s, cut back to a UTF-8 character
// boundary: the cut sits at a rune start, so every rune ending at or before
// max — including one that ends exactly at max — is kept whole.
func headCut(s string, max int) string {
	if max < 0 {
		max = 0
	}
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

// tailCut keeps the last max bytes of s, skipping the orphaned continuation
// bytes of a rune whose head the cut dropped.
func tailCut(s string, max int) string {
	if max < 0 {
		max = 0
	}
	if len(s) <= max {
		return s
	}
	start := len(s) - max
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, s)
	return bound(s)
}

// tailLine flattens s to one line and keeps its LAST textBound bytes: a
// long failure log's root cause sits at the end, so the kept cause carries
// the tail and marks what was dropped, never just the head. The bound
// stays the same memory bound as bound's. Malformed external bytes become
// U+FFFD before the size decision, so the replacement expansion can never
// push the result past the bound, and the tail is cut on a UTF-8 character
// boundary, so the kept cause is always valid UTF-8.
func tailLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, s)
	s = sanitizeUTF8(s)
	if len(s) > textBound {
		return "…[truncated]" + tailCut(s, textBound)
	}
	return s
}

func bound(s string) string {
	// Sanitize before the size decision: U+FFFD replacement expands the
	// text, so deciding first on raw length would let the short path
	// exceed the bound.
	s = sanitizeUTF8(s)
	if len(s) > textBound {
		return headCut(s, textBound) + "…[truncated]"
	}
	return s
}

func hexID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func (t *team) roleOf(id string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if m := t.members[id]; m != nil {
		return m.role
	}
	return "?"
}

// ---- logging ----

func (t *team) logf(ctx context.Context, agent, role, kind, to, text string) error {
	return t.logEvent(ctx, protocol.Event{Agent: agent, Role: role, Kind: kind, To: to, Text: text})
}

// outboundEvent applies the shared archive-boundary credential rules to one
// team event's text — the claim path and its realpath, the standalone claim
// key and configured credential environment values, each also in JSON-escaped
// form — so every event outlet shares one boundary instead of each producer
// remembering it. The raw model materials (#637 model_in/model_out) and the
// digest-bound original references are kept byte-exact by design: the model
// works inside the claim directory, and an original event names only its
// stored digest. Structured journal summaries go directly from
// journalCore.outbound to logOutboundEvent after field-level scrubbing.
func (t *team) outboundEvent(ev protocol.Event) protocol.Event {
	switch ev.Kind {
	case "model_in", "model_out", protocol.OriginalKind:
		return ev
	}
	ev.Text = t.archiveScrubText(ev.Text)
	return ev
}

// logEvent stamps one team event with the run's identity facts — the
// non-secret session marker and the per-run sequence — and writes it. A
// caller may pre-allocate the ID (an artifact publish binds its pending
// flag to the ID before any IO); otherwise one is allocated here. A
// failed write is kept in t.logErr and ends the run at its next gate,
// exactly like every other lost log line.
// stampEvent stamps one team event with the run's identity facts — the
// non-secret session marker and the per-run sequence — and returns it. A
// caller may pre-allocate the ID (an artifact publish binds its pending
// flag to the ID before any IO); otherwise one is allocated here.
func (t *team) stampEvent(ev protocol.Event) protocol.Event {
	if ev.ID == "" {
		ev.ID = t.newEventID()
	}
	t.mu.Lock()
	ev.Time = time.Now().UTC().Format(time.RFC3339Nano)
	ev.Session = t.session
	t.mu.Unlock()
	return ev
}

// logEvent applies the shared outbound boundary, then stamps and writes.
func (t *team) logEvent(ctx context.Context, ev protocol.Event) error {
	return t.logOutboundEvent(ctx, t.outboundEvent(ev))
}

// logOutboundEvent stamps and writes an already scrubbed event. A second
// text pass over serialized summaries would alter unrelated digest bytes.
func (t *team) logOutboundEvent(ctx context.Context, ev protocol.Event) error {
	err := t.sink.Log(ctx, t.stampEvent(ev))
	if err != nil {
		t.mu.Lock()
		if t.logErr == nil {
			t.logErr = err
		}
		t.mu.Unlock()
	}
	return err
}

// logBestEffort writes one diagnostic event without binding the run's
// health to the write outcome: unlike logEvent, a failed write neither
// sets t.logErr nor ends the run. Use it only for observations that must
// never turn an already-recovered situation into a failure — e.g. the
// in-place transient retry notes, where a diagnostic outage must not kill
// a Team the retry just saved.
func (t *team) logBestEffort(ctx context.Context, agent, role, kind, to, text string) {
	ev := t.outboundEvent(protocol.Event{ID: t.newEventID(), Agent: agent, Role: role, Kind: kind, To: to, Text: text})
	t.mu.Lock()
	ev.Time = time.Now().UTC().Format(time.RFC3339Nano)
	ev.Session = t.session
	t.mu.Unlock()
	_ = t.sink.Log(ctx, ev)
}

// newEventID allocates the next unique event ID under the team lock, so
// a publish can bind its pending protection to an ID before its event
// exists.
func (t *team) newEventID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.evSeq++
	return fmt.Sprintf("ev-%s-%04d", hexID(4), t.evSeq)
}

// logMemberEvent writes one member-scoped event and stamps the member's
// current delegation round, so a re-assigned member's results, failures,
// command progress and artifacts stay attributable to the exact delegation
// that produced them without relying on event order or log wording.
func (t *team) memberEvent(m *member, ev protocol.Event) protocol.Event {
	ev.Agent, ev.Role = m.id, m.role
	t.mu.Lock()
	ev.Delegation = m.deleg
	t.mu.Unlock()
	return ev
}

func (t *team) logMemberEvent(ctx context.Context, m *member, ev protocol.Event) error {
	return t.logEvent(ctx, t.memberEvent(m, ev))
}

func (t *team) firstLogErr() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.logErr
}

// modelOriginalLimit is where oversized model logging stops splitting
// the text into part events and starts streaming the whole original into
// the issue's permanent original store: one event, one digest, byte-exact
// retrieval — instead of dozens of part events a compaction can never
// reassemble faithfully. The threshold stays safely under the 16 MiB
// single-event transport limit plus JSON overhead.
var modelOriginalLimit = 12 << 20

// logModel logs a full model input or output. Text up to modelLogChunk is
// one event; anything larger but still transportable keeps the bounded
// part-event split; a text beyond the transport limit is streamed into
// the original store and logged as a single original event bound to the
// whole content's digest, so the original can be read back byte-exact.
func (t *team) logModel(ctx context.Context, agent, role, kind, text string) error {
	if len(text) <= modelLogChunk {
		return t.logf(ctx, agent, role, kind, "", text)
	}
	if len(text) > modelOriginalLimit {
		return t.logModelOriginal(ctx, agent, role, text)
	}
	parts := (len(text) + modelLogChunk - 1) / modelLogChunk
	for i := 0; i < parts; i++ {
		end := (i + 1) * modelLogChunk
		if end > len(text) {
			end = len(text)
		}
		to := fmt.Sprintf("part %d/%d", i+1, parts)
		if err := t.logf(ctx, agent, role, kind, to, text[i*modelLogChunk:end]); err != nil {
			return err
		}
	}
	return nil
}

func (t *team) failf(ctx context.Context, agent, format string, args ...any) error {
	cause := oneLine(fmt.Sprintf(format, args...))
	if err := t.logf(ctx, agent, t.roleOf(agent), "failure", "", cause); err != nil {
		return err
	}
	return fmt.Errorf("team %s phase: %s", agent, cause)
}

// logModelOriginal keeps one byte-exact original per digest in this run.
func (t *team) logModelOriginal(ctx context.Context, agent, role, text string) error {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	t.originalMu.Lock()
	defer t.originalMu.Unlock()
	if t.originals[digest] {
		return nil
	}
	t.mu.Lock()
	m := t.members[agent]
	t.mu.Unlock()
	ev := protocol.Event{Kind: protocol.OriginalKind, Agent: agent, Role: role}
	if m != nil {
		ev = t.memberEvent(m, ev)
	}
	if _, err := t.publishArtifact(ctx, ev, strings.NewReader(text), ""); err != nil {
		return err
	}
	if t.originals == nil {
		t.originals = make(map[string]bool)
	}
	t.originals[digest] = true
	return nil
}

// ---- per-member bounded context ----

func (t *team) hist(m *member) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, len(m.hist))
	copy(out, m.hist)
	return out
}

// rememberCurrent appends one line to the member's history only while the
// member's history generation is unchanged: a rotation (size threshold or
// design reset) that lands while a call is finishing must not receive the
// finishing call's stale output in its fresh session.
func (t *team) rememberCurrent(m *member, gen int, line string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if m.histGen != gen {
		return
	}
	m.hist = append(m.hist, oneLine(line))
	if len(m.hist) > histCap {
		m.hist = m.hist[len(m.hist)-histCap:]
	}
}

// note queues a system note for the member's next model turn. The note is
// an outbound text to both the event sink and the member's inbox, so it
// passes the shared archive boundary before either.
func (t *team) note(id, text string) {
	text = t.archiveScrubText(text)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	t.logf(ctx, "system", "system", "note", id, oneLine(text))
	t.mu.Lock()
	t.inbox[id] = append(t.inbox[id], msg{From: "system", Text: text})
	t.mu.Unlock()
}

func (t *team) drain(id string) []msg {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.drainLocked(id)
}

// A discussion cannot take a formal assignment or a Lead's follow-up
// to a peer discussion. Leave that suffix in order for the slot owner.
func (t *team) drainLocked(id string) []msg {
	in := t.inbox[id]
	if m := t.members[id]; m != nil && m.discussionFrom != "" {
		for i, v := range in {
			if v.item != "" || v.From == "lead" && !v.Group && m.discussionFrom != "lead" {
				t.inbox[id] = in[i:]
				return in[:i:i]
			}
		}
	}
	t.inbox[id] = nil
	return in
}

// flushInboxes logs any message left unanswered when the team finishes, so no
// cross-team message silently disappears.
func (t *team) flushInboxes(ctx context.Context) {
	t.mu.Lock()
	pending := t.inbox
	t.inbox = map[string][]msg{}
	t.mu.Unlock()
	for id, ms := range pending {
		for _, m := range ms {
			t.logf(ctx, "system", "system", "undelivered", id, oneLine(m.From+": "+m.Text))
		}
	}
}

// ---- git helpers ----

func (t *team) worktree(ctx context.Context, at, name string) (string, error) {
	// Reserve the publication ref once, but never check it out for an agent.
	// Local experiments must not move the expected old value for publish.
	if name == "lead" && t.job.Head == "" && t.oldRef == "" {
		if _, err := runCmd(ctx, []string{"git", "-C", t.repo, "update-ref", "refs/heads/" + t.branch, at, ""}, t.dir, ""); err != nil {
			return "", fmt.Errorf("phase worktree-add: reserve branch: %w", err)
		}
		t.oldRef = at
		t.reserved = true
	}
	root := filepath.Join(t.dir, "wt")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("phase worktree-add: %v", err)
	}
	wt, err := os.MkdirTemp(root, name+"-")
	if err != nil {
		return "", fmt.Errorf("phase worktree-add: %v", err)
	}
	created := false
	defer func() {
		if !created {
			_ = os.RemoveAll(wt)
		}
	}()
	if _, err := runCmd(ctx, []string{"git", "clone", "--shared", "--no-checkout", "--", t.repo, wt}, t.dir, ""); err != nil {
		return "", fmt.Errorf("phase worktree-add: %v", err)
	}
	if err := preparePrivateRepo(ctx, t.repo, wt, at); err != nil {
		return "", fmt.Errorf("phase worktree-add: %v", err)
	}
	created = true
	t.mu.Lock()
	t.wts = append(t.wts, wt)
	t.mu.Unlock()
	return wt, nil
}

// cleanup removes only the private copies this run created, including any
// partially created copy. It never touches source repository metadata or
// unrelated directories.
func (t *team) cleanup(ctx context.Context) {
	t.mu.Lock()
	wts := t.wts
	t.wts = nil
	t.mu.Unlock()
	root := filepath.Join(t.dir, "wt")
	for _, wt := range wts {
		rel, err := filepath.Rel(root, wt)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		forgetClone(wt)
		_ = os.RemoveAll(wt)
		forgetTrustedClone(wt)
		forgetCLIStateSources(wt)
	}
}

// A worker tip includes all its commits, including any conflict resolution.
func captureCommits(ctx context.Context, repo, wt, base, id string) ([]string, error) {
	defer rememberClone(repo, wt)()
	if !fullGitSHA(base) {
		return nil, fmt.Errorf("phase base: invalid full commit SHA")
	}
	if _, err := privateGit(ctx, wt, "", "add", "-A"); err != nil {
		return nil, fmt.Errorf("phase stage: %v", err)
	}
	st, err := privateGit(ctx, wt, "", "status", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("phase status: %v", err)
	}
	if strings.TrimSpace(st) != "" {
		if _, err := privateGit(ctx, wt, "", "-c", "user.name=clickvibe", "-c", "user.email=clickvibe@local", "commit", "-qm", "task: "+id); err != nil {
			return nil, fmt.Errorf("phase commit: %v", err)
		}
	}
	rawHead, err := privateGit(ctx, wt, "", "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("phase head: %w", err)
	}
	head := strings.TrimSpace(rawHead)
	if !fullGitSHA(head) || len(head) != len(base) {
		return nil, fmt.Errorf("phase head: invalid full commit SHA")
	}
	if head == base {
		return nil, nil
	}
	if err := importPrivateCommits(ctx, repo, wt, base, head); err != nil {
		return nil, fmt.Errorf("phase import: %v", err)
	}
	if ok, err := gitIsAncestor(ctx, repo, base, head); err != nil {
		return nil, fmt.Errorf("phase ancestry: %w", err)
	} else if !ok {
		return nil, fmt.Errorf("phase ancestry: head %s is not on base %s", short(head), short(base))
	}
	return []string{head}, nil
}

var errConflict = errors.New("merge conflict")

// Merge in scratch space, leaving every original tip intact on conflict.
// The scratch worktree's registration in the project repo never outlives
// this run: the removal runs in this function's own defer on an independent
// bounded context, so a budget stop or a revoke that cancelled the merge
// context still releases it. A removal that still fails — a busy or locked
// repo — leaves the directory and its registration in place and is never
// deleted over: the Runner's crash sweep releases exactly these paths with
// a two-sided ownership check and reports the failure.
func integrate(ctx context.Context, repo, dir, base string, commits []string) (string, error) {
	wt := filepath.Join(dir, "integrate-"+hexID(3))
	if _, err := runCmd(ctx, []string{"git", "-C", repo, "worktree", "add", "--detach", wt, base}, dir, ""); err != nil {
		return "", fmt.Errorf("phase integrate-worktree: %v", err)
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer dcancel()
		_, _ = runCmd(dctx, []string{"git", "-C", repo, "worktree", "remove", "--force", wt}, dir, "")
	}()
	for _, c := range commits {
		if out, err := runCmd(ctx, []string{"git", "-c", "user.name=clickvibe", "-c", "user.email=clickvibe@local", "-c", "commit.gpgsign=false", "merge", "--ff", "--no-edit", c}, wt, ""); err != nil {
			if files, _ := runCmd(ctx, []string{"git", "diff", "--name-only", "--diff-filter=U"}, wt, ""); files != "" {
				ours, _ := revParse(ctx, wt, "HEAD")
				return "", fmt.Errorf("%w between %s and %s in %s. Delegate resolution to a Worker and integrate the result", errConflict, ours, c, redactSecrets(oneLine(files)))
			}
			return "", fmt.Errorf("phase integrate: merge %s: %w %s", short(c), err, redactSecrets(oneLine(out)))
		}
	}
	// The integration scratch is a linked worktree of the trusted project
	// repository (its .git file points into repo/.git/worktrees). The
	// worktree add and merge above are trusted host operations, so the
	// resulting HEAD is read on the same trusted host side: the sandbox
	// view of a private clone never covers a repository metadata symlink.
	out, err := runCmd(ctx, []string{"git", "-C", wt, "rev-parse", "HEAD"}, wt, "")
	if err != nil {
		return "", fmt.Errorf("phase integrate-head: %v", err)
	}
	return strings.TrimSpace(out), nil
}

// syncLead keeps experiments available for diagnosis, without carrying
// tracked or untracked edits into a different integration snapshot.
func (t *team) syncLead(ctx context.Context, lead *member, cand string) error {
	if err := t.verifyCandidate(ctx, lead.wt, t.base); err == nil {
		if cand == t.base {
			return nil
		}
		_, err = privateGit(ctx, lead.wt, "", "checkout", "--detach", cand)
		return err
	}
	wt, err := t.worktree(ctx, cand, "lead")
	if err != nil {
		return err
	}
	previous := lead.wt
	t.mu.Lock()
	lead.wt = wt
	if previous != "" {
		lead.readOnlyWorktrees = append(lead.readOnlyWorktrees, previous)
	}
	t.mu.Unlock()
	t.note("lead", "Previous investigation preserved in "+previous+". Continue on the clean candidate.")
	return nil
}

func checkCommand(argv []string) string {
	return oneLine(redactSecrets(strings.Join(argv, " ")))
}

func (t *team) checks(ctx context.Context, wt, phase string) error {
	journal := t.evidenceJournalOf()
	t.mu.Lock()
	baseline, project := t.job.Base, t.job.Project
	if baseline == "" && len(project.CheckEvidence) == 0 {
		baseline = t.base
	}
	t.mu.Unlock()
	if err := project.ValidateCheckEvidence(); err != nil {
		return err
	}
	var passed, scopes []string
	for i, argv := range project.Checks {
		desc := fmt.Sprintf("check %d (%s)", i, checkCommand(argv))
		timeout := defTimeout
		if t.models.TimeoutSeconds > 0 {
			timeout = time.Duration(t.models.TimeoutSeconds) * time.Second
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		// Environment-fact derivation (issue #1020): re-derived before each
		// actual check from that step's argv, zero-based index and the current
		// copy, so a check that changes a declaration (e.g. rewrites
		// .node-version) is seen by the next step's derivation. Every caller
		// of t.checks — review, queue-verify, recovery runs and synthesized
		// candidates — re-derives its own snapshot from its own copy; nothing
		// is persisted or reused across candidates. Fail-open: any resolution
		// problem is logged as unknowns and never changes the checks, their
		// order or their outcome.
		t.resolveCheckEnv(ctx, wt, newWorktreeReader(wt), checkenvEntry(i, argv))
		// Toolchain requirement (issue #1021): the shared execution-preparation
		// requirement for exactly this entry, derived from the current copy's
		// hard checkenv facts through the shared contract — never re-derived or
		// cached here. A typed error means the entry's declared facts provably
		// have no satisfying toolchain; the check then fails before anything
		// starts instead of silently running a default release. Any other
		// resolution problem stays fail-open: a nil requirement keeps the
		// existing default-release behavior.
		requirement, requirementErr := checkEntryRequirement(ctx, wt, checkenvEntry(i, argv))
		// Provable wrapper families (issue #1021): the managed families this
		// entry invokes through a wrapper script or command string, from the
		// same static trace — prepared additively, argv untouched. Fail-open:
		// an unprovable wrapper yields none.
		families := CheckEntryFamilies(ctx, wt, checkenvEntry(i, argv))
		// The formal check entry (#642): one attributable evidence record per
		// configured check, real phase and pinned baseline. Checks run with no
		// member binding — Worker IDs cannot contain '@', and no reviewer or
		// Lead identity is inferred here. Capture is fail-open: without an
		// attached journal (nil in direct calls and tests) the run is exactly
		// the old path and production offers no switch to disable capture.
		ident := EvidenceIdent{Kind: EvidenceCheck, Session: t.session, Member: "@checks",
			Role: "system", Deleg: 0, Seq: t.nextCheckEvidenceSeq("@checks"), Inst: t.evidenceInstance()}
		var observedCommit string
		meta := checkEvidenceRun{Index: i, Phase: phase, Baseline: baseline, ObservedCommit: &observedCommit,
			Requirement: requirement, RequirementErr: requirementErr, Families: families}
		if cfg, ok := project.CheckEvidence[i]; ok {
			desc = t.checkDiagnostic(desc)
			meta.Config = cfg
			meta.Tests = &protocol.CheckTestEvidence{}
		}
		output, err := t.runCheckEvidence(cctx, argv, wt, journal, ident, meta)
		if cctx.Err() != nil {
			err = cctx.Err()
		}
		cancel()
		if observedCommit == "" {
			observedCommit = "unverified commit"
		}
		location := fmt.Sprintf(" at %s in %s", observedCommit, t.checkWorkdirLabel(wt))
		if baseline != "" && baseline != observedCommit {
			location += " (target baseline " + baseline + ")"
		}
		detail := ""
		if out := strings.TrimSpace(redactSecrets(output)); out != "" {
			// Preserve both the first failure and the final test summary.
			// Sanitize before the cut so headCut never backs over a long
			// run of orphaned continuation bytes from raw tool output.
			out = sanitizeUTF8(out)
			const side = textBound / 4
			if len(out) > 2*side {
				out = headCut(out, side) + " … " + tailCut(out, side)
			}
			detail = " — " + oneLine(out)
		}
		if err != nil {
			scope := ""
			if meta.Tests != nil && len(meta.Tests.Gaps) > 0 {
				scope = " — " + checkTestScope(meta.Tests)
			}
			failure := oneLine(fmt.Sprintf("%s failed: %v%s%s", desc+location, err, scope, detail))
			t.logf(ctx, "team", "system", "check", "", failure)
			// A typed pre-start missing-prerequisite error keeps its typed
			// fact alongside the unchanged failure line, bound to this
			// check's zero-based index and exact configured argv; the
			// message and the archived start-failed record stay identical.
			var missing *execprep.MissingError
			if errors.As(err, &missing) {
				return &checkMissingError{missing: missing, failure: failure, index: i, argv: append([]string(nil), argv...)}
			}
			return errors.New(failure)
		}
		line := oneLine(desc + " passed" + location + " — " + checkTestScope(meta.Tests) + detail)
		if err := t.logf(ctx, "team", "system", "check", "", line); err != nil {
			return err
		}
		passed = append(passed, line)
		if meta.Tests != nil {
			scopes = append(scopes, t.checkDiagnostic(fmt.Sprintf("check %d evidence scope: %s", i, checkTestScope(meta.Tests))))
		}
	}
	t.mu.Lock()
	t.checksDesc = strings.Join(passed, "\n")
	t.checkTestScopes = scopes
	t.mu.Unlock()
	return nil
}

// candidateChangedError is a fact observed about the candidate tree itself:
// the worktree is dirty or HEAD moved off the reviewed SHA. It is never
// transient — no retry can clear it and publication must never pass it.
type candidateChangedError struct{ msg string }

func (e *candidateChangedError) Error() string { return e.msg }

// privateGitVerify is the sandbox boundary verifyCandidate's read-only git
// commands run through. Production passes the real sandboxCommand; tests
// substitute it to reproduce sandbox transient failures deterministically.
var privateGitVerify = isolatedCommand(sandboxCommand).privateGit

// verifyCandidate asserts the reviewed worktree is still clean and pinned to
// the candidate SHA. The read-only sandbox git commands may die transiently
// — the host killed the sandbox process or the attempt hit its timeout —
// without any candidate change behind them, so each attempt keeps its own
// bound and the whole check retries in place under the shared bounded short
// backoff; a parent cancellation (pause, revoke, budget stop) cuts every
// backoff and retry at once through the derived context. A real dirty
// worktree or a moved HEAD is never retried: it is a candidateChangedError
// and publication must never pass it. When the retry window is exhausted
// the last sandbox failure is returned typed transient with its real cause
// preserved, so the existing auto-wait path decides instead of a hard
// failure that reads as a changed candidate.
func (t *team) verifyCandidate(ctx context.Context, wt, cand string) error {
	attempts, backoff, window := t.readRetryPolicy()
	if err := ctx.Err(); err != nil {
		return err
	}
	rctx, rcancel := context.WithCancel(ctx)
	defer rcancel()
	var last error
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := verifyCandidateAttempt(rctx, wt, cand)
		if err == nil {
			return nil
		}
		var real *candidateChangedError
		if errors.As(err, &real) {
			return real
		}
		last = err
		if attempt == 0 {
			// The retry window only starts once a first transient failure is
			// observed; one shared deadline derived from the parent covers the
			// backoff sleeps and every retry attempt, so the exhausted check
			// can never stretch past the bound while a parent cancellation
			// still ends it at once.
			var wcancel context.CancelFunc
			rctx, wcancel = context.WithDeadline(ctx, time.Now().Add(window))
			defer wcancel()
		}
		next := attempt + 1
		if next > attempts || rctx.Err() != nil {
			return &transientCommand{err: fmt.Errorf("candidate sandbox verify: %v", last)}
		}
		select {
		case <-rctx.Done():
			if err := ctx.Err(); err != nil {
				return err
			}
			return &transientCommand{err: fmt.Errorf("candidate sandbox verify: %v", last)}
		case <-time.After(backoff(attempt)):
		}
	}
}

// verifyCandidateAttempt runs one bounded read-only sandbox verification:
// the private clone must be clean and pinned to the candidate SHA.
func verifyCandidateAttempt(ctx context.Context, wt, cand string) error {
	actx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	st, err := privateGitVerify(actx, wt, "", "status", "--porcelain")
	if err != nil {
		return err
	}
	if strings.TrimSpace(st) != "" {
		return &candidateChangedError{msg: fmt.Sprintf("worktree dirty: %s", oneLine(st))}
	}
	head, err := privateGitVerify(actx, wt, "", "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if strings.TrimSpace(head) != cand {
		return &candidateChangedError{msg: fmt.Sprintf("head moved from %s to %s", short(cand), short(strings.TrimSpace(head)))}
	}
	return nil
}

// publish performs a compare-and-swap update-ref of the stable branch to the
// candidate. The expected old value — captured at startup, "" when absent —
// is always passed, so an unexpected concurrent change is never overwritten.
func (t *team) publish(ctx context.Context, base, cand string, rec protocol.Review) (protocol.Result, error) {
	return t.publishWithWorkers(ctx, base, cand, rec, t.workerEvidence(cand))
}

// publishWithWorkers is publish carrying the exact verified Worker evidence
// lines the approving round bound. A recovered approval reuses its fixed
// Worker evidence lines; a fresh review derives them from the current
// adopted results.
func (t *team) publishWithWorkers(ctx context.Context, base, cand string, rec protocol.Review, workers []string) (protocol.Result, error) {
	name := t.branch
	argv := []string{"git", "-C", t.repo, "update-ref", "refs/heads/" + name, cand, t.oldRef}
	if _, err := runCmd(ctx, argv, t.dir, ""); err != nil {
		return protocol.Result{}, fmt.Errorf("team publish phase update-ref: %v", err)
	}
	got, err := revParse(ctx, t.repo, "refs/heads/"+name)
	if err != nil || got != cand {
		return protocol.Result{}, fmt.Errorf("team publish verify: branch %s is %s not %s", name, short(got), short(cand))
	}
	// Actual evidence: changed files and the real check outcomes.
	diff, err := runCmd(ctx, []string{"git", "-C", t.repo, "diff", "--name-only", base + ".." + cand}, t.dir, "")
	if err != nil {
		return protocol.Result{}, fmt.Errorf("team publish evidence diff: %v", err)
	}
	files := strings.Fields(diff)
	// The result carries the exact issue version the review judged, so the
	// Server can verify the digest pairing and a returned round hands over
	// the true reviewed version instead of the claimed one. The review is
	// the approving round's record — the program-bound identity, round and
	// version facts plus the reviewer's stated contract — rebound to this
	// exact candidate, baseline and version.
	rec.Head, rec.Base, rec.Digest = cand, base, t.job.Digest
	res := protocol.Result{
		Status: "ready", Summary: rec.Message, Head: cand, Spec: t.spec,
		IssueTitle: t.job.Issue.Title, IssueBody: t.job.Issue.Body,
		Review: rec,
	}
	ev := append([]string(nil), workers...)
	ev = append(ev, "reviewer: "+rec.Message, "candidate "+cand, "changed files: "+strings.Join(files, ", "))
	if len(t.job.Project.Checks) == 0 {
		ev = append(ev, "checks: none configured")
	} else {
		for i := range t.job.Project.Checks {
			ev = append(ev, fmt.Sprintf("check %d passed (%s)", i, checkCommand(t.job.Project.Checks[i])))
		}
		for i := range t.job.Project.Checks {
			if _, configured := t.job.Project.CheckEvidence[i]; !configured {
				ev = append(ev, fmt.Sprintf("check %d evidence scope: %s", i, checkTestScope(nil)))
			}
		}
		if rec.Basis != nil {
			ev = append(ev, rec.Basis.CheckTestScopes...)
		}
	}
	res.Evidence = strings.Join(ev, "\n")
	if err := t.logf(ctx, "team", "system", "publish", "", name+" -> "+cand); err != nil {
		return protocol.Result{}, err
	}
	return res, nil
}

// Native observations describe the checkout at command start. A subsequent
// commit cannot retroactively establish which files the command exercised.
func (s *toolSession) observeCommand(command, stage, output string) bool {
	return s.observeCommandSnap("cv_exec:command", command, stage, output, nil)
}

// observeLegacyCommand is the modeltools.Handler Command callback for the
// legacy command notification channel. A wrapper CLI can report a shell
// command directly instead of through native tool reports, so a completed
// or failed return is also a Worker tool return: capture the end checkout
// once and observe the worker's own commit with that same snapshot. The
// internal cv_exec display calls use observeCommand and are observed once at
// the tool handler's return, so one return never observes twice.
func (s *toolSession) observeLegacyCommand(command, stage, output string) bool {
	var snap *nativeCheckoutSnapshot
	if (stage == "completed" || stage == "failed") && !s.reply && s.me.role == "worker" {
		taken := nativeCheckoutObservation(s.ctx, s.me.wt)
		snap = &taken
	}
	pending := s.observeCommandSnap("legacy:command", command, stage, output, snap)
	if snap != nil {
		s.observeWorkerToolReturn(snap)
	}
	return pending
}

// observeCommandSnap is observeCommand with an already-taken checkout
// snapshot: the native tool path needs the same snapshot for its evidence
// record, so it is taken once and shared instead of running git twice.
func (s *toolSession) observeCommandSnap(id, command, stage, output string, snap *nativeCheckoutSnapshot) bool {
	m, t := s.me, s.team
	switch stage {
	case "started", "completed", "failed":
		// A command lifecycle event is progress too: the watchdog watches
		// the member's observable work, not only its tool-call bookkeeping.
		s.prog.touch()
	default:
		return false
	}
	var line string
	switch stage {
	case "started":
		// The tick snapshot names this command by its recognized head, for
		// native commands and cv_exec alike; arguments never travel.
		label := protocol.CommandActivity(command)
		s.prog.setActiveTool(id, label)
		s.setActivity(label)
		if snap == nil {
			taken := nativeCheckoutObservation(s.ctx, m.wt)
			snap = &taken
		}
		head := snap.Head
		if head == "" {
			head = "unknown"
		}
		if snap.StatusErr != "" {
			head += " (status unknown)"
		} else if snap.Status != "" {
			head += " (dirty)"
		}
		// The execution directory is recorded claim-relative so the
		// credential-bearing claim path never travels outbound.
		line = fmt.Sprintf("started in %s at %s: %s", t.nativeToolWorktreeLabel(m.wt), head, command)
	case "completed", "failed":
		s.prog.setActiveTool(id, "")
		line = fmt.Sprintf("%s %s — %s", stage, command, output)
	default:
		return false
	}
	line = oneLine(redactSecrets(t.nativeToolScrubClaimPath(line)))
	t.mu.Lock()
	m.progress = append(m.progress, line)
	if len(m.progress) > 6 {
		m.progress = m.progress[len(m.progress)-6:]
	}
	pending := hasDirectInput(t.inbox[m.id], m.id)
	t.mu.Unlock()
	_ = t.logMemberEvent(s.logContext(), m, protocol.Event{Kind: "command", Text: line})
	return pending
}
