package github

// Bounded command execution and the redacting log tail behind the CI
// diagnosis: every command is a read under the diagnosis deadline, stdout
// streams into a bounded writer or the redacting tail, stderr keeps a
// bounded redacted tail, only a transient failure is retried once, and a
// missing or unreadable log never fails the diagnosis.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// maxDiagLines bounds the failure-log tail kept per job, maxDiagCols
	// the runes of one kept line and maxDiagLogChars the whole tail.
	maxDiagLines    = 40
	maxDiagCols     = 200
	maxDiagLogChars = 4000
	// maxDiagLineBytes caps one line's kept head; an overlong line is
	// dropped entirely, its private-key markers still scanned.
	maxDiagLineBytes = 8 << 10
	// diagCarryBytes carries the tail of an overlong line across chunk
	// boundaries; it exceeds the longest private-key marker.
	diagCarryBytes = 40
	// A metadata document is read under a byte bound: exceeding it kills
	// the read. A failure log carries no byte bound: it streams to the
	// command's own exit, because its real last line — the root cause —
	// sits at the end.
	maxDiagMetaBytes = 1 << 20
)

var (
	// diagRetryDelay is the short backoff before the single retry of one
	// read. Tests shorten it.
	diagRetryDelay = 300 * time.Millisecond
	// diagDeadline is the total time one diagnosis may spend across all
	// of its reads. Tests replace it.
	diagDeadline = 30 * time.Second
	// diagWaitDelay bounds how long one command's I/O pipes may stay open
	// after its process is done or cancelled. Tests shorten it.
	diagWaitDelay = 2 * time.Second
	// diagCredentials matches the credential wordings the shared redact()
	// misses. It never truncates: only the whole-line redaction runs
	// before any clamp.
	diagCredentials = regexp.MustCompile(`(?i)(?:bearer\s+|basic\s+|(?:token|secret|password|passphrase|authorization|api[_-]?key)\s*["']?\s*[:=]\s*["']?\s*(?:(?:bearer|basic)\s+)?|sk-)[^\s"',;]+`)
)

// diagRedact redacts with the shared patterns plus the broader credential
// wordings above, before any truncation.
func diagRedact(s string) string {
	return redact(diagCredentials.ReplaceAllString(s, "[redacted]"))
}

// ---- bounded command execution ----

// errDiagBound reports a metadata read cut by its byte bound; it is a
// permanent fetch limitation, never retried.
var errDiagBound = errors.New("output exceeded its read bound")

// boundWriter caps how much of a child's stdout is accepted; one chunk
// beyond the remaining bound rejects the whole chunk, marks the hit and
// cancels the child instead of accepting its output forever.
type boundWriter struct {
	w    io.Writer
	left int64
	stop func()
	hit  bool
}

func (b *boundWriter) Write(p []byte) (int, error) {
	if b.hit || int64(len(p)) > b.left {
		if !b.hit {
			b.hit = true
			if b.stop != nil {
				b.stop()
			}
		}
		return 0, errDiagBound
	}
	n, err := b.w.Write(p)
	b.left -= int64(n)
	return n, err
}

// diagRun executes one read-only gh command under the diagnosis context:
// stdout streams into the caller's writer, WaitDelay bounds any
// grandchild that inherited the streams, and the command is waited on
// every path, so no read can hang past its delay.
func (h *Host) diagRun(ctx context.Context, phase string, stdout io.Writer, limit int64, args ...string) error {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(rctx, ghBin, args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var bound *boundWriter
	if limit > 0 {
		bound = &boundWriter{w: stdout, left: limit, stop: cancel}
		stdout = bound
	}
	cmd.Stdout = stdout
	stderr := &logTail{}
	cmd.Stderr = stderr
	cmd.WaitDelay = diagWaitDelay
	start := time.Now()
	if err := cmd.Start(); err != nil {
		obs.External(ctx, phase, h.project.Name, start, err)
		return diagCmdErr(ctx, phase, err, stderr.Tail())
	}
	waitErr := cmd.Wait()
	if c, ok := stdout.(interface{ Close() error }); ok {
		c.Close()
	}
	stderr.Close()
	if bound != nil && bound.hit {
		obs.External(ctx, phase, h.project.Name, start, errDiagBound)
		return &failure{phase: phase, cause: "output exceeded its read bound"}
	}
	// ErrWaitDelay reports only the forced close of pipes a lingering
	// grandchild kept open: the output and exit state were already
	// observed in full.
	if waitErr != nil && !errors.Is(waitErr, exec.ErrWaitDelay) {
		obs.External(ctx, phase, h.project.Name, start, waitErr)
		return diagCmdErr(ctx, phase, waitErr, stderr.Tail())
	}
	obs.External(ctx, phase, h.project.Name, start, nil)
	return nil
}

// diagCmdErr keeps the shared wording: a deadline cut is a transient
// timeout, anything else builds the redacted single-line cause.
func diagCmdErr(ctx context.Context, phase string, err error, stderr string) error {
	if ctx.Err() == context.DeadlineExceeded {
		return &transientFailure{&failure{phase: phase, cause: "command timed out"}}
	}
	return newFailure(phase, err, stderr)
}

// diagRetry retries one read once, only when the failure explicitly
// carries the transient marker and the context is still alive.
func diagRetry(ctx context.Context, attempt func() error) error {
	err := attempt()
	if err == nil || !protocol.IsTransient(err) || ctx.Err() != nil {
		return err
	}
	timer := time.NewTimer(diagRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return err
	case <-timer.C:
	}
	return attempt()
}

// diagRead runs one metadata read under a byte bound, with the single
// transient retry.
func (h *Host) diagRead(ctx context.Context, phase string, args ...string) (string, error) {
	var out string
	err := diagRetry(ctx, func() error {
		var attemptErr error
		out, attemptErr = h.diagDoc(ctx, phase, args...)
		return attemptErr
	})
	if err != nil {
		return "", err
	}
	return out, nil
}

func (h *Host) diagDoc(ctx context.Context, phase string, args ...string) (string, error) {
	var buf bytes.Buffer
	err := h.diagRun(ctx, phase, &buf, maxDiagMetaBytes, args...)
	if err != nil {
		return "", err
	}
	return buf.String(), nil
}

// diagLog streams one failure log into the bounded redacted tail. A read
// cut by the deadline still returns the tail gathered so far.
func (h *Host) diagLog(ctx context.Context, phase string, args ...string) (string, error) {
	tail := &logTail{}
	err := diagRetry(ctx, func() error {
		*tail = logTail{}
		return h.diagRun(ctx, phase, tail, 0, args...)
	})
	return tail.Tail(), err
}

// ---- the redacting tail window ----

// Private-key markers, scanned per chunk and across chunk boundaries.
var (
	diagKeyBegin = []byte("-----BEGIN ")
	diagKeyEnd   = []byte("-----END ")
	diagKeyBody  = []byte("PRIVATE KEY-----")

	keyBeginText = "-----BEGIN "
	keyEndText   = "-----END "
	keyBodyText  = "PRIVATE KEY-----"
)

// logTail accumulates the redacted tail of a streamed line source. Every
// line is redacted before it is truncated, and the private-key state
// spans the whole stream: markers are detected in every chunk and across
// chunk boundaries, so a dropped middle can never hide one.
type logTail struct {
	lines []string
	inKey bool
	buf   []byte // the current line's kept head
	carry []byte // the overlong line's last bytes, for boundary-split markers
	edge  []byte // scratch: carry plus the next chunk's head
	over  bool   // the current line exceeded maxDiagLineBytes
	began bool   // a begin marker was seen in the current overlong line
	ended bool   // an end marker was seen in the current overlong line
}

// Write streams one chunk into the redacting window. Lines are kept only
// once complete; a line beyond the per-line bound drops its text entirely
// while its key markers are still scanned.
func (t *logTail) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		n := len(p)
		if i >= 0 {
			n = i
		}
		t.feed(p[:n])
		if i < 0 {
			break
		}
		t.flushLine()
		p = p[i+1:]
	}
	return total, nil
}

// Close flushes a final line the stream ended without a newline.
func (t *logTail) Close() error {
	t.flushLine()
	return nil
}

// feed consumes one chunk of the current line. The line's head is kept
// up to maxDiagLineBytes; once the line overflows, every further chunk —
// and the boundary to the carried tail — is scanned for key markers.
func (t *logTail) feed(chunk []byte) {
	if !t.over {
		space := maxDiagLineBytes - len(t.buf)
		if len(chunk) <= space {
			t.buf = append(t.buf, chunk...)
			return
		}
		t.buf = append(t.buf, chunk[:space]...)
		chunk = chunk[space:]
		t.over = true
		t.began = bytes.Contains(t.buf, diagKeyBegin) && bytes.Contains(t.buf, diagKeyBody)
		t.ended = bytes.Contains(t.buf, diagKeyEnd) && bytes.Contains(t.buf, diagKeyBody)
		t.carry = append(t.carry[:0], t.buf[max(0, len(t.buf)-diagCarryBytes):]...)
	}
	t.scanMarkers(chunk)
	if len(chunk) >= diagCarryBytes {
		t.carry = append(t.carry[:0], chunk[len(chunk)-diagCarryBytes:]...)
		return
	}
	t.carry = append(t.carry, chunk...)
	if len(t.carry) > diagCarryBytes {
		t.carry = t.carry[len(t.carry)-diagCarryBytes:]
	}
}

// scanMarkers looks for private-key markers in the chunk and across the
// boundary to the carried tail, so a marker split by a chunk edge or by
// the kept-head cut is still detected. A false positive only redacts
// more; a miss would leak key material.
func (t *logTail) scanMarkers(chunk []byte) {
	edge := chunk
	if len(edge) > diagCarryBytes {
		edge = edge[:diagCarryBytes]
	}
	t.edge = append(t.edge[:0], t.carry...)
	t.edge = append(t.edge, edge...)
	began := bytes.Contains(chunk, diagKeyBegin) || bytes.Contains(t.edge, diagKeyBegin)
	ended := bytes.Contains(chunk, diagKeyEnd) || bytes.Contains(t.edge, diagKeyEnd)
	body := bytes.Contains(chunk, diagKeyBody) || bytes.Contains(t.edge, diagKeyBody)
	if began && body {
		t.began = true
	}
	if ended && body {
		t.ended = true
	}
}

func (t *logTail) flushLine() {
	line := string(t.buf)
	over, began, ended := t.over, t.began, t.ended
	t.buf = t.buf[:0]
	t.carry = t.carry[:0]
	t.over, t.began, t.ended = false, false, false
	if over || len(line) > 0 {
		t.emit(line, over, began, ended)
	}
}

// emit pushes one complete line. An overlong line's dropped middle cannot
// be redacted, so nothing of its text is kept; the markers scanned across
// the dropped region still drive the private-key state.
func (t *logTail) emit(line string, over, began, ended bool) {
	if !over {
		began = strings.Contains(line, keyBeginText) && strings.Contains(line, keyBodyText)
		ended = strings.Contains(line, keyEndText) && strings.Contains(line, keyBodyText)
	}
	if began {
		t.inKey = true
	}
	if t.inKey {
		t.push("[redacted-private-key]")
		if ended {
			t.inKey = false
		}
		return
	}
	if over {
		t.push("…[redacted overlong line]")
		return
	}
	if r := []rune(diagRedact(line)); len(r) > maxDiagCols {
		line = "…" + string(r[len(r)-maxDiagCols:])
	} else {
		line = string(r)
	}
	t.push(line)
}

func (t *logTail) push(line string) {
	if len(t.lines) == maxDiagLines {
		t.lines = t.lines[1:]
	}
	t.lines = append(t.lines, line)
}

// Tail joins the kept window under the whole-tail bound.
func (t *logTail) Tail() string {
	out := strings.Join(t.lines, "\n")
	if r := []rune(out); len(r) > maxDiagLogChars {
		out = "…" + string(r[len(r)-maxDiagLogChars:])
	}
	return out
}

// tailBounded keeps the last lines of already-fetched evidence through
// the same redacting window the streamed log path uses.
func tailBounded(s string) string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return ""
	}
	t := &logTail{}
	for _, line := range strings.Split(s, "\n") {
		t.emit(line, false, false, false)
	}
	return t.Tail()
}
