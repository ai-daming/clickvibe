package team

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strconv"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The launch journal records one entry per actual model CLI launch, bound
// to the identities the team already has: the run session marker, the
// member and its dispatch delegation, the member's per-run launch sequence
// and the attempt index inside one member round (a fallback tries several
// CLIs in turn; the same member may also reason several times per call).
// The entry keeps the original prompt, the raw stdout and stderr before
// any parsing, the final text the member actually received, the outcome
// with its cause, and the timing.
//
// Capture is fail-open for inference: no journal failure ever changes a
// model call's result. Cleanup stays fail-closed on the journal side — the
// native session spooling happens here before the private CLI directory is
// removed, and the journal decides what persists.

// LaunchIdent identifies one actual CLI launch from existing identities
// only. Session is the team run's non-secret marker, Member the member id,
// Launch the member's 1-based launch sequence across the whole run, and
// Attempt the 1-based attempt within one member round (fallback order).
type LaunchIdent struct {
	Session string
	Member  string
	Deleg   int // the member's delegation round within the run; 0 = no delegation (Lead, reviewers)
	Launch  int
	Attempt int
}

// LaunchRecord is one completed CLI launch. RawStdout and RawStderr carry
// the unprocessed streams exactly as the CLI wrote them — before the
// Claude stream extractor or any other parsing. Unknown provider facts are
// absent, never zero-filled.
type LaunchRecord struct {
	Ident     LaunchIdent
	Role      string // lead, worker, reviewer
	CLI       string // base name of argv[0]: codex, claude, pi, or another wrapper
	Model     string // secret-safe model label
	ArgvKey   string // stable secret-safe key of the raw argv (modelKey)
	Input     string // the full prompt handed to the CLI
	RawStdout string
	RawStderr string
	FinalText string // what the member actually received after parsing
	UsedTools bool   // the session answered through tools only (FinalText may still carry text)
	Outcome   string // ok, failover, timeout, watchdog, error, cancelled
	Cause     string // redacted, bounded diagnostic; empty on success
	StartedAt time.Time
	EndedAt   time.Time
	Roots     []string // native-session subpaths this CLI keeps in its private dir
	SpoolErr  string   // bounded redacted cause when native spooling failed
}

// Launch outcomes.
const (
	LaunchOK        = "ok"
	LaunchFailover  = "failover"
	LaunchTimeout   = "timeout"
	LaunchWatchdog  = "watchdog"
	LaunchError     = "error"
	LaunchCancelled = "cancelled"
)

// LaunchJournal receives the launch records. SpoolBegin runs before the
// CLI process starts, so a crash mid-run still leaves an attributable,
// salvageable claim instead of a silent hole. SpoolNative runs after the
// CLI process has ended and before the private CLI state directory is
// removed; it persists the allowlisted native session files, the
// normalized evidence and the explicit gaps (disabled-by-flag flag,
// expected-missing, unsupported CLI). Record closes the launch with its
// full metadata.
type LaunchJournal interface {
	SpoolBegin(id LaunchIdent) error
	SpoolNative(id LaunchIdent, argv []string, stateDir string, rawStdout []byte) error
	Record(rec LaunchRecord)
}

// CLIJournalRoots returns the native-session subpaths a known CLI keeps
// inside its private CLI state directory. An unknown CLI reports no roots
// rather than a guess.
func CLIJournalRoots(argv []string) []string {
	if len(argv) == 0 {
		return nil
	}
	switch filepath.Base(argv[0]) {
	case "codex":
		return []string{"sessions", "history.jsonl"}
	case "claude":
		return []string{"projects"}
	case "pi":
		return []string{"sessions"}
	}
	return nil
}

// sessionlessFlag reports the argv flag that disables a known CLI's
// native session persistence, so an existing no-session configuration
// stays compatible while its gap stays observable. The recognized set is
// the native adapters' superset: codex --ephemeral, claude
// --no-session-persistence and pi --no-session. An empty result means
// persistence is not disabled by a known flag.
func sessionlessFlag(argv []string) string {
	return nativeSessionlessFlag(argv)
}

// launchSpan accumulates one launch between start and finish. It exists
// even without a journal so the hot path stays nil-safe and cheap: the
// raw capture buffers are allocated only when a journal is attached.
type launchSpan struct {
	ident    LaunchIdent
	role     string
	cli      string
	model    string
	argvKey  string
	argv     []string
	input    string
	start    time.Time
	roots    []string
	spoolErr string
	capture  *launchCapture
}

// finish seals the span and hands it to the journal. Safe on a nil span.
func (t *team) finishLaunch(span *launchSpan, outcome, cause, finalText string, usedTools bool) {
	if span == nil || t.launch == nil {
		return
	}
	span.capture.seal()
	rec := LaunchRecord{
		Ident:     span.ident,
		Role:      span.role,
		CLI:       span.cli,
		Model:     span.model,
		ArgvKey:   span.argvKey,
		Input:     span.input,
		RawStdout: span.capture.out.String(),
		RawStderr: span.capture.err.String(),
		FinalText: finalText,
		UsedTools: usedTools,
		Outcome:   outcome,
		Cause:     cause,
		StartedAt: span.start,
		EndedAt:   time.Now(),
		Roots:     span.roots,
		SpoolErr:  span.spoolErr,
	}
	t.launch.Record(rec)
}

// startLaunch opens a span for one actual CLI launch. The per-member
// launch sequence is the member's own counter under the team mutex, so
// concurrent member sessions never share a launch identity. When the
// argv disables native persistence by a known flag, one bounded note per
// member makes the gap observable without spamming the run log.
func (t *team) startLaunch(m *member, argv []string, attempt int, input string) *launchSpan {
	t.mu.Lock()
	m.launchSeq++
	span := &launchSpan{
		ident: LaunchIdent{
			Session: t.session,
			Member:  m.id,
			Deleg:   m.deleg,
			Launch:  m.launchSeq,
			Attempt: attempt,
		},
		role:    m.role,
		start:   time.Now(),
		input:   input,
		argvKey: modelKey(argv),
		argv:    append([]string(nil), argv...),
	}
	span.cli, span.model = "unknown", "unknown"
	if len(argv) > 0 {
		span.cli = filepath.Base(argv[0])
	}
	span.model = modelLabel(argv)
	flag := sessionlessFlag(argv)
	if t.launch != nil {
		span.capture = newLaunchCapture()
		// Attributable before exec: a crash after this point leaves an
		// open spool the journal can salvage, never a silent hole.
		if err := t.launch.SpoolBegin(span.ident); err != nil {
			span.spoolErr = protocol.DiagnosticTail(oneLine(err.Error()))
		}
	}
	t.mu.Unlock()
	if flag != "" {
		// Native persistence is disabled by a known flag: one bounded
		// note per member keeps the gap observable. The raw stream
		// capture and the metadata record continue.
		if !m.sessionNoteDone {
			m.sessionNoteDone = true
			_ = t.logf(context.Background(), m.id, m.role, "note", "",
				"model "+span.model+" runs without persisted native sessions ("+flag+"); the launch journal will keep metadata and raw streams only")
		}
		return span
	}
	span.roots = CLIJournalRoots(argv)
	return span
}

// spanCapture exposes the span's raw-stream capture to the exec plumbing.
func spanCapture(span *launchSpan) *launchCapture {
	if span == nil {
		return nil
	}
	return span.capture
}

// harvestLaunch spools the CLI's native session files out of the private
// state directory. It runs at session return, registered after the
// RemoveAll defer so it always executes before the directory is gone.
// Failures are bounded notes, never inference failures.
func (t *team) harvestLaunch(span *launchSpan, stateDir string) {
	if span == nil || t.launch == nil || stateDir == "" {
		return
	}
	var rawStdout []byte
	if span.capture != nil {
		rawStdout = span.capture.out.Bytes()
	}
	if err := t.launch.SpoolNative(span.ident, span.argv, stateDir, rawStdout); err != nil {
		span.spoolErr = protocol.DiagnosticTail(oneLine(err.Error()))
		_ = t.logf(context.Background(), span.ident.Member, span.role, "note", "",
			"native session spool failed for launch "+strconv.Itoa(span.ident.Launch)+": "+span.spoolErr)
	}
}

// classifyLaunchOutcome maps a finished session's signals to the record's
// outcome and bounded redacted cause. The watchdog cause wins over the
// context result, the round timeout is named plainly, an external revoke
// is a cancellation, and a failover-classified failure only reads as
// failover while another candidate remains.
func classifyLaunchOutcome(err error, timedOut bool, watchCause string, hasFallback, cancelled bool) (string, string) {
	switch {
	case watchCause != "":
		return LaunchWatchdog, watchCause
	case timedOut:
		return LaunchTimeout, "the member round timed out; the member's whole process group was terminated"
	case cancelled:
		return LaunchCancelled, "the run context ended before the session finished"
	}
	if err != nil {
		cause := protocol.DiagnosticTail(oneLine(err.Error()))
		if mf, ok := modelFailureOf(err); ok && mf.ShouldFailover() && hasFallback {
			return LaunchFailover, cause
		}
		return LaunchError, cause
	}
	return LaunchOK, ""
}

// launchCapture taps the raw stdout and stderr before any parsing or
// bounding. The buffers match the memory profile the plain path already
// has — stdout is kept whole there too — and are sealed (read-only from
// that point) at finish, so a finished launch stops growing.
type launchCapture struct {
	out, err bytes.Buffer
}

func newLaunchCapture() *launchCapture { return &launchCapture{} }

func (c *launchCapture) seal() {}

// tappedLaunchWriter copies every write into the launch capture while the
// primary consumer (stream extractor, bounded tail) sees the same bytes.
type tappedLaunchWriter struct {
	w   io.Writer
	cap io.Writer
}

func (t *tappedLaunchWriter) Write(p []byte) (int, error) {
	t.cap.Write(p)
	return t.w.Write(p)
}
