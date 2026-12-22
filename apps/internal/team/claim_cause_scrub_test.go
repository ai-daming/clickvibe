package team

// #642 second-round F4 regression: every #642 evidence type's Cause and
// gaps leave through the same archive-boundary credential rules its bodies
// use — the claim path and its realpath, the claim key, configured
// credential environment values, each with JSON escapes — including the
// recovery outbound of a claim no live team owns. The readable reason, exit
// status and gaps survive; the credentials do not travel.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const claimKeyLeaked = "the claim credential travels outbound"

// A withdrawal preserves its scene exactly as the withdrawal path does:
// the Lead's stop summary quoted both the claim directory (whose name is
// the independent claim key) and a credential environment value. The
// outbound scene summary keeps the readable reason and gap but carries
// neither credential.
func TestWithdrawnSceneCauseKeepsClaimCredentialOut(t *testing.T) {
	tm, sink, dir := evidenceTeam(t)
	secret := "hv-W1thdr4wQz7"
	t.Setenv("CV_LIFECYCLE_TEST_SECRET", secret)
	me := tm.members["api"]
	// The exact producer call the withdrawal makes (team.go): the cause is
	// the Lead's free-text stop summary; the member had no worktree, so a
	// named gap is recorded.
	tm.captureScene(me, nil, time.Time{}, "withdrawn",
		"withdrawn by lead: stopped while running, claim "+dir+" env "+secret, "",
		"worktree diff: the member had no worktree")

	js := evidenceSummaries(t, sink, EvidenceScene)
	if len(js) != 1 {
		t.Fatalf("one scene record expected, got %d", len(js))
	}
	if !strings.Contains(js[0].Cause, "withdrawn by lead") {
		t.Fatalf("readable withdrawal reason lost: %q", js[0].Cause)
	}
	if !strings.Contains(js[0].Cause, "[claim]") || strings.Contains(js[0].Cause, filepath.Base(dir)) || strings.Contains(js[0].Cause, dir) {
		t.Fatalf(claimKeyLeaked+": %q", js[0].Cause)
	}
	if !strings.Contains(js[0].Cause, "[redacted]") || strings.Contains(js[0].Cause, secret) {
		t.Fatalf("credential environment value leaked in scene cause: %q", js[0].Cause)
	}
	if !strings.Contains(strings.Join(js[0].Gaps, "; "), "no worktree") {
		t.Fatalf("scene gap must stay readable: %v", js[0].Gaps)
	}
}

// A failing cv_exec embeds the command's stderr tail in the record cause.
// When the command printed a credential environment value, the outbound
// cause carries [redacted] — like the record's stderr body already does —
// while the exit fact stays readable.
func TestExecToolFailureCauseKeepsCredentialOut(t *testing.T) {
	tm, sink, _ := evidenceTeam(t)
	tm.models.ShellFallback = []string{"bash"}
	me := tm.members["api"]
	me.argv = []string{"bash"}
	me.wt = tm.dir
	secret := "hv-FailCauseQ7"
	t.Setenv("CV_LIFECYCLE_TEST_SECRET", secret)
	sess := newSession(context.Background(), tm, me, false)
	if reply := sess.call("x1", "cv_exec", json.RawMessage(
		fmt.Sprintf(`{"command":"echo ErrTail >&2; echo %s >&2; exit 3"}`, secret))); !reply.IsError {
		t.Fatal("failing command must stay a failed tool call")
	}
	js := evidenceSummaries(t, sink, EvidenceTool)
	if len(js) != 1 || js[0].Outcome != "error" {
		t.Fatalf("one failed tool record expected: %+v", js)
	}
	if strings.Contains(js[0].Cause, secret) {
		t.Fatalf(claimKeyLeaked+" (credential env value in cause): %q", js[0].Cause)
	}
	if !strings.Contains(js[0].Cause, "exit status 3") || !strings.Contains(js[0].Cause, "ErrTail") || !strings.Contains(js[0].Cause, "[redacted]") {
		t.Fatalf("exit status and stderr tail must stay readable in the cause: %q", js[0].Cause)
	}
}

// The recovery outbound of a claim no live team owns — the sweep's shape,
// a journalCore built from the claim directory alone — applies the same
// rules: the dead claim's path and key, and the configured credential
// environment values, leave neither the cause nor the gaps nor a note,
// while the readable diagnostic survives.
func TestRecoveryOutboundKeepsDeadClaimCredentialsOut(t *testing.T) {
	secret := "hv-Recover9Qz"
	t.Setenv("CV_LIFECYCLE_TEST_SECRET", secret)
	claimDir := filepath.Join(t.TempDir(), "3f9a2c1e5b7d4a6c8e0f2b4d6a8c0e2f4b6d8a0c1e3f5a7b9c1d3e5f7a9b0c2d")
	if err := os.MkdirAll(claimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var notes []string
	c := &journalCore{claimDir: claimDir, session: "sess",
		sink: func(context.Context, protocol.Event) error { return nil },
		note: func(_ string, text string) { notes = append(notes, text) }}

	m := c.outbound(protocol.JournalSummary{Kind: EvidenceTool,
		Cause: "unreadable spool under " + claimDir + " key " + filepath.Base(claimDir) + " env " + secret,
		Gaps:  []string{"the private CLI state directory " + claimDir + " env " + secret},
	})
	for _, leak := range []string{claimDir, filepath.Base(claimDir), secret, `\/` + filepath.Base(claimDir)} {
		if strings.Contains(m.Cause, leak) || strings.Contains(strings.Join(m.Gaps, "; "), leak) {
			t.Fatalf(claimKeyLeaked+" (%q): cause %q gaps %v", leak, m.Cause, m.Gaps)
		}
	}
	if !strings.Contains(m.Cause, "[claim]") || !strings.Contains(m.Cause, "[redacted]") {
		t.Fatalf("cause must keep its placeholders and stay readable: %q", m.Cause)
	}
	if !strings.Contains(strings.Join(m.Gaps, "; "), "[claim]") {
		t.Fatalf("gap must keep its placeholder: %v", m.Gaps)
	}
	// A recovery note quoting an OS error with the claim path is scrubbed
	// the same way.
	note := c.redactClaim(protocol.Diagnostic("open " + claimDir + "/journal/spool: permission denied env " + secret))
	if strings.Contains(note, claimDir) || strings.Contains(note, secret) || !strings.Contains(note, "[claim]") {
		t.Fatalf("recovery note must share the boundary: %q", note)
	}
}
