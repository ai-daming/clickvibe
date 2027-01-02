package team

// Issue #1219 regression tests for the cv_exec boundary feedback capture:
// the command's raw dual output lands in a private 0600 log inside the
// member's own TMPDIR, a failed command's model-visible reply names the
// exact exit code (from checkProcessExit, never parsed) and that log
// reference before any bounded content, so a long head can no longer push
// the final root-cause line past the outbound reply cap, and the launch
// runs under bash with pipefail so a failed pipeline stage is the real
// exit. The tests stay generic — JVM-style, VB-style/custom and plain
// marker outputs — because the change is a fixed launcher replacement, not
// language or command matching.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func execFeedbackFixture(t *testing.T) (*team, *memSink, *toolSession, string) {
	t.Helper()
	tm, sink, _ := evidenceTeam(t)
	tm.models.ShellFallback = []string{"bash"}
	me := tm.members["api"]
	me.argv = []string{"bash"}
	me.wt = tm.dir
	return tm, sink, newSession(t.Context(), tm, me, false), filepath.Join(tm.dir, "tmp", "api")
}

func execFeedbackLog(t *testing.T, dir string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "cv-exec-*.log"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("one exec log expected under member TMPDIR: %v %v", matches, err)
	}
	info, err := os.Stat(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("log mode %o, want 0600", perm)
	}
	b, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A failed pipeline stage is the command's real exit under pipefail: the
// reply names exit 37 and the member TMPDIR log reference, and the log
// carries the raw output.
func TestExecFeedbackPipelineExitKeptWithLogRef(t *testing.T) {
	tm, _, sess, tmpDir := execFeedbackFixture(t)
	reply := sess.call("x1", "cv_exec", json.RawMessage(
		`{"command":"(printf 'pipe-head'; exit 37) | cat"}`))
	if !reply.IsError {
		t.Fatal("failed pipeline must stay a failed tool call")
	}
	text := reply.Content[0]["text"]
	if !strings.HasPrefix(text, "exit 37") {
		t.Fatalf("reply must show the true exit first: %q", text)
	}
	if !strings.Contains(text, "$TMPDIR/cv-exec-") {
		t.Fatalf("reply must carry the member TMPDIR log ref: %q", text)
	}
	if strings.Contains(text, tm.dir) {
		t.Fatalf("log ref must not expose the claim path: %q", text)
	}
	if log := execFeedbackLog(t, tmpDir); !strings.Contains(log, "pipe-head") {
		t.Fatalf("raw output not captured: %q", log)
	}
}

// A JVM-style failure is reported generically: exact exit, log ref, and
// the whole stack trace readable in the log — no language matching.
func TestExecFeedbackJVMStyleOutput(t *testing.T) {
	_, _, sess, tmpDir := execFeedbackFixture(t)
	reply := sess.call("x1", "cv_exec", json.RawMessage(
		`{"command":"printf 'Exception in thread \"main\" java.lang.OutOfMemoryError: Java heap space\\n\\tat com.example.App.main(App.java:7)\\n' >&2; exit 1"}`))
	if !reply.IsError {
		t.Fatal("failed command must stay a failed tool call")
	}
	text := reply.Content[0]["text"]
	if !strings.HasPrefix(text, "exit 1") || !strings.Contains(text, "$TMPDIR/cv-exec-") {
		t.Fatalf("reply must show exit and log ref: %q", text)
	}
	if log := execFeedbackLog(t, tmpDir); !strings.Contains(log, "OutOfMemoryError") || !strings.Contains(log, "at com.example.App.main(App.java:7)") {
		t.Fatalf("whole JVM-style output not captured: %q", log)
	}
}

// A custom/VB-style failure gets the same treatment.
func TestExecFeedbackCustomStyleOutput(t *testing.T) {
	_, _, sess, tmpDir := execFeedbackFixture(t)
	reply := sess.call("x1", "cv_exec", json.RawMessage(
		`{"command":"printf 'Microsoft VBScript runtime error: Permission denied\\nCode: 800A0046\\n' >&2; exit 2"}`))
	if !reply.IsError {
		t.Fatal("failed command must stay a failed tool call")
	}
	if text := reply.Content[0]["text"]; !strings.HasPrefix(text, "exit 2") || !strings.Contains(text, "$TMPDIR/cv-exec-") {
		t.Fatalf("reply must show exit and log ref: %q", text)
	}
	if log := execFeedbackLog(t, tmpDir); !strings.Contains(log, "800A0046") {
		t.Fatalf("whole custom-style output not captured: %q", log)
	}
}

// Long dual output: the reply stays bounded but keeps the exit, the log
// ref and the stderr tail (the last root-cause line is never pushed past
// the cap), while the log holds every marker byte-exact and never enters
// the shared archive.
func TestExecFeedbackLongOutputKeepsTailAndExactLog(t *testing.T) {
	_, sink, sess, tmpDir := execFeedbackFixture(t)
	// Over 400 runes of stderr chatter precede the root-cause line, so the
	// regression only passes when the reply keeps the tail, not the head.
	cmd := "echo HEAD-MARK; for i in $(seq 1 3000); do echo filler-$i; done; echo MIDDLE-MARK; " +
		"for i in $(seq 1 3000); do echo pad-$i; done; " +
		"i=0; while [ $i -lt 30 ]; do echo \"chatter $i: diagnostic padding before the root cause line\" >&2; i=$((i+1)); done; " +
		"echo TAIL-MARK >&2; exit 5"
	reply := sess.call("x1", "cv_exec", json.RawMessage(fmt.Sprintf(`{"command":%q}`, cmd)))
	if !reply.IsError {
		t.Fatal("failed command must stay a failed tool call")
	}
	text := reply.Content[0]["text"]
	if !strings.HasPrefix(text, "exit 5") || !strings.Contains(text, "$TMPDIR/cv-exec-") {
		t.Fatalf("reply must show exit and log ref: %q", text)
	}
	if !strings.Contains(text, "TAIL-MARK") || !strings.Contains(text, "chatter 29") {
		t.Fatalf("stderr tail lost from bounded reply: %q", text)
	}
	if runes := len([]rune(text)); runes > 402 {
		t.Fatalf("reply not bounded: %d runes", runes)
	}
	log := execFeedbackLog(t, tmpDir)
	for _, marker := range []string{"HEAD-MARK", "MIDDLE-MARK", "TAIL-MARK", "filler-1\n", "pad-3000\n", "chatter 29"} {
		if !strings.Contains(log, marker) {
			t.Fatalf("log missing %q", marker)
		}
	}
	if n := strings.Count(log, "filler-"); n != 3000 {
		t.Fatalf("log filler lines = %d, want 3000", n)
	}
	if n := strings.Count(log, "chatter "); n != 30 {
		t.Fatalf("log chatter lines = %d, want 30", n)
	}
	// The raw new log is never published in the shared archive.
	js := evidenceSummaries(t, sink, EvidenceTool)
	if len(js) != 1 {
		t.Fatalf("one tool record expected: %+v", js)
	}
	for _, en := range js[0].Files {
		if strings.Contains(en.Rel, "cv-exec-") {
			t.Fatalf("raw log published in shared archive: %s", en.Rel)
		}
	}
}

// A successful command with small output keeps its exact reply, and the
// log still holds the whole output.
func TestExecFeedbackSuccessSmallOutputUnchanged(t *testing.T) {
	_, _, sess, tmpDir := execFeedbackFixture(t)
	reply := sess.call("x1", "cv_exec", json.RawMessage(`{"command":"echo small-ok"}`))
	if reply.IsError {
		t.Fatalf("exec: %s", reply.Content[0]["text"])
	}
	if text := reply.Content[0]["text"]; strings.TrimSpace(text) != "small-ok" {
		t.Fatalf("small success reply changed: %q", text)
	}
	if log := execFeedbackLog(t, tmpDir); !strings.Contains(log, "small-ok") {
		t.Fatalf("successful output not captured: %q", log)
	}
}

// execLogRefName extracts the cv-exec log file name from a reply's
// "$TMPDIR/<name>" reference.
func execLogRefName(t *testing.T, reply string) string {
	t.Helper()
	const marker = "$TMPDIR/"
	i := strings.Index(reply, marker)
	if i < 0 {
		t.Fatalf("no $TMPDIR log ref in reply: %q", reply)
	}
	rest := reply[i+len(marker):]
	if end := strings.IndexAny(rest, " ;\n\t\"'"); end >= 0 {
		rest = rest[:end]
	}
	if !strings.HasPrefix(rest, "cv-exec-") || !strings.HasSuffix(rest, ".log") || strings.ContainsAny(rest, "/\\") {
		t.Fatalf("malformed log ref: %q", rest)
	}
	return rest
}

// A successful command with long dual output keeps a bounded reply that
// still names the member-readable log reference and shows the head and
// the tail (the final stdout line and the stderr marker), while the log
// holds every raw byte. A second actual cv_exec reads the log back through
// the same $TMPDIR reference with the member's own shell, verifying exact
// bytes in-shell so the second reply's own bounding cannot hide a mismatch:
// the raw stdout is compared byte-exactly against the expected deterministic
// sequence, while the single stderr line is checked as a marker because its
// position against the drained stdout is not ordered.
func TestExecFeedbackLongSuccessKeepsHeadTailAndReadableLog(t *testing.T) {
	_, _, sess, tmpDir := execFeedbackFixture(t)
	// The filler uses only shell builtins (while/printf): the sandboxed
	// member shell may lack external binaries like awk, and `set -e` makes
	// fixture generation fail the command instead of continuing past an
	// error and polluting the byte-exact comparison below.
	cmd := "set -e; echo HEAD-MARK; i=1; while [ \"$i\" -le 2000 ]; do " +
		"printf 'filler-%d\\n' \"$i\"; i=$((i+1)); done; " +
		"echo MIDDLE-MARK; echo TAIL-MARK; echo ERR-MARK >&2"
	reply := sess.call("x1", "cv_exec", json.RawMessage(fmt.Sprintf(`{"command":%q}`, cmd)))
	if reply.IsError {
		t.Fatalf("exec: %.180s", reply.Content[0]["text"])
	}
	text := reply.Content[0]["text"]
	if !strings.Contains(text, "$TMPDIR/cv-exec-") {
		t.Fatalf("successful reply must carry the member TMPDIR log ref: %q", text)
	}
	// The summary keeps the stdout head and tail and points at the log
	// reference for the omitted stderr; ERR-MARK is verified raw below.
	if !strings.Contains(text, "HEAD-MARK") || !strings.Contains(text, "TAIL-MARK") {
		t.Fatalf("bounded success reply must keep stdout head and tail: %.180s", text)
	}
	if strings.Contains(text, "filler-1000") {
		t.Fatalf("success reply not bounded: %.180s", text)
	}
	name := execLogRefName(t, text)
	// A second actual cv_exec reads the log back through the same $TMPDIR
	// reference with the member's own shell, verifying the sandbox ref in
	// process; the byte-exact comparison happens in Go below.
	check := fmt.Sprintf(`grep -qF ERR-MARK "$TMPDIR/%s" && echo VERIFY-OK`, name)
	reply2 := sess.call("x2", "cv_exec", json.RawMessage(fmt.Sprintf(`{"command":%q}`, check)))
	if reply2.IsError {
		t.Fatalf("log readback: %.180s", reply2.Content[0]["text"])
	}
	if got := reply2.Content[0]["text"]; !strings.Contains(got, "VERIFY-OK") {
		t.Fatalf("sandbox log ref unreadable: %.180s", got)
	}
	// The stdout bytes are order-deterministic; the single stderr line may
	// sit anywhere in the drained log, so it is removed before the exact
	// whole-file comparison and asserted to appear exactly once.
	log, err := os.ReadFile(filepath.Join(tmpDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(log), "ERR-MARK"); n != 1 {
		t.Fatalf("stderr marker instances = %d, want 1", n)
	}
	var want strings.Builder
	want.WriteString("HEAD-MARK\n")
	for i := 1; i <= 2000; i++ {
		fmt.Fprintf(&want, "filler-%d\n", i)
	}
	want.WriteString("MIDDLE-MARK\n")
	want.WriteString("TAIL-MARK\n")
	if raw := strings.Replace(string(log), "ERR-MARK\n", "", 1); raw != want.String() {
		t.Fatalf("raw stdout bytes mismatch: got %d bytes, want %d", len(raw), want.Len())
	}
}

// When the log cannot even start, the command's true status is untouched:
// the exit still fails the call and is named exactly, with the log marked
// unavailable instead of a fabricated reference. A regular file as the log
// parent fails the open with ENOTDIR on every platform and for every user,
// including root — deterministic where a read-only directory is not — while
// the real command still runs under the member's valid TMPDIR.
func TestExecFeedbackLogFailureKeepsCommandStatus(t *testing.T) {
	tm, _, _, memberTmp := execFeedbackFixture(t)
	if err := os.MkdirAll(memberTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	notDir := filepath.Join(memberTmp, "not-a-dir")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fb := newExecFeedback(notDir)
	argv := []string{"sh", "-c", "echo hi; exit 9"}
	_, _, _, err := tm.runExecEvidenceFeedback(context.Background(), argv, tm.dir,
		[]string{"TMPDIR=" + memberTmp}, nil, EvidenceIdent{Member: "dev"}, argv[2], nil, nil, fb)
	if err == nil {
		t.Fatal("exit 9 must stay a failure")
	}
	if !strings.Contains(err.Error(), "exit status 9") {
		t.Fatalf("true command status lost: %v", err)
	}
	if fb.exitCode == nil || *fb.exitCode != 9 {
		t.Fatalf("structured exit not recorded: %v", fb.exitCode)
	}
	if fb.ref != "" {
		t.Fatalf("unavailable capture must not publish a ref: %q", fb.ref)
	}
	if fb.fail == "" {
		t.Fatal("capture failure not recorded")
	}
}
