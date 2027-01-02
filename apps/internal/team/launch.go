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
	// Inst is the run instance that owned the launch. The session marker is
	// deterministic per claim, so a resumption of the same claim would
	// otherwise re-derive a dead run's identities for its own launches; the
	// persisted instance scopes both the spool directory and the event IDs.
	Inst string
}

// LaunchRecord is one completed CLI launch. RawStdout and RawStderr carry
// the unprocessed streams exactly as the CLI wrote them — before the
// Claude stream extractor or any other parsing. Unknown provider facts are
// absent, never zero-filled.
type LaunchRecord struct {
	Ident        LaunchIdent
	Role         string // lead, worker, reviewer
	CLI          string // base name of argv[0]: codex, claude, pi, or another wrapper
	Model        string // secret-safe model label
	ArgvKey      string // stable secret-safe key of the raw argv (modelKey)
	Input        string // the full prompt handed to the CLI
	NativeSource string // the private CLI state dir recorded before exec
	RawStdout    string
	RawStderr    string
	RawStdin     string                // the bytes actually written into the child's stdin pipe (duplex launches)
	FinalText    string                // what the member actually received after parsing
	UsedTools    bool                  // the session answered through tools only (FinalText may still carry text)
	Tools        []protocol.LaunchTool // the managed toolchain facts the shared preparation selected (#1021), secret-safe
	Outcome      string                // ok, failover, timeout, watchdog, error, cancelled
	Cause        string                // redacted, bounded diagnostic; empty on success
	StartedAt    time.Time
	EndedAt      time.Time
	Roots        []string // native-session subpaths this CLI keeps in its private dir
	SpoolErr     string   // bounded redacted cause when native spooling failed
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
	// SpoolNative spools the native capture; the optional switch record
	// is present only when the launch is a fallback attempt (#645).
	SpoolNative(id LaunchIdent, argv []string, stateDir string, rawStdout []byte, sw ...launchSwitch) error
	Record(rec LaunchRecord)
}

// LaunchFragmentJournal is implemented by journals that keep a per-launch
// spool directory on disk. The launch then streams its prompt and raw
// stream fragments into that spool while the CLI runs, so a strong kill
// preserves exactly what was already captured instead of losing every
// byte that lived only in memory.
type LaunchFragmentJournal interface {
	LaunchJournal
	SpoolDir(id LaunchIdent) string
	SpoolFragment(id LaunchIdent, rel string, p []byte) error
}

// LaunchSourceJournal is implemented by journals that can record, before
// exec, where the CLI's native session data lives. A strong kill
// mid-execution then leaves recovery a durable association to the source,
// so the surviving private state directory's allowlisted files can be
// salvaged without re-running the CLI.
type LaunchSourceJournal interface {
	SpoolSource(id LaunchIdent, argv []string, stateDir string) error
}

// LaunchSelectionJournal is implemented by journals that record one actual
// launch's credential-selection facts (#1194). The facts travel before
// exec — like SpoolBegin's open marker, so a crash mid-launch still leaves
// an attributable selection — and the journal binds them to the launch
// identity when it spools the native capture. A journal without this
// capability simply records no selection; capture itself never blocks on
// it.
type LaunchSelectionJournal interface {
	SpoolSelection(id LaunchIdent, sel launchSelection, sw launchSwitch) error
}

// LaunchCredentialJournal is implemented by journals that bind one launch's
// recognized credential durably before exec (#1194). It runs immediately
// before the CLI process starts — after provisioning and every launch
// preparation that can change the credential inputs — against the launch's
// own post-provisioning private CLI state and the effective exec argv, so
// the archived selection names the credential the launch actually ran with,
// whatever the CLI or another writer does to the state during the run. A
// journal without this capability records the credential unknown; capture
// itself never blocks on it.
type LaunchCredentialJournal interface {
	BindLaunchCredential(id LaunchIdent, argv []string, stateDir string) error
}

// CLIJournalRoots returns the native-session subpaths a known CLI keeps
// inside its private CLI state directory. An unknown CLI reports no roots
// rather than a guess. The identification is the shared nativeCLIFor one,
// so Windows entry forms resolve like the bare names.
func CLIJournalRoots(argv []string) []string {
	return nativeJournalRoots(nativeCLIFor(argv))
}

// sessionlessFlag reports the argv flag that disables a known CLI's
// native session persistence. Production argv is sanitized before exec
// (#705 sanitizeSessionlessArgs), so a hit here means a launch path
// bypassed the sanitization; the note marks that gap observable. The
// recognized set is the native adapters' superset: codex --ephemeral,
// claude --no-session-persistence and pi --no-session. An empty result
// means persistence is not disabled by a known flag.
func sessionlessFlag(argv []string) string {
	return nativeSessionlessFlag(argv)
}

// launchRef is the member-scoped association a native tool report carries
// to the actual CLI launch that hosted it. It reuses the launch journal's
// identity fields (per-member launch sequence, attempt, CLI, model label
// and secret-safe argv key) — never the raw argv or any credential.
type launchRef struct {
	Seq     int
	Attempt int
	CLI     string
	Model   string
	ArgvKey string
	Wrapper string
}

// launchSpan accumulates one launch between start and finish. It exists
// even without a journal so the hot path stays nil-safe and cheap: the
// raw capture buffers are allocated only when a journal is attached.
type launchSpan struct {
	ident    LaunchIdent
	mem      *member // the owning member; lets finish clear the snapshot's live model
	role     string
	cli      string
	model    string
	argvKey  string
	argv     []string
	input    string
	tools    []protocol.LaunchTool // the selected managed tool facts of this launch (#1021); empty when none were prepared
	start    time.Time
	roots    []string
	spoolErr string
	stateDir string       // the private CLI state dir, recorded for the durable source association
	sw       launchSwitch // set when this launch is a fallback attempt (#645); zero otherwise
	sel      launchSelection
	capture  *launchCapture
}

// endLaunchObservation clears the tick snapshot's current-model observation
// the moment the CLI process behind the span exits — before archiving, log
// or the launch record run (#832). Whether the post-run archive, model_out
// log or journal seal succeeds or fails, and even if they are skipped
// entirely, the snapshot can no longer name a model the member is not
// running. A span already replaced by a newer launch leaves that launch's
// facts alone. Safe on a nil span.
func (t *team) endLaunchObservation(span *launchSpan) {
	if span == nil || span.mem == nil {
		return
	}
	t.mu.Lock()
	if span.mem.curLaunch == span {
		span.mem.curLaunch = nil
		span.mem.curModel = ""
		span.mem.curProvider = ""
	}
	t.mu.Unlock()
}

// finish seals the span and hands it to the journal. Safe on a nil span.
func (t *team) finishLaunch(span *launchSpan, outcome, cause, finalText string, usedTools bool) {
	// Defensive idempotence: endLaunchObservation already ran at the CLI's
	// actual exit; this only covers paths that seal a span whose launch may
	// still own the observation, and a late seal of an already replaced span
	// leaves a newer launch's facts alone.
	t.endLaunchObservation(span)
	if span == nil || t.launch == nil {
		return
	}
	span.capture.seal()
	rec := LaunchRecord{
		Ident:        span.ident,
		Role:         span.role,
		CLI:          span.cli,
		Model:        span.model,
		ArgvKey:      span.argvKey,
		Input:        span.input,
		NativeSource: span.stateDir,
		RawStdout:    span.capture.out.String(),
		RawStderr:    span.capture.err.String(),
		RawStdin:     span.capture.in.String(),
		FinalText:    finalText,
		UsedTools:    usedTools,
		Tools:        span.tools,
		Outcome:      outcome,
		Cause:        cause,
		StartedAt:    span.start,
		EndedAt:      time.Now(),
		Roots:        span.roots,
		SpoolErr:     span.spoolErr,
	}
	t.launch.Record(rec)
}

// startLaunch opens a span for one actual CLI launch. The per-member
// launch sequence is the member's own counter under the team mutex, so
// concurrent member sessions never share a launch identity. When the
// argv disables native persistence by a known flag, one bounded note per
// member makes the gap observable without spamming the run log. Sanitized
// production argv never hits this — the note is the bypass indicator.
func (t *team) startLaunch(m *member, argv []string, attempt int, input, stateDir string, sw launchSwitch, sel launchSelection) *launchSpan {
	t.mu.Lock()
	// An idle board turn has an isolated member view. Allocate from the
	// same sequence as the member's work, including a concurrent resumption.
	m.launchSeq = t.nextEvidenceSeqLocked("launch", m.id)
	span := &launchSpan{
		ident: LaunchIdent{
			Session: t.session,
			Member:  m.id,
			Deleg:   m.deleg,
			Launch:  m.launchSeq,
			Attempt: attempt,
		},
		mem:     m,
		role:    m.role,
		start:   time.Now(),
		input:   input,
		argvKey: modelKey(argv),
		argv:    append([]string(nil), argv...),
		sw:      sw,
	}
	span.cli, span.model = "unknown", "unknown"
	if len(argv) > 0 {
		span.cli = filepath.Base(argv[0])
	}
	span.model = modelLabel(argv)
	// The snapshot's current-model observation (#832): only the model and
	// provider this launch's own argv explicitly names are provable. A CLI
	// launched without --model/--provider runs on its configured default —
	// real for the launch, but never reported as a named current model.
	m.curProvider, m.curModel = modelPartsOf(argv)
	m.curLaunch = span
	// Keep the latest actual launch facts on the member so later native tool
	// evidence can correlate each call to the CLI launch hosting it.
	wrapper := ""
	if len(argv) > 0 {
		wrapper = filepath.Base(argv[0])
	}
	m.lastLaunch = launchRef{Seq: m.launchSeq, Attempt: attempt, CLI: span.cli, Model: span.model, ArgvKey: span.argvKey, Wrapper: wrapper}
	flag := sessionlessFlag(argv)
	noteGap := false
	if flag != "" && !m.sessionNoteDone {
		m.sessionNoteDone = true
		noteGap = true
	}
	if t.launch != nil {
		if dj, ok := t.launch.(interface{ journalInstance() string }); ok {
			span.ident.Inst = dj.journalInstance()
		}
		span.stateDir = stateDir
		// Attributable before exec: a crash after this point leaves an
		// open spool the journal can salvage, never a silent hole.
		if err := t.launch.SpoolBegin(span.ident); err != nil {
			span.spoolErr = t.spoolFailureCause(err)
		}
		// A journal with a disk spool takes the fragment stream: the
		// prompt and raw streams persist as they arrive, so a strong kill
		// keeps exactly the bytes already captured.
		if fj, ok := t.launch.(LaunchFragmentJournal); ok {
			span.capture = newLaunchCapture(fj, span.ident)
			if input != "" {
				if err := fj.SpoolFragment(span.ident, "bodies/input.txt", []byte(input)); err != nil {
					span.spoolErr = t.spoolFailureCause(err)
				}
			}
		} else {
			span.capture = newLaunchCapture(nil, LaunchIdent{})
		}
		// The durable source association: where the CLI's native session
		// data lives, recorded before exec so recovery can salvage from a
		// surviving private state directory after a strong kill.
		if stateDir != "" {
			if sj, ok := t.launch.(LaunchSourceJournal); ok {
				if err := sj.SpoolSource(span.ident, argv, stateDir); err != nil {
					span.spoolErr = t.spoolFailureCause(err)
				}
			}
		}
		// The configured-selection facts (#1194) bind durably before exec,
		// the same way the open marker and the source association do: a
		// crash mid-launch leaves a selection record joinable to this
		// launch identity, its credential unknown (recognition binds at
		// BindLaunchCredential time, immediately before the CLI starts).
		// A journal without selection capability records no selection;
		// neither path blocks the other.
		span.sel = sel
		if sj, ok := t.launch.(LaunchSelectionJournal); ok {
			if err := sj.SpoolSelection(span.ident, sel, sw); err != nil {
				span.spoolErr = t.spoolFailureCause(err)
			}
		}
		if m.role == "reviewer" {
			t.addReviewLaunchLocked(span.ident)
		}
	}
	t.mu.Unlock()
	if flag != "" {
		// Native persistence is disabled by a known flag: one bounded
		// note per member keeps the gap observable. The raw stream
		// capture and the metadata record continue.
		if noteGap {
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

// bindLaunchCredential recognizes and durably binds the launch's actual
// credential immediately before exec (#1194). A failure is a bounded spool
// gap: the record keeps the unknown credential, never a guess. Safe on a
// nil span.
func (t *team) bindLaunchCredential(span *launchSpan, argv []string, stateDir string) {
	if span == nil || t.launch == nil {
		return
	}
	if cj, ok := t.launch.(LaunchCredentialJournal); ok {
		if err := cj.BindLaunchCredential(span.ident, argv, stateDir); err != nil {
			span.spoolErr = t.spoolFailureCause(err)
		}
	}
}

// harvestLaunch spools the CLI's native session files out of the private
// state directory. It runs at session return, registered after the
// RemoveAll defer so it always executes before the directory is gone.
// Failures are bounded notes, never inference failures.
func (t *team) harvestLaunch(span *launchSpan, stateDir string) bool {
	if span == nil || t.launch == nil || stateDir == "" {
		return true // nothing to preserve: cleanup may proceed
	}
	var rawStdout []byte
	if span.capture != nil {
		rawStdout = span.capture.out.Bytes()
	}
	// The selection facts (#1194) were delivered before exec, when the
	// launch identity was opened; the credential was bound durably by
	// BindLaunchCredential immediately before the CLI started. SpoolNative
	// carries the request evidence over the durable pre-exec record and
	// never re-recognizes: a credential changed during the run stays the
	// one bound at launch. A journal without selection capability records
	// no selection; neither path blocks the other.
	if err := t.launch.SpoolNative(span.ident, span.argv, stateDir, rawStdout, span.sw); err != nil {
		span.spoolErr = t.spoolFailureCause(err)
		_ = t.logf(context.Background(), span.ident.Member, span.role, "note", "",
			"native session spool failed for launch "+strconv.Itoa(span.ident.Launch)+": "+span.spoolErr+
				"; the private CLI state directory is kept so its native session files stay recoverable")
		// Fail-closed for cleanup: the unarchived data may still be
		// recoverable, and removal would destroy it, so the directory is
		// kept (the sweep guard on the unarchived spool bounds its life).
		return false
	}
	return true
}

// spoolFailureCause bounds one spool failure into a one-line cause at the
// archive boundary: the claim rules (the claim path and key with their
// realpath, the credential environment values, each JSON-escaped) and the
// credential-shaped patterns apply before the tail bound, so a diagnostic
// quoting the claim's journal spool path or key never travels — neither
// into a note nor into the record's SpoolErr gap.
func (t *team) spoolFailureCause(err error) string {
	return protocol.DiagnosticTail(oneLine(t.failureCauseText(err.Error())))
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
// has — stdout is kept whole there too — and every write also streams
// into the launch's disk spool when the journal provides one, so a
// strong kill preserves exactly the bytes already captured. seal makes
// the capture read-only from that point: a finished launch stops
// growing, on memory and on disk.
type launchCapture struct {
	out, err, in bytes.Buffer
	fragments    LaunchFragmentJournal
	ident        LaunchIdent
	sealed       bool
}

func newLaunchCapture(fragments LaunchFragmentJournal, id LaunchIdent) *launchCapture {
	return &launchCapture{fragments: fragments, ident: id}
}

// stdoutTap returns the capture's stdout side as an io.Writer for the
// exec plumbing (no primary consumer, plain path).
func (c *launchCapture) stdoutTap() io.Writer {
	return &tappedLaunchWriter{w: io.Discard, cap: c, stream: "stdout"}
}

func (c *launchCapture) seal() { c.sealed = true }

// write stores one fragment in memory and appends it to the spool file
// of the named stream. A spool failure is silent here — the memory copy
// is what the record keeps, and the fragment gap is bounded elsewhere —
// never an inference failure.
func (c *launchCapture) write(stream string, p []byte) {
	if c.sealed {
		return
	}
	buf := &c.out
	switch stream {
	case "stderr":
		buf = &c.err
	case "stdin":
		buf = &c.in
	}
	buf.Write(p)
	if c.fragments != nil {
		_ = c.fragments.SpoolFragment(c.ident, "bodies/"+stream+".raw", p)
	}
}

// tappedLaunchWriter copies every write into the launch capture while the
// primary consumer (stream extractor, bounded tail) sees the same bytes.
type tappedLaunchWriter struct {
	w      io.Writer
	cap    *launchCapture
	stream string
}

func (t *tappedLaunchWriter) Write(p []byte) (int, error) {
	t.cap.write(t.stream, p)
	return t.w.Write(p)
}

func (t *tappedLaunchWriter) failureEvidence() (claudeFailureEvidence, bool) {
	return claudeFailureFromWriter(t.w)
}
