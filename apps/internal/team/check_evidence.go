package team

// Project-check evidence (#642). One configured project check is one
// attributable evidence record of the shared EvidenceJournal contract: the
// spool opens before the check runs, stdout and stderr stream into it while
// the command is live, and the final record carries the complete streams,
// the observed exit status (or signal), the measured duration and a
// structured report. Existing check return values, error wording and gates
// stay unchanged: capture is fail-open, a failed capture is a named gap, and
// an interrupted check is never re-run to fill a missing record.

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
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// checkEvidenceRun carries the check's own context for the record: which
// configured check it was, the real phase that triggered it and the
// baseline the caller pinned. Unknown facts stay absent.
type checkEvidenceRun struct {
	Index    int
	Phase    string
	Baseline string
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
}

// Check outcome words recorded in the evidence summary and report.
const (
	CheckPassed      = "passed"
	CheckFailed      = "failed"
	CheckTimeout     = "timeout"
	CheckCancelled   = "cancelled"
	CheckStartFailed = "start_failed"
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
// appended to the live spool before the primary consumer sees it, while the
// byte count remains available even when spooling fails. It never changes
// the child's write result.
type checkStreamWriter struct {
	journal EvidenceJournal
	ident   EvidenceIdent
	rel     string
	gaps    *checkGapRecorder
	diag    func(string) string
	bytes   atomic.Int64
}

func (w *checkStreamWriter) Write(p []byte) (int, error) {
	w.bytes.Add(int64(len(p)))
	if w.journal != nil {
		if err := w.journal.EvidenceFragment(w.ident, w.rel, p); err != nil {
			w.gaps.add("capture " + w.rel + ": " + w.diag(err.Error()))
		}
	}
	return len(p), nil
}

// redactCheckText removes the claim-scoped directory path and credential
// shapes from report metadata and bounded diagnostics. Raw streams stay
// byte-exact; only derived metadata is redacted.
func (t *team) redactCheckText(s string) string {
	if t != nil && t.dir != "" {
		s = strings.ReplaceAll(s, t.dir, "[claim]")
	}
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
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if out, err := privateGit(sctx, wt, "", "rev-parse", "HEAD"); err != nil {
		gaps = append(gaps, "pre-exec commit unavailable: "+t.checkDiagnostic(err.Error()))
	} else {
		commit = strings.TrimSpace(out)
	}
	if out, err := privateGit(sctx, wt, "", "status", "--porcelain"); err != nil {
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
	if ctx == nil {
		ctx = context.Background()
	}
	startedAt := time.Now()
	gaps := &checkGapRecorder{}
	useJournal := journal != nil && validEvidenceIdent(ident)
	var captureJournal EvidenceJournal
	if useJournal {
		captureJournal = journal
		// Open the attributable spool before anything is captured or started.
		_ = journal.EvidenceBegin(ident)
	}
	stdoutTap := &checkStreamWriter{journal: captureJournal, ident: ident, rel: "bodies/stdout.raw", gaps: gaps, diag: t.checkDiagnostic}
	stderrTap := &checkStreamWriter{journal: captureJournal, ident: ident, rel: "bodies/stderr.raw", gaps: gaps, diag: t.checkDiagnostic}
	var stdout bytes.Buffer

	var commit string
	var dirty *bool
	if useJournal {
		var versionGaps []string
		commit, dirty, _, versionGaps = t.checkVersionSnapshot(ctx, wt)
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

	finish := func(outcome, cause string, started bool, exitCode *int, signal string, signalNumber *int) {
		endedAt := time.Now()
		report.Status = "complete"
		report.Outcome = outcome
		report.Started = &started
		report.EndedAt = endedAt.UTC().Format(time.RFC3339Nano)
		duration := endedAt.Sub(startedAt).Milliseconds()
		report.DurationMS = &duration
		report.ExitCode = exitCode
		report.Signal = signal
		report.SignalNumber = signalNumber
		report.Cause = cause
		report.StdoutBytes = stdoutTap.bytes.Load()
		report.StderrBytes = stderrTap.bytes.Load()
		report.Gaps = gaps.snapshot()
		if !useJournal {
			return
		}
		bodies := map[string]string{}
		if out := stdout.String(); out != "" {
			// stdout is already kept whole for the existing return contract:
			// writing it once at the end guarantees the final original is
			// complete even if a live fragment failed transiently.
			bodies["bodies/stdout.raw"] = out
		}
		if b, err := json.Marshal(report); err == nil {
			bodies["bodies/report.json"] = string(b)
		} else {
			gaps.add("encode report: " + protocol.Diagnostic(err.Error()))
			report.Gaps = gaps.snapshot()
		}
		journal.EvidenceRecord(EvidenceRecord{
			Ident:     ident,
			Outcome:   outcome,
			Cause:     cause,
			StartedAt: startedAt,
			EndedAt:   endedAt,
			Bodies:    bodies,
			Gaps:      gaps.snapshot(),
		})
	}
	startFailure := func(err error) {
		outcome, ctxCause, _ := checkInterruption(ctx)
		if outcome == "" {
			outcome = CheckStartFailed
			ctxCause = t.checkCause("start failed: " + err.Error())
		}
		gaps.add("no exit status: the process did not start")
		finish(outcome, ctxCause, false, nil, "", nil)
	}

	env, err := t.memberEnv(&member{id: "@checks"})
	if err != nil {
		startFailure(err)
		return "", err
	}
	boxed, err := sandboxArgv(argv, wt, writableDirs(env))
	if err != nil {
		e := fmt.Errorf("filesystem isolation: %w", err)
		startFailure(e)
		return "", e
	}
	managedCodex(boxed, argv)
	for _, entry := range env {
		if tmp, ok := strings.CutPrefix(entry, "TMPDIR="); ok {
			env = append(env, "GOMODCACHE="+filepath.Join(tmp, "go-mod"), "npm_config_cache="+filepath.Join(tmp, "npm"), "PIP_CACHE_DIR="+filepath.Join(tmp, "pip"))
			break
		}
	}

	cmd := newCommand(ctx, boxed, wt, env)
	bounded := &boundedTail{max: textBound}
	cmd.Stdout = io.MultiWriter(&stdout, stdoutTap)
	cmd.Stderr = io.MultiWriter(bounded, stderrTap)
	cmd.Stdin = strings.NewReader("")

	startedProc := false
	if startErr := cmd.Start(); startErr != nil {
		// Keep the exact failure shape runModelCommandWithStdout produces.
		causeSource := startErr.Error()
		e := fmt.Errorf("%s: %s", filepath.Base(boxed[0]), redactSecrets(tailLine(causeSource)))
		if protocol.TransientWording(causeSource) {
			err = &transientCommand{err: e}
		} else {
			err = e
		}
		startFailure(err)
		return stdout.String(), err
	} else {
		startedProc = true
		t.recordSession(cmd.Process.Pid)
		err = cmd.Wait()
	}
	var exitCode *int
	var signalName string
	var signalNumber *int
	if cmd.ProcessState != nil {
		exitCode, signalName, signalNumber = checkProcessExit(cmd.ProcessState)
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			ee.Stderr = bounded.bytes()
		}
		causeSource := err.Error()
		if len(bounded.bytes()) > 0 {
			causeSource += "\n" + string(bounded.bytes())
		}
		e := fmt.Errorf("%s: %s", filepath.Base(boxed[0]), redactSecrets(tailLine(causeSource)))
		if protocol.TransientWording(causeSource) {
			err = &transientCommand{err: e}
		} else {
			err = e
		}
	}

	outcome, ctxCause, ctxGap := checkInterruption(ctx)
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
		if exitCode != nil {
			tag = fmt.Sprintf("exit %d", *exitCode)
		} else if signalName != "" {
			tag = "signal " + signalName
		}
		finish(CheckFailed, t.checkCauseWithTag(err.Error(), tag), startedProc, exitCode, signalName, signalNumber)
		return stdout.String(), err
	}
	finish(CheckPassed, "", startedProc, exitCode, signalName, signalNumber)
	return stdout.String(), nil
}
