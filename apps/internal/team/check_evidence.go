package team

// Project-check evidence (#642). One configured project check is one
// attributable evidence record of the shared EvidenceJournal contract: the
// spool opens before the check runs, stdout and stderr stream into it while
// the command is live, and the final record carries the complete streams,
// the observed exit status (or signal), the measured duration and a
// structured report. Existing check return values, error wording and gates
// stay unchanged: capture is fail-open, a failed capture is a named gap, and
// an interrupted check is never re-run to fill a missing record. The check
// subprocess runs without credential environment variables (check_redact.go),
// and the archived stream is redacted incrementally before spooling.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// checkEvidenceRun carries the check's own context for the record: which
// configured check it was, the real phase that triggered it and the
// baseline the caller pinned. Unknown facts stay absent.
type checkEvidenceRun struct {
	Index    int
	Phase    string
	Baseline string
	Config   protocol.CheckEvidenceConfig
	Tests    *protocol.CheckTestEvidence
	StageEnv []string
	StageDir string
	Env      []string

	// Requirement is the shared execution-preparation requirement derived for
	// this entry from the current copy's hard checkenv facts (issue #1021);
	// nil keeps the built-in default releases. RequirementErr is the typed
	// provably-unsatisfiable-facts refusal from the same derivation: the
	// record then closes as a pre-start failure naming the conflict, never a
	// real command exit.
	Requirement    execprep.Requirement
	RequirementErr error

	// Families are the managed families this entry provably invokes through
	// a wrapper (the shared checkenv trace, issue #1021); they travel to
	// the preparation as ExtraFamilies and never rewrite the argv.
	Families []toolenv.Tool

	// Services is the project's declared task service set (issue #1221);
	// only a formal container check consumes it, passed opaquely to the
	// trusted backend. A legacy check never widens with it.
	Services map[string]protocol.Service

	// The human-facing event uses the same pre-exec commit as the report.
	ObservedCommit *string
}

// checkReport is the bodies/report.json body of one project check. The
// initial report is written before exec with status "running" so a strong
// crash still leaves the command, workdir and pre-exec version attributable;
// the final report replaces it with the observed result. ExitCode and
// Signal are mutually exclusive: a process that did not start has neither
// and records Started=false plus an explicit gap.
type checkReport struct {
	Version      int      `json:"version"`
	Status       string   `json:"status"` // "running" | "complete"
	Outcome      string   `json:"outcome,omitempty"`
	Phase        string   `json:"phase,omitempty"`
	CheckIndex   int      `json:"check_index"`
	Session      string   `json:"session,omitempty"`
	Seq          int      `json:"seq,omitempty"`
	Member       string   `json:"member,omitempty"`
	Role         string   `json:"role,omitempty"`
	Delegation   int      `json:"delegation,omitempty"`
	Baseline     string   `json:"baseline,omitempty"`
	HostOS       string   `json:"host_os,omitempty"`   // runtime.GOOS of the launcher process that actually spawned the command (#824)
	HostArch     string   `json:"host_arch,omitempty"` // runtime.GOARCH of the launcher process that actually spawned the command (#824)
	Command      string   `json:"command,omitempty"`
	Argv         []string `json:"argv,omitempty"`
	Workdir      string   `json:"workdir,omitempty"`
	Commit       string   `json:"commit,omitempty"`
	Dirty        *bool    `json:"dirty,omitempty"`
	Started      *bool    `json:"started,omitempty"`
	StartedAt    string   `json:"started_at,omitempty"`
	EndedAt      string   `json:"ended_at,omitempty"`
	DurationMS   *int64   `json:"duration_ms,omitempty"`
	TimeoutMS    *int64   `json:"timeout_ms,omitempty"`
	ExitCode     *int     `json:"exit_code,omitempty"`
	Signal       string   `json:"signal,omitempty"`
	SignalNumber *int     `json:"signal_number,omitempty"`
	Cause        string   `json:"cause,omitempty"`
	StdoutBytes  int64    `json:"stdout_bytes"`
	StderrBytes  int64    `json:"stderr_bytes"`
	Gaps         []string `json:"gaps,omitempty"`

	// Tools records the actual toolchain facts this run selected per managed
	// family (issue #1021): the target version, whether the host binary or a
	// provisioned managed release served it, and the absolute entry binary
	// that actually launched. Empty when the command names no managed family.
	Tools []checkToolFact `json:"tools,omitempty"`
	// Preflight records the locked-dependency restore this run executed
	// before the check itself (issue #1021), when the shared planner named
	// one for this entry. Absent when no preflight ran.
	Preflight *checkPreflight `json:"preflight,omitempty"`

	TestEvidence *protocol.CheckTestEvidence `json:"test_evidence,omitempty"`
}

// checkToolFact is one selected toolchain fact of a check run (issue #1021).
// Source is "host" (compatible host binary reused) or "managed" (provisioned
// release); Entry is the exact absolute binary the command launched, so the
// evidence names the file that actually executed, not the PATH guess.
type checkToolFact struct {
	Tool    string `json:"tool"`
	Version string `json:"version"`
	Source  string `json:"source"`
	Entry   string `json:"entry"`
	// Actual is the probed actual version of the selected binary; NPM the
	// actual version of the selected Node distribution's own companion npm.
	// The chosen target stays in Version — evidence never reports the
	// target as the actual.
	Actual string `json:"actual,omitempty"`
	NPM    string `json:"npm,omitempty"`
}

// Check outcome words recorded in the evidence summary and report.
const (
	CheckPassed         = "passed"
	CheckFailed         = "failed"
	CheckTimeout        = "timeout"
	CheckCancelled      = "cancelled"
	CheckStartFailed    = "start_failed"
	CheckEvidenceFailed = "evidence_failed"
)

// checkGapRecorder collects explicit capture gaps; repeated fragment errors
// collapse to one named gap so a failing disk cannot grow the metadata
// without bound.
type checkGapRecorder struct {
	mu   sync.Mutex
	seen map[string]bool
	list []string
}

func (g *checkGapRecorder) add(text string) {
	if text == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.seen == nil {
		g.seen = map[string]bool{}
	}
	if g.seen[text] {
		return
	}
	g.seen[text] = true
	g.list = append(g.list, text)
}

func (g *checkGapRecorder) snapshot() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := append([]string(nil), g.list...)
	sort.Strings(out)
	return out
}

// checkStreamWriter taps one raw stream: every byte the child writes is
// observed for the byte count, and — when archiving — passed through the
// streaming credential redactor before it is batched into the live spool.
// It never changes the child's write result. Redaction stays streaming
// across arbitrary Write boundaries; only the spool hand-off is batched, so
// a per-byte redactor emission never becomes one file open/append per byte.
type checkStreamWriter struct {
	journal  EvidenceJournal
	ident    EvidenceIdent
	rel      string
	gaps     *checkGapRecorder
	diag     func(string) string
	bytes    atomic.Int64
	redactor *checkRedactor

	mu         sync.Mutex
	pending    []byte
	flushTimer *time.Timer
}

const (
	// checkFragmentBytes bounds one live spool fragment; a large stream is
	// handed off in whole chunks instead of per redactor emission.
	checkFragmentBytes = 64 * 1024
	// checkFragmentDelay bounds how long a small live output waits before it
	// becomes recoverable in the spool while the command is still running.
	checkFragmentDelay = 50 * time.Millisecond
)

func (w *checkStreamWriter) Write(p []byte) (int, error) {
	w.bytes.Add(int64(len(p)))
	if w.journal == nil {
		return len(p), nil
	}
	// The streaming redactor and the batched emit share one mutex so a copy
	// goroutine that finishes a slow spool write after Wait returned never
	// interleaves with the final flush on the same redactor state.
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.redactor != nil {
		w.redactor.Write(p)
	} else {
		w.emitLocked(p)
	}
	return len(p), nil
}

func (w *checkStreamWriter) emitLocked(p []byte) {
	if len(p) == 0 || w.journal == nil {
		return
	}
	w.pending = append(w.pending, p...)
	if len(w.pending) >= checkFragmentBytes {
		w.flushPendingLocked()
		return
	}
	if w.flushTimer == nil {
		w.flushTimer = time.AfterFunc(checkFragmentDelay, w.flushPending)
	}
}

// flushPending is the bounded-delay live flush: small output becomes
// recoverable while the command is still running without opening the spool
// file for every Write or redactor emission.
func (w *checkStreamWriter) flushPending() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushTimer = nil
	w.flushPendingLocked()
}

func (w *checkStreamWriter) flushPendingLocked() {
	if w.flushTimer != nil {
		w.flushTimer.Stop()
		w.flushTimer = nil
	}
	if len(w.pending) == 0 {
		return
	}
	p := w.pending
	w.pending = nil
	if err := w.journal.EvidenceFragment(w.ident, w.rel, p); err != nil {
		w.gaps.add("capture " + w.rel + ": " + w.diag(err.Error()))
	}
}

func (w *checkStreamWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.redactor != nil {
		w.redactor.Flush()
	}
	w.flushPendingLocked()
}

// redactCheckText removes the claim-scoped directory path, claim key and
// credential shapes from report metadata and bounded diagnostics. The raw
// archive stream uses the same rules through the streaming redactor.
func (t *team) redactCheckText(s string) string {
	s = string(checkRedactedBytes(t, []byte(s)))
	return redactSecrets(s)
}

func (t *team) checkDiagnostic(text string) string {
	return protocol.Diagnostic(t.redactCheckText(text))
}

func (t *team) checkCause(text string) string {
	// Flatten without oneLine's head bound: the root cause sits at the END
	// of a long failure log, so DiagnosticTail must see the real tail.
	flat := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, t.redactCheckText(text))
	return protocol.DiagnosticTail(flat)
}

// checkCauseWithTag keeps the bounded root-cause tail and appends the
// observed exit fact, so a verbose stderr never hides whether the check
// exited nonzero or was signalled.
func (t *team) checkCauseWithTag(text, tag string) string {
	cause := t.checkCause(text)
	if tag == "" {
		return cause
	}
	if r := []rune(cause); len(r) > 360 {
		cause = "…" + string(r[len(r)-360:])
	}
	if cause == "" {
		return tag
	}
	return cause + " [" + tag + "]"
}

func (t *team) checkWorkdirLabel(wt string) string {
	if t != nil && t.dir != "" {
		if rel, err := filepath.Rel(t.dir, wt); err == nil && filepath.IsLocal(rel) {
			return filepath.ToSlash(filepath.Join("[claim]", rel))
		}
	}
	return wt
}

// checkVersionSnapshot records the worktree's commit and dirty state before
// the check starts. A read failure names a gap instead of guessing a clean
// tree or fabricating a commit. The porcelain listing (untracked files
// included) is returned for producers that keep the changed files readable;
// the check report itself carries only the derived dirty flag.
func (t *team) checkVersionSnapshot(ctx context.Context, wt string) (commit string, dirty *bool, status string, gaps []string) {
	return t.checkVersionSnapshotWith(isolatedCommand(sandboxCommand), ctx, wt)
}

func (t *team) checkVersionSnapshotWith(build isolatedCommand, ctx context.Context, wt string) (commit string, dirty *bool, status string, gaps []string) {
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if out, err := build.privateGit(sctx, wt, "", "rev-parse", "HEAD"); err != nil {
		gaps = append(gaps, "pre-exec commit unavailable: "+t.checkDiagnostic(err.Error()))
	} else {
		commit = strings.TrimSpace(out)
	}
	if out, err := build.privateGit(sctx, wt, "", "status", "--porcelain"); err != nil {
		gaps = append(gaps, "pre-exec dirty state unavailable: "+t.checkDiagnostic(err.Error()))
	} else {
		status = strings.TrimRight(out, "\n")
		d := strings.TrimSpace(out) != ""
		dirty = &d
	}
	return commit, dirty, status, gaps
}

// checkProcessExit extracts the observed exit code or termination signal
// from a finished process state. It returns the signal name and number only
// when the process was signalled; never zero-fills an absent exit status.
func checkProcessExit(state *os.ProcessState) (exitCode *int, signal string, signalNumber *int) {
	if state == nil {
		return nil, "", nil
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok {
		if ws.Exited() {
			code := ws.ExitStatus()
			return &code, "", nil
		}
		if ws.Signaled() {
			sig := ws.Signal()
			num := int(sig)
			return nil, sig.String(), &num
		}
	}
	if code := state.ExitCode(); code >= 0 {
		return &code, "", nil
	}
	return nil, "", nil
}

// checkInterruption classifies a context stop into the check's timeout and
// cancellation outcomes; nil means the context did not interrupt the check.
func checkInterruption(ctx context.Context) (outcome, cause, gap string) {
	err := ctx.Err()
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return CheckTimeout,
			"timeout: context deadline exceeded; the check's whole process group was terminated",
			"the check did not finish (timeout); captured stdout and stderr are everything available before termination"
	case err != nil:
		return CheckCancelled,
			"cancelled: " + err.Error() + "; the check was terminated before it finished",
			"the check did not finish (cancelled); captured stdout and stderr are everything available before termination"
	}
	return "", "", ""
}

// checkDrainReason names an interrupted post-exit output drain without
// conflating it with the process's own exit status: the underlying
// WaitDelay reason stays readable and the observed exit code or signal is
// named beside it.
const checkDrainReason = "output drain interrupted after process exit"

func (t *team) checkDrainGap(err error) string {
	return checkDrainReason + ": " + t.checkDiagnostic(err.Error())
}

func checkDrainTag(exitCode *int, signalName string) string {
	tag := checkDrainReason
	if exitCode != nil {
		tag += fmt.Sprintf(", exit %d", *exitCode)
	}
	if signalName != "" {
		tag += ", signal " + signalName
	}
	return tag
}

// checkDrainCauseSource puts the stderr tail first and the drain reason last,
// so a long stderr tail cannot push the real interruption cause out of the
// bounded diagnostic tail.
func checkDrainCauseSource(tail []byte, err error) string {
	var b strings.Builder
	if len(tail) > 0 {
		b.Write(tail)
		b.WriteByte('\n')
	}
	b.WriteString(checkDrainReason)
	b.WriteString(": ")
	b.WriteString(err.Error())
	return b.String()
}

// nextCheckEvidenceSeq allocates the check producer's own 1-based sequence
// from the team's shared per-kind per-member evidence ledger, so repeated
// configured checks keep one sequence each and pair one-to-one with their
// records.
func (t *team) nextCheckEvidenceSeq(member string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.evdSeq == nil {
		t.evdSeq = map[string]int{}
	}
	key := EvidenceCheck + "\x00" + member
	t.evdSeq[key]++
	return t.evdSeq[key]
}

// runCheckEvidence executes one configured project check with the same
// sandbox, environment, process-group and error contract as runIsolated /
// runCheck, adding the shared evidence record. It returns exactly what
// runCheck returned: the complete stdout string and the command failure
// wording; capture never changes the returned result or gate. journal and
// ident are supplied explicitly by the integration entry; a nil journal or
// an invalid identity disables capture fail-open.
//
// Wiring contract for exec.go's checks loop:
//   - allocate one per-run check sequence for this invocation and build the
//     full EvidenceIdent{Kind: EvidenceCheck, Session: t.session, Member: ...,
//     Role: ..., Deleg: ..., Seq: seq, Inst: journalInstance} from the real
//     initiator when bound, else Member "@checks" plus the real phase/base;
//   - call this function in place of t.runCheck(cctx, argv, wt), keeping the
//     caller's existing timeout handling, check event text, redaction,
//     failure return and checksDesc unchanged.
func (t *team) runCheckEvidence(ctx context.Context, argv []string, wt string, journal EvidenceJournal, ident EvidenceIdent, meta checkEvidenceRun) (string, error) {
	return t.runCheckEvidenceWith(isolatedCommand(sandboxCommand), ctx, argv, wt, journal, ident, meta)
}

func (t *team) runCheckEvidenceWith(build isolatedCommand, ctx context.Context, argv []string, wt string, journal EvidenceJournal, ident EvidenceIdent, meta checkEvidenceRun) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	startedAt := time.Now()
	hostOS, hostArch := localLaunchPlatform()
	gaps := &checkGapRecorder{}
	useJournal := journal != nil && validEvidenceIdent(ident)
	// Archive availability is a known fact here, so it lands in the gaps
	// instead of being read later as an implied success: an absent journal
	// and an unusable identity are named differently.
	if journal == nil {
		gaps.add("evidence journal unavailable: archive capture disabled")
	} else if !validEvidenceIdent(ident) {
		gaps.add("invalid evidence identity: archive capture disabled")
	}
	var captureJournal EvidenceJournal
	if useJournal {
		captureJournal = journal
		// Open the attributable spool before anything is captured or started.
		_ = journal.EvidenceBegin(ident)
	}
	stdoutTap := &checkStreamWriter{journal: captureJournal, ident: ident, rel: "bodies/stdout.raw", gaps: gaps, diag: t.checkDiagnostic}
	stderrTap := &checkStreamWriter{journal: captureJournal, ident: ident, rel: "bodies/stderr.raw", gaps: gaps, diag: t.checkDiagnostic}
	if useJournal {
		stdoutTap.redactor = newCheckRedactor(t, stdoutTap.emitLocked)
		stderrTap.redactor = newCheckRedactor(t, stderrTap.emitLocked)
	}
	var stdout bytes.Buffer

	serviceArgv, isService := serviceCheckEntry(argv)
	var commit string
	var dirty *bool
	if isService || useJournal || meta.Tests != nil || meta.ObservedCommit != nil {
		var versionGaps []string
		commit, dirty, _, versionGaps = t.checkVersionSnapshotWith(build, ctx, wt)
		if meta.ObservedCommit != nil {
			*meta.ObservedCommit = commit
		}
		for _, g := range versionGaps {
			gaps.add(g)
		}
	}
	report := checkReport{
		Version:    1,
		Status:     "running",
		Phase:      oneLine(t.redactCheckText(meta.Phase)),
		CheckIndex: meta.Index,
		Session:    ident.Session,
		Seq:        ident.Seq,
		Member:     ident.Member,
		Role:       ident.Role,
		Delegation: ident.Deleg,
		Baseline:   oneLine(t.redactCheckText(meta.Baseline)),
		HostOS:     hostOS,
		HostArch:   hostArch,
		Command:    oneLine(t.redactCheckText(strings.Join(argv, " "))),
		Workdir:    t.checkWorkdirLabel(wt),
		Commit:     commit,
		Dirty:      dirty,
		StartedAt:  startedAt.UTC().Format(time.RFC3339Nano),
		Gaps:       gaps.snapshot(),
	}
	if len(argv) > 0 {
		report.Argv = make([]string, len(argv))
		for i, a := range argv {
			report.Argv[i] = t.redactCheckText(a)
		}
	}
	if deadline, ok := ctx.Deadline(); ok {
		ms := deadline.Sub(startedAt).Milliseconds()
		report.TimeoutMS = &ms
	}
	if useJournal {
		if b, err := json.Marshal(report); err == nil {
			if err := journal.EvidenceFragment(ident, "bodies/report.json", b); err != nil {
				gaps.add("capture bodies/report.json: " + t.checkDiagnostic(err.Error()))
			}
		} else {
			gaps.add("encode initial report: " + protocol.Diagnostic(err.Error()))
		}
	}

	var testRun *checkTestRun
	finishCheck := func(outcome, cause string, started *bool, exitCode *int, signal string, signalNumber *int) {
		if meta.Tests != nil {
			t.redactCheckTestEvidence(meta.Tests)
			report.TestEvidence = meta.Tests
		}
		endedAt := time.Now()
		report.Status = "complete"
		report.Outcome = outcome
		report.Started = started
		report.EndedAt = endedAt.UTC().Format(time.RFC3339Nano)
		duration := endedAt.Sub(startedAt).Milliseconds()
		report.DurationMS = &duration
		report.ExitCode = exitCode
		report.Signal = signal
		report.SignalNumber = signalNumber
		report.Cause = cause
		report.StdoutBytes = stdoutTap.bytes.Load()
		report.StderrBytes = stderrTap.bytes.Load()
		// Flush any held trailing redaction candidate and pending batched
		// bytes before the record closes, so the live spool and the final
		// body contain every byte and any flush failure is a named gap.
		stdoutTap.flush()
		stderrTap.flush()
		report.Gaps = gaps.snapshot()
		if !useJournal {
			// The execution fact is recorded from the finalized report itself;
			// no archive exists to write, and the journal-unavailable gap added
			// above is already in the report, so the observation never reads as
			// an implied archive success.
			t.recordExecObservation(observationFromReport(&report))
			return
		}
		bodies := map[string]string{}
		if testRun != nil {
			bodies = testRun.bodies
		}
		if len(stdout.Bytes()) > 0 {
			// stdout is already kept whole for the existing return contract:
			// writing the redacted complete stream once at the end guarantees
			// the final original is complete even if a live fragment failed
			// transiently. The raw bytes returned to the caller are untouched.
			bodies["bodies/stdout.raw"] = string(checkRedactedBytes(t, stdout.Bytes()))
		}
		if b, err := json.Marshal(report); err == nil {
			bodies["bodies/report.json"] = string(b)
		} else {
			gaps.add("encode report: " + protocol.Diagnostic(err.Error()))
			report.Gaps = gaps.snapshot()
		}
		journalGaps := gaps.snapshot()
		if meta.Tests != nil {
			const shown = 8
			journalGaps = append(journalGaps, meta.Tests.Gaps[:min(shown, len(meta.Tests.Gaps))]...)
			if extra := len(meta.Tests.Gaps) - shown; extra > 0 {
				journalGaps = append(journalGaps, fmt.Sprintf("%d more test evidence gaps in bodies/report.json", extra))
			}
		}
		journal.EvidenceRecord(EvidenceRecord{
			Ident:     ident,
			Outcome:   outcome,
			Cause:     cause,
			StartedAt: startedAt,
			EndedAt:   endedAt,
			Bodies:    bodies,
			Gaps:      journalGaps,
		})
		// Recorded after the archive writes so the observation carries every
		// post-report gap the archive pass named. EvidenceRecord reports no
		// error, so the named gaps stay the only archive signal and no
		// archive success is inferred.
		t.recordExecObservation(observationFromReport(&report))
	}
	if isService {
		result := t.executeServiceCheck(build, ctx, serviceArgv, wt, commit, meta,
			io.MultiWriter(&stdout, stdoutTap), stderrTap, gaps)
		cause := ""
		if result.err != nil {
			cause = t.checkDiagnostic(result.err.Error())
			result.err = errors.New(cause)
		}
		finishCheck(result.outcome, cause, result.started, result.exitCode, "", nil)
		return stdout.String(), result.err
	}
	finish := func(outcome, cause string, started bool, exitCode *int, signal string, signalNumber *int) {
		finishCheck(outcome, cause, &started, exitCode, signal, signalNumber)
	}
	startFailure := func(err error) {
		outcome, ctxCause, _ := checkInterruption(ctx)
		if outcome == "" {
			outcome = CheckStartFailed
			ctxCause = t.checkCause("start failed: " + err.Error())
		}
		gaps.add("no exit status: the process did not start")
		if meta.Tests != nil {
			meta.Tests.Gaps = append(meta.Tests.Gaps, "check did not start: "+t.checkDiagnostic(err.Error()))
		}
		finish(outcome, ctxCause, false, nil, "", nil)
	}

	stageEnv := meta.StageEnv
	stageDir := meta.StageDir
	if meta.Tests != nil {
		var err error
		testRun, err = t.startCheckTestRun(build, ctx, wt, journal, ident, meta, commit, dirty)
		if testRun != nil {
			defer testRun.close()
		}
		if err != nil {
			cause := t.checkDiagnostic(err.Error())
			meta.Tests.Gaps = append(meta.Tests.Gaps, cause)
			gaps.add("no exit status: test evidence preparation failed before starting the check")
			finish(CheckEvidenceFailed, cause, false, nil, "", nil)
			return "", errors.New(cause)
		}
		stageEnv = testRun.env
		if testRun.resultsRoot != nil {
			stageDir = testRun.resultsRoot.Name()
		}
	}

	if meta.Tests != nil {
		// The main check reads the planner's trusted plan file from the
		// sibling plan directory while its own writable stage is the results
		// directory; grant the plan directory read-only explicitly.
		for _, kv := range stageEnv {
			if k, v, ok := strings.Cut(kv, "="); ok && k == "CV_CHECK_PLAN_PATH" && filepath.IsAbs(v) {
				ctx = withSandboxReadOnly(ctx, filepath.Dir(v))
			}
		}
	}
	env := slices.Clone(meta.Env)
	if env == nil {
		var err error
		env, err = t.memberEnv(&member{id: "@checks"})
		if err != nil {
			startFailure(err)
			return "", err
		}
	}
	tmp := taskEnvValue(env, "TMPDIR")
	// Typed provably-unsatisfiable requirement (#1021): the entry's hard
	// facts cannot be met by any toolchain, so nothing may start and no
	// default release silently substitutes for them. This is a pre-start
	// gap in the record, never a real command exit.
	if meta.RequirementErr != nil {
		err := fmt.Errorf("toolchain requirement: %s", t.checkDiagnostic(meta.RequirementErr.Error()))
		startFailure(err)
		return "", err
	}
	// Explicit Go/Node toolchain entry (#1019, #1021): resolve only when the
	// command names a managed family; every other command runs untouched.
	// The requirement derived from the current copy's checkenv facts for this
	// exact entry pins the selected version; the result's selections carry
	// the actual tool facts into the record. The stage dir is part of the
	// final writable set, so the release guard sees it too; the launch argv
	// pins the resolved entry binary.
	var stageWritable []string
	if stageDir != "" {
		stageWritable = []string{stageDir}
	}
	ctx, env, err := t.prepareToolchainEnv(ctx, wt, tmp, env, stageWritable)
	if err != nil {
		startFailure(err)
		return "", err
	}
	toolResult, terr := t.prepareToolchain(ctx, argv, wt, tmp, env, stageWritable, meta.Families, meta.Requirement)
	if terr != nil {
		startFailure(terr)
		return "", terr
	}
	defer toolResult.Close()
	launchArgv, toolEnv := toolResult.Launch, toolResult.Additions
	for _, sel := range toolResult.Selections {
		report.Tools = append(report.Tools, checkToolFact{Tool: string(sel.Tool), Version: sel.Version, Source: sel.Source, Entry: sel.Entry, Actual: sel.ActualVersion, NPM: sel.NPMVersion})
	}
	// The additions override ambient keys (PATH, HOME, config, TMPDIR): the
	// base environment and memberEnv may already carry them, and the command
	// must see exactly one value. The writable set stays the member/task
	// additions' — the ambient base never narrows or widens it.
	env = append(overrideEnv(env, toolEnv), toolEnv...)
	writable := writableDirs(env)
	if stageDir != "" {
		writable = append(writable, stageDir)
	}
	// Locked-dependency preflight (#1021): when the shared planner names an
	// authorized locked restore for this dependent entry, it runs first under
	// the same check identity, worktree and sandbox boundary, and its real
	// outcome — command, exit status, tool facts — is recorded in this run's
	// evidence. A failed preflight fails the check before it starts; the
	// install's own exit failure is never reported as an environment success.
	// The selected tools' validated release directories / exact host entry
	// files travel as explicit read grants to the boundary (#1021), for the
	// preflight and the check alike; nothing writable is added.
	checkCtx := withToolReadGrants(ctx, toolResult.Selections)
	if err := t.runLockedInstallPreflight(build, checkCtx, checkenvEntry(meta.Index, argv), wt, tmp, env, stageWritable, writable, stageEnv, meta.Requirement, &report); err != nil {
		if meta.Tests != nil {
			meta.Tests.Gaps = append(meta.Tests.Gaps, "check did not start: "+t.checkDiagnostic(err.Error()))
		}
		gaps.add("no exit status: the check did not start: " + t.checkDiagnostic(err.Error()))
		finish(CheckFailed, t.checkDiagnostic("locked dependency preflight failed before the check started: "+err.Error()), false, nil, "", nil)
		return "", errors.New(t.checkDiagnostic("locked dependency preflight failed: " + err.Error()))
	}
	if testRun != nil && testRun.planFile != "" {
		// The validated plan is a read-only input outside the check's writable roots.
		checkCtx = withToolReadGrants(ctx, toolResult.Selections, testRun.planFile)
	}
	cmd, waitStarted, err := build(checkCtx, launchArgv, wt, writable, append(overrideEnv(checkBaseEnv(), toolEnv), append(env, stageEnv...)...), false)
	if err != nil {
		startFailure(err)
		return "", err
	}
	cmd.Stdin = strings.NewReader("")
	bounded := &boundedTail{max: textBound}

	startedProc := false
	var waitErr error
	var drain drainResult
	toolName := filepath.Base(diagArgvOf(cmd, launchArgv)[0])
	if testRun != nil {
		testRun.started = time.Now().Truncate(time.Second)
	}
	watch, startErr := attachSandboxDrain(cmd, io.MultiWriter(&stdout, stdoutTap), io.MultiWriter(bounded, stderrTap), waitStarted)
	if startErr != nil {
		causeSource := startErr.Error()
		if tail := bounded.bytes(); len(tail) > 0 {
			causeSource += "\n" + string(tail)
		}
		e := fmt.Errorf("%s: %s", toolName, t.redactCheckText(tailLine(causeSource)))
		if protocol.TransientWording(causeSource) {
			err = &transientCommand{err: e}
		} else {
			err = e
		}
		startFailure(err)
		return stdout.String(), err
	}
	startedProc = true
	t.recordSession(watch.cmd.Process.Pid)
	waitErr, drain = watch.wait()
	err = waitErr
	drainInterrupted := drain.interrupted
	if drainInterrupted && err == nil {
		// A successful exit still must not pass when its output drain was cut
		// off; the drain cause becomes the command's failure.
		err = drain.err
	}
	var exitCode *int
	var signalName string
	var signalNumber *int
	if cmd.ProcessState != nil {
		exitCode, signalName, signalNumber = checkProcessExit(cmd.ProcessState)
	}
	var drainCauseText string
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			ee.Stderr = bounded.bytes()
		}
		// drainCauseText keeps the stderr tail first and the readable drain
		// reason last for the structured report's tail-preserving cause.
		if drainInterrupted {
			gaps.add(t.checkDrainGap(drain.err))
			drainCauseText = checkDrainCauseSource(bounded.bytes(), drain.err)
			reason := checkDrainReason + ": " + drain.err.Error()
			if tail := strings.TrimSpace(string(bounded.bytes())); tail != "" {
				reason += "; last stderr: " + t.redactCheckText(tailCut(tail, textBound/2))
			}
			e := fmt.Errorf("%s: %s", toolName, reason)
			if protocol.TransientWording(reason) {
				err = &transientCommand{err: e}
			} else {
				err = e
			}
		} else {
			causeSource := err.Error()
			if len(bounded.bytes()) > 0 {
				causeSource += "\n" + string(bounded.bytes())
			}
			e := fmt.Errorf("%s: %s", toolName, t.redactCheckText(tailLine(causeSource)))
			if protocol.TransientWording(causeSource) {
				err = &transientCommand{err: e}
			} else {
				err = e
			}
		}
	}

	outcome, ctxCause, ctxGap := checkInterruption(ctx)
	if testRun != nil {
		commandErr := err
		if ctx.Err() != nil {
			commandErr = ctx.Err()
		}
		testRun.collect(t, meta.Tests, stdoutTap.bytes.Load(), stderrTap.bytes.Load(), commandErr)
		if commandErr == nil {
			if head, dirty, _, readGaps := t.checkVersionSnapshotWith(build, ctx, wt); head != commit || dirty == nil || *dirty {
				cause := "check changed the candidate or its version could not be confirmed"
				if len(readGaps) > 0 {
					cause += ": " + strings.Join(readGaps, " | ")
				}
				meta.Tests.Gaps = append(meta.Tests.Gaps, t.checkDiagnostic(cause))
			}
		}
	}
	if outcome != "" {
		// A context stop is never a successful check, even if the command
		// happened to exit before the stop landed. Capture is fail-open and
		// the returned error is left exactly as runCheck returned it: the
		// caller's own timeout handling and gate decide the run result.
		if !startedProc {
			gaps.add("no exit status: the process did not start")
		} else if ctxGap != "" {
			gaps.add(ctxGap)
		}
		finish(outcome, ctxCause, startedProc, exitCode, signalName, signalNumber)
		return stdout.String(), err
	}
	if err != nil {
		tag := "failed"
		if drainInterrupted {
			tag = checkDrainTag(exitCode, signalName)
		} else if exitCode != nil {
			tag = fmt.Sprintf("exit %d", *exitCode)
		} else if signalName != "" {
			tag = "signal " + signalName
		}
		causeText := err.Error()
		if drainInterrupted {
			causeText = drainCauseText
		}
		finish(CheckFailed, t.checkCauseWithTag(causeText, tag), startedProc, exitCode, signalName, signalNumber)
		return stdout.String(), err
	}
	if meta.Tests != nil && len(meta.Tests.Gaps) > 0 {
		cause := t.checkDiagnostic(checkTestScope(meta.Tests))
		finish(CheckEvidenceFailed, cause, startedProc, exitCode, signalName, signalNumber)
		return stdout.String(), errors.New(cause)
	}
	finish(CheckPassed, "", startedProc, exitCode, signalName, signalNumber)
	return stdout.String(), nil
}
