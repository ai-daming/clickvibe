package team

// cv_exec boundary feedback (#1219). While the command runs, its raw
// stdout and stderr are streamed into one private 0600 file inside the
// member's own TMPDIR — the same directory memberEnv composed — through a
// small lock-protected writer placed ahead of the existing evidence taps.
// The capture is fail-open: a startup, write, close or drain failure only
// marks the log unavailable or partial, never alters the command's real
// exit status, and the raw log is never published into the shared archive.
// A failed command's model-visible reply names the exact exit status (from
// checkProcessExit, never parsed from text) and the member-readable
// $TMPDIR/<name> shorthand — no claim path — before any bounded content;
// the cause is summarized with both ends kept, so the outbound reply's
// head cut can no longer drop the final root-cause line.

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// envTmpDir reads the TMPDIR a member command runs under; empty means the
// caller's fallback (the member's own private temp tree).
func envTmpDir(env []string, fallback string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "TMPDIR="); ok && v != "" {
			return v
		}
	}
	return fallback
}

type execFeedback struct {
	mu          sync.Mutex
	file        *os.File
	fail        string // first startup/write/close failure, "" while healthy
	ref         string // "$TMPDIR/<name>" once the file exists
	exitCode    *int   // from checkProcessExit; nil before the wait
	signal      string // signal name when the process was signalled
	partial     bool   // drain interrupted or the context stopped
	stderrBytes int64  // whether the run wrote anything on stderr
}

// captureCause flattens one capture failure to a compact one-line cause
// without the temporary path: os.PathError names the log file's location,
// which must never travel, so only the underlying reason is kept.
func captureCause(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return protocol.Diagnostic(err.Error())
}

// newExecFeedback opens the private capture log inside dir. A failure to
// open it only disables the capture: the command still runs with its true
// status and the reply reports the log as unavailable. An empty dir (the
// member's TMPDIR is missing) still allocates the feedback so the caller
// keeps running the pipefail path and the reply reports the log as
// unavailable.
func newExecFeedback(dir string) *execFeedback {
	if dir == "" {
		return &execFeedback{fail: "output log unavailable: member TMPDIR is missing"}
	}
	f, err := os.CreateTemp(dir, "cv-exec-*.log")
	if err != nil {
		return &execFeedback{fail: "output log unavailable: " + captureCause(err)}
	}
	return &execFeedback{file: f, ref: "$TMPDIR/" + filepath.Base(f.Name())}
}

func (fb *execFeedback) Write(p []byte) (int, error) {
	if fb == nil {
		// Swallow: the command's own pipe must keep draining; the real
		// status of the run never depends on the capture.
		return len(p), nil
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.file == nil || fb.fail != "" {
		return len(p), nil
	}
	if _, err := fb.file.Write(p); err != nil {
		fb.fail = "output log incomplete: " + captureCause(err)
	}
	return len(p), nil
}

// finish closes the capture after the wait and records the exact exit or
// signal observed by checkProcessExit, whether the capture is partial
// (drain interrupted or the context stopped) and whether stderr produced
// bytes. Called exactly once per run.
func (fb *execFeedback) finish(exitCode *int, signal string, partial bool, stderrBytes int64) {
	if fb == nil {
		return
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.exitCode, fb.signal, fb.partial, fb.stderrBytes = exitCode, signal, partial, stderrBytes
	if fb.file != nil {
		if err := fb.file.Close(); err != nil && fb.fail == "" {
			fb.fail = "output log incomplete: " + captureCause(err)
		}
		fb.file = nil
	}
}

// logRef is the member-visible shorthand for the log's current state:
// full while healthy, partial once marked or failed, and unavailable when
// it could not even open. The claim path never appears.
func (fb *execFeedback) logRef() string {
	switch {
	case fb.ref == "":
		return fb.fail
	case fb.fail != "" || fb.partial:
		ref := "partial output: " + fb.ref
		if fb.fail != "" {
			ref += "; " + fb.fail
		}
		return ref
	default:
		return "full output: " + fb.ref
	}
}

// feedbackCauseBound bounds only the command error's summary: stdout and
// stderr are summarized independently so a long stdout can never push the
// final root-cause line out of the outbound reply's fixed head cut.
const feedbackCauseBound = 225

// failureReply renders a failed cv_exec's model-visible cause: the exact
// exit status first, then the log shorthand, then a short stdout summary
// followed by the independently bounded command error — bounded separately
// so a long stdout can never evict the error's final cause line, which
// stays last. ok is false when the run never produced a status (a start
// failure or an unknown exit): the wrapped error keeps its plain shape.
func (fb *execFeedback) failureReply(err error, out string) (string, bool) {
	if fb == nil {
		return "", false
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	var status string
	switch {
	case fb.exitCode != nil:
		status = "exit " + strconv.Itoa(*fb.exitCode)
	case fb.signal != "":
		status = "signal " + fb.signal
	default:
		return "", false
	}
	head := status + "; " + fb.logRef() + "; "
	summary := protocol.ExecutionDiagnosticSummary(err.Error(), feedbackCauseBound)
	if o := protocol.ExecutionDiagnosticSummary(out, 60); o != "" {
		summary = o + "\n" + summary
	}
	// stdout first, error last: the error keeps its own budget, so its tail
	// always carries the command's own cause.
	return head + summary, true
}

// successReply renders a successful cv_exec's reply when the exact small
// stdout contract no longer applies — the stdout exceeded the event bound,
// stderr carried bytes, or the capture was marked. The log shorthand leads;
// an over-bound stdout becomes a generic head/tail summary. ok is false
// when the exact small stdout stays unchanged.
func (fb *execFeedback) successReply(stdout string) (string, bool) {
	if fb == nil {
		return "", false
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.ref != "" && fb.fail == "" && !fb.partial && fb.stderrBytes == 0 && len(stdout) <= textBound {
		return "", false
	}
	if len(stdout) > textBound {
		side := textBound / 2
		stdout = headCut(stdout, side) + "\n…[middle truncated]…\n" + tailCut(stdout, side)
	}
	return fb.logRef() + "\n" + stdout, true
}
